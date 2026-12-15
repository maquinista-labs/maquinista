# Reference: Memory tiering + forkable storage for microVM agent sandboxes (Mooring, Shale)

> Written 15/12/2026 against maquinista `origin/main` @ `4c61855`.
> Sources are two arXiv preprints surfaced by the `garimpo-maquinista` cron
> (15/12 digest). Neither abstract was re-fetched at write time — the
> summaries below quote the digest and every claim we act on is mapped to a
> file in THIS repo, so nothing here depends on trusting the paper prose.
>
> - **Mooring** — "Scaling AI Agent Sandboxing with Memory Tiering and Pooling
>   over CXL" (KAIST + SK hynix + Korea University) — <https://arxiv.org/abs/2612.21578>
> - **Shale** — "Co-Virtualizing Memory and Layered Storage for Forkable
>   MicroVM Agent Sandboxes" (Meituan + Tsinghua) — <https://arxiv.org/abs/2612.20824>
>
> **Status**: research note, **not an ADR**. It records two papers and the
> ideas worth exploring, with a cost verdict per idea. If any idea is promoted
> to a decision it takes the next free ADR number (verify both `ADRs/` listings
> at promotion time per the ADR numbering law — siblings merge ADRs
> concurrently).

## Why we are reading this

Both papers are about the same problem we hit at `SANDBOX_MAX_VMS` (default 8):
**a sandbox that is waiting on the model still costs a full guest's worth of
resources.** Our answer today is MAQ-290 hibernation — `PUT
/snapshot/create`, snapshot to disk, stop the FC process, `disk.img` stays
(`internal/sandbox/firecracker/hibernate.go`). That converts idle RAM into
disk. These two papers are about the two things we did *not* do: what happens
when the converted-to-disk state still doesn't fit (Mooring: tiering + packing
+ prediction), and what happens when you want to fan out several agents from
one prepared workspace (Shale: fork the storage, not just the memory).

## Paper 1 — Mooring: idle memory is the density ceiling

**Claim.** microVM sandboxes hold their whole memory footprint while waiting
for the LLM, for most of their lifetime. Mooring tiers cold guest memory out
to a pooled CXL device, snapshots the rest, and predicts burst arrivals to
pack fleets denser than per-node static partitioning allows.

**What is actually transferable to us** — the hardware (CXL) is not. A
barceloneta NUC has no CXL, and the whole point of ADR-0003/0004 is a cheap
box. The transferable parts are the three policies:

1. **Predictive suspend instead of a static idle threshold.** We suspend on
   `MAQUINISTA_VM_IDLE_TIMEOUT` (default 30 m) with no idea who is coming
   back. We already have the data to do better: `agent_inbox` rows carry the
   full inter-message gap history per agent and per role. Idea: derive a
   per-role wake probability curve offline (a query, not a model) and size the
   timeout per role — `reviewer` legs answer in minutes and then go quiet
   forever, `implementor` legs get one long task. Cost: a SQL query + one
   knob. No code path changes.
2. **Evict by freed-RAM-per-cost, not just LRU.** `PlanHibernation`
   (`internal/sandbox/firecracker/hibernate.go:60`) ranks candidates by
   recency and suspends least-recently-active first above `maxLive`. Every
   leg's `snapshot-memory` is already written and its byte count logged, so
   the planner can rank tied candidates by *bytes freed* — suspend the 2 GiB
   leg over the 512 MiB leg when both are equally stale. Cheap, and it lands
   inside a function that is already unit-tested.
3. **Admission that subtracts pending restores.** `capacity.go` (MAQ-291)
   gates on `MemAvailable >= MinAvailableRAMBytes`. That is the right floor
   but it is blind to the queue: a warm host can pass the gate for a new boot
   and then OOM when the same second's inbox rows trigger three resumes.
   Idea: subtract the sum of `snapshot-memory` sizes of legs with a pending
   `agent_inbox` row from the measured headroom before admitting. Same file,
   same error type (`sandbox.ErrNoCapacity`).
4. **Compress the snapshot, not the tier.** Our `snapshot-memory` is a raw FC
   memory file. Guest memory of an idle agent is mostly zero pages and a text
   buffer — the paper's tiering win is largely a *cold-data* win, and we can
   take the cheap half of it with zstd on suspend / decompress on resume.
   Measure first: `Suspend`/`Resume` already log snapshot bytes, so the
   baseline exists. If the ratio is under ~1.5×, drop it.
5. **Warm pool instead of cold boot.** Mooring pools prepared instances.
   We keep `disk.img` but throw away the FC process, so a resume is
   `PUT /snapshot/load` (seconds) and a fresh spawn is
   `cp --sparse=always` + boot (also seconds) — measure both from the serial
   logs before believing a pool is worth the complexity. Guard rail: a pool
   of pre-restored VMs is exactly the "same snapshot, same secrets" hazard
   flagged in `reference/agents-micro-vm-review.md`; one pool per tenant,
   never shared.

**Not adopting**: CXL device pooling (hardware), burst prediction as an ML
model (we have one host and 8 slots — a histogram is the right size of
answer).

## Paper 2 — Shale: fork the writable layer, not just the memory

**Claim.** microVM stacks fork guest memory copy-on-write but leave the
*writable root filesystem* unshared: each fork pays a full copy of the rootfs
and snapshot reuse across forks breaks. Shale co-virtualizes memory and
layered storage at the VMM boundary so forks share read-only layers and write
into per-fork layers, with no guest changes.

**Where we are.** We have CoW at the git level, not the VM level:
`StageWorktreeInto` (`internal/agentspawn/stage.go:512`) builds a tar-like
bundle that is `debugfs`-injected into a *fresh* `disk.img` per boot
(`internal/sandbox/firecracker/stage.go:129`), and that disk comes from
`cp --sparse=always rootfs.img disk.img` (`launcher.go:206`). So every leg —
implementor, then reviewer, then fixer — re-copies the base image and
re-injects a bundle.

1. **Reflink the base image today.** `cp --reflink=auto --sparse=always`
   costs one flag and turns the per-boot disk copy into extent sharing on
   btrfs/xfs. Check the host filesystem first (`stat -f`): on ext4 it silently
   degrades to a normal copy, so the change is safe either way, and the fleet
   disk summary on the dashboard shows the win immediately.
2. **One golden snapshot per role, forked per task.** Shale's real lesson is
   that fork economics collapse when snapshot reuse is per-*fork* rather than
   per-*base*. Concretely: keep a snapshot of "runners installed, deps warm,
   repo cloned, no task" per role, and have `spawn` load it instead of
   booting from `rootfs.img` + injecting the whole bundle. This is the
   substrate-level version of `buildReplayStage` (`stage.go:179`), which
   already knows how to make a stage from an ahead-of-origin worktree.
   Precondition, and it is a hard one: the golden snapshot must contain no
   secrets. `withGuestDefaults` and the run-time env (`MAQUINISTA_GIT_*`,
   proxy tokens) would all have to be re-injected post-load, or a golden
   snapshot becomes a credential-distribution mechanism.
3. **Second leg inherits the first leg's fork.** Reviewer already gets a
   replay stage of the implementor's tree. Idea worth pricing: fork the
   *hibernated* implementor snapshot for the reviewer instead of booting
   fresh — the reviewer then sees exactly the tree and the warm caches the
   implementor had. Blocker: the hibernated guest's memory contains the
   implementor's runner session and any credential it held, so this is only
   safe if the fork drops the memory tier and shares just the disk layer.
   That is the "co-virtualized, memory not forked" half of the paper, and it
   is a materially bigger job than idea 1.
4. **Layered rootfs for base-image updates.** Today a base image bump means
   every live/hibernated `disk.img` is on the old base and the only migration
   is destroy-and-respawn. Read-only base + per-VM writable layer would let
   the base move under existing legs. Only worth doing if base bumps become
   frequent — at one bump a month, `Discard` + respawn is fine.

**Not adopting**: guest-kernel changes (we do not control the guest kernel
beyond our own build), VMM fork (`Firecracker` has no fork primitive —
snapshot/load is the closest thing, and that is what ideas 2–3 exploit).

## Ranked ideas, cheapest first

| # | Idea | Source | Where | Cost | Verdict |
|---|---|---|---|---|---|
| 1 | `cp --reflink=auto` for the base disk copy | Shale | `launcher.go:206` | 1 line + `stat -f` check | **Do it** — free disk, safe fallback |
| 2 | Rank hibernation ties by `snapshot-memory` bytes | Mooring | `hibernate.go:60` | small func + unit test | **Do it** — frees the most RAM per pass |
| 3 | Per-role idle timeout from `agent_inbox` history | Mooring | `vm_hibernate.go` policy | SQL query + knob | **Do it** after the histogram is run |
| 4 | Subtract pending restores from admission headroom | Mooring | `capacity.go` | small func + test | **Queue** — needs inbox join at boot time |
| 5 | zstd the `snapshot-memory` file | Mooring | `hibernate.go` | ~1 day + ratio measurement | **Measure first** — drop if < 1.5× |
| 6 | Golden per-role snapshot + fork per task | Shale | `provider.go` spawn path | 1–2 weeks | **Park** — gated on the no-secrets precondition |
| 7 | Reviewer forked from hibernated implementor disk | Shale | `agentspawn` + provider | 2–3 weeks | **Park** — memory-drop fork is a real design job |
| 8 | CXL tiering / burst-prediction model | Mooring | — | hardware | **Reject** |

Ideas 1–4 are all inside the existing hibernation/admission code and need no
new dependency, no new deployment knob and no ADR: they are refinements of
MAQ-290/291 behaviour. Idea 5 needs one measurement. Ideas 6–7 are substrate
changes and should go through the sandbox plan + an ADR, because they change
where a guest's identity and secrets live.

## Open questions before anything is filed as a task

- What is the actual measured `snapshot-memory` size distribution on
  barceloneta, by role? (Query the hibernation log lines first — the whole
  ranking in idea 2 depends on this being wide.)
- Is `/var/lib/maquinista/vms` on btrfs or xfs on barceloneta? If ext4,
  idea 1 is a no-op and the disk win has to come from GC instead.
- Does a resumed leg reach first token faster than a fresh spawn + stage-in?
  If they are within noise there is no reason to keep a warm pool at all.
- How many legs per hour does a normal day actually carry? If peak is 4, the
  density problem is a fixture of the *bench*, not of production, and only
  ideas 1–2 are worth the ink.
