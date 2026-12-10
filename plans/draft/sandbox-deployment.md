# Plan: Sandbox Execution — Firecracker on barceloneta

> **Status: draft rev 2 (30/11/2026).** Supersedes rev 1, which was k8s-first
> (`brisakube` + Kata `kata-fc` + E2B stepping stone). Rev 2 keeps the
> `sandbox.Provider` seam from rev 1 unchanged in spirit and moves the **primary host to
> barceloneta**, the box the fleet already runs on. k8s/Kata is demoted to Appendix A,
> E2B to Appendix B.
>
> Evidence for rev 2: `reference/agents-micro-vm-review.md` (Anton Nau's measured
> Firecracker substrate) + barceloneta's own operational history.
>
> **§0 principle applies: Postgres is the system of record.** Nothing in this plan moves
> durable state out of Postgres. A VM is a *process*; its truth is a row.

---

## 1. Why

Today every agent is a tmux window running an interactive CLI on the shared host.

| Problem | Symptom already observed |
|---|---|
| No isolation | An agent's `rm -rf`, `go test ./...`, or a rogue build shares the host with 18 siblings and the Postgres they all depend on. |
| No resource enforcement | One heavy test run took barceloneta off the tailnet for 30+ minutes (03/10). |
| No per-agent disk boundary | Workspaces are host directories; scratch in `/tmp` (2.7 GB, and it's the default `RunDir` in Anton's code — we must not inherit that). |
| No cheap stop | A stopped agent is still a process, or a `--resume` that reloads minutes of context. |
| No horizontal story | 19 panes on a 16 GB mini PC is the ceiling, and it's a soft ceiling. |

The bet: **an agent that is asleep costs disk, not RAM.** Hibernate a microVM and it
becomes one 512 MiB file; wake it in ~150 ms. That is what makes an always-on fleet of
tens of agents fit on hardware we already own, instead of renting a cluster.

## 2. Decision

| Option | Verdict |
|---|---|
| **Firecracker microVMs, self-hosted on barceloneta** | **Primary.** Only host we own; `vsock`-only guest means Firecracker runs unprivileged (no TAPs → no `NET_ADMIN`); snapshot/hibernate is the economics. |
| tmux on the host | **Stays the default provider** through P7. Never deleted; it is the fallback when the substrate misbehaves. |
| E2B managed | Overflow/burst only (Appendix B). Costs per second, and sends our agents' traffic to a third party. |
| Kata on `brisakube` (k3s/Hetzner) | Parked (Appendix A). Revives only if barceloneta's kernel can't host Firecracker, or when we need >1 host. |
| gVisor | Rejected. Syscall-heavy CLIs (`git`, `node`, `claude`) pay 2–5× in ptrace mode for a weaker boundary than KVM. |
| Nested LXC for the VMs | Fallback only if the host kernel is a problem. Firecracker needs `/dev/kvm`; passing it into a PVE LXC is possible (`lxc.mount.entry`) but adds a layer whose own kernel is still the host kernel — it buys isolation of the VMM process, not of the guest. |

## 3. Host: barceloneta reality check

Known today (from `barceloneta-ops`): ASUS NUC, Core 3 100U (Raptor Lake-U, 6c/12t, 15 W),
**16 GB RAM**, 1 TB NVMe (`/home` ~834 G free, `/tmp` only 2.7 G), PVE 9 on Debian 13,
LXC 101/102, single-node k3s (substrate pilot), and `maquinista.service` already running
the orchestrator + ~19 tmux panes + PG17 on `:5434`.

Measured headroom: baseline ~3.9 GB used; a deliberate 7 GB hog left 4.7 GB available
without OOM (drill B, 02/10). So the envelope is real but thin.

### Phase 0 — measured on barceloneta (30/11/2026)

**Already run; recorded in `docs/run-logs/2026-11-30-sandbox-p0.md`.** The block below is
the re-runnable recipe, the table under it is what the host actually answered. Gates are
pass/fail; a failed gate stops the phase, it does not get "worked around".

```bash
# 1. KVM present and usable by a non-root user
ls -l /dev/kvm && id && getent group kvm

# 2. cgroup v2 (Firecracker's snapshot docs call out bad restore latency on v1)
stat -fc %T /sys/fs/cgroup          # expect: cgroup2fs
mount | grep -m1 cgroup

# 3. Host kernel — Firecracker tests 5.10 / 6.1 / 6.18
uname -r

# 4. Physical address bits — virtio-pmem needs > 39
grep -m1 'address sizes' /proc/cpuinfo
#    39 bits => pmem will be rejected by KVM (EINVAL): plan for block mode

# 5. Filesystem of /home — decides whether per-agent disks can be reflinks
stat -f -c '%T' /home
#    btrfs => `cp --reflink=always` gives instant, space-shared per-agent rootfs
#    ext4  => sparse overlay files, budget real bytes

# 6. RAM envelope with the current fleet up
free -m; systemd-cgtop -1 --iterations=1 | head -15

# 7. Swap (Firecracker's setup script warns; swap + hibernate snapshots interact badly)
swapon --show

# 8. Disk for snapshots (512 MiB per hibernated agent)
df -h /home /tmp

# 9. Nested virt flag (only matters if we ever put the VMM inside a guest)
ls /sys/module/kvm_intel/parameters/ | grep -i nested
```

**What the host answered (30/11/2026)**

| # | Probe | Actual | Verdict |
|---|---|---|---|
| 1 | `/dev/kvm` rw | `root:kvm 660`, ACL only for `Debian-gdm`; `open()` → `EACCES` | **failed → fixed** (`setfacl -m u:barceloneta:rw` live + `usermod -aG kvm`; re-verified `KVM_GET_API_VERSION=12`) |
| 2 | cgroup v2 | `cgroup2fs` | pass |
| 3 | Host kernel | `7.0.14-19-pve` | **untested by Firecracker** (5.10/6.1/6.18) → bench before P5 |
| 4 | Address bits | `39 bits physical, 48 virtual` | **block mode** — no pmem/COW |
| 5 | `/home` fs | `ext4` | **no reflink** — overlays cost real bytes |
| 6 | RAM | 15 543 total / 3 950 used / **11 592 available** | pass (comfortable) |
| 7 | Swap | 15 931 MB, swappiness 60 | tune to 10 before P5 |
| 8 | Disk | `/home` 758 G free, `/tmp` 2.7 G | pass — everything on `/home` |
| 9 | Nested virt | `Y` | noted, unused |

Two design consequences are therefore settled: **block mode** (per-agent sparse overlay,
1.2 GB rootfs target, GC from P2) and **ext4** (no cheap clones). The open unknown is the
kernel — a bench question in P2, not a build blocker.

**Gates**

| # | Gate | If it fails |
|---|---|---|
| 1 | `/dev/kvm` rw for the service user | Stop. No Firecracker. Revisit Appendix A. |
| 2 | `cgroup2fs` | Try `systemd.unified_cgroup_hierarchy=1`; if PVE can't, accept but expect slow restore and re-measure. |
| 3 | Kernel 5.10/6.1/6.18 | **Not a hard stop**: cold boot is the well-trodden path. If snapshot/restore misbehaves on the PVE kernel, P2 still ships with `hibernate` disabled behind a flag, and we re-plan. Record the exact failure. |
| 4 | Address bits | `>39` → pmem/COW mode. `39` → block mode + reflink overlay. Both are supported designs, pick at P4. |
| 5 | `/home` fs | btrfs → cheap per-agent disks. ext4 → smaller rootfs (1.2 GB target) and a `sandbox_gc` sweeper from day one. |
| 6 | ≥ 5 GB available with fleet up | Reduce baseline first (the `go test` load and any idle pane is fair game). |
| 8 | ≥ 100 GB free on `/home`, and **nothing** on `/tmp` | Run dir + snapshots live under `/home/maquinista/sandbox/`. Never `/tmp`. |

## 4. Substrate design

```
host                                                          guest (no NIC)
┌────────────────────────────────────────────────────┐        ┌──────────────────────────┐
│ maquinista orchestrator                            │        │ guest init (our agent)   │
│  sandbox.Provider = firecracker                    │ vsock  │  PID 1                   │
│   · admission gate (free RAM / MAX_VMS)            │        │  ├ PTY  ─ runner TUI     │
│   · one FC process per agent, systemd scope        │◄──────►│  ├ transcript tailer     │
│   · sandbox_vms rows + pg_notify                   │  mux   │  ├ file ops (read/tail)  │
│   · reconcile on boot                              │        │  └ 127.0.0.1:3128 fwd    │
│  egress proxy (allowlist + creds, from DB)         │        │                          │
│  snapshot store /home/maquinista/sandbox/snap      │        │  /work  (writable overlay)│
└────────────────────────────────────────────────────┘        └──────────────────────────┘
```

Three things we build that Anton's repo does not have, in order of importance:

1. **PTY instead of `exec`.** The runner (`claude`/`opencode`/`pi`) is a TUI. The guest
   init owns the PTY master, keeps a 256 KiB scrollback ring, and streams raw bytes to
   the host. Detach/attach is free; a snapshot kills the vsock connection and the host
   reattaches to the same PTY with replay — which is also the correct answer to
   "vsock does not survive a snapshot".
2. **File RPC + transcript stream.** `read/stat/readdir/tail` over the control stream, so
   `internal/monitor` can keep tailing the runner's JSONL (`~/.claude/projects/*.jsonl`
   etc.) with the existing parsers. Without this, no `agent_outbox`, no relay, no product.
3. **Per-agent writable disk.** Base rootfs read-only + per-agent writable image:
   btrfs reflink if available, else sparse overlay; guest init mounts base + overlay. The
   agent's scratch lives at `/work`; the *workspace* (git worktree) still lives on the
   host and is not VM-visible in v1 — VM agents get a clean checkout via the egress proxy
   instead of a mount.

### Wire protocol

One vsock connection **per session**, multiplexed by stream id — a deliberate departure
from Anton's one-connection-per-call, because a PTY needs a stream:

```
frame: [u8 stream][u32 len][payload]
  0 = pty bytes        (both directions, host sends keystrokes + resize as 0x01 escape)
  1 = control          (JSON: pty.open/resize/signal, file.stat/read/tail, stats)
  2 = transcript       (guest → host, JSONL lines already parsed to TranscriptEvent)
  3 = egress           (guest → host, HTTP proxy bytes)
```

## 5. What we build

| Package | ~LOC | Contents |
|---|---|---|
| `internal/sandbox` | 150 | `Provider`, `Instance`, `Driver`, `Tailer`, `Stats`, errors. Seam only, no backend logic. |
| `internal/sandbox/tmux` | 200 | Existing tmux behaviour behind the interface. **Must be behaviour-identical** to today. |
| `internal/sandbox/firecracker` | 350 | FC process lifecycle, snapshot/restore, vsock dial, mux, systemd scope per VM, memory accounting. |
| `internal/sandbox/guest` (Go, static, linux/amd64) | 450 | PID 1: mounts, loopback, PTY, scrollback ring, file ops, transcript tailer, clock reset, egress forwarding. |
| `internal/egress` | 250 | Allowlist from DB per agent, plain-HTTP credential injection, refuse `CONNECT` to credentialed hosts, token TTL cache, audit rows. |
| `internal/sandbox/idle` | 200 | Idle detection, pause vs hibernate, background-work guard, generation counter. |
| `cmd/maquinista/sandbox_*.go` | 250 | `sandbox image build`, `sandbox vm ls/logs/stop`, `sandbox bench`. |

Total ≈ 1.5k Go, plus `scripts/build-rootfs.sh` (ext4, guest init = our binary, no
systemd) and a CI job that builds the rootfs artifact.

## 6. State, lifecycle, reconcile

Migration `0NN_sandbox_vms.sql`:

```sql
create table sandbox_vms (
  agent_id     text primary key references agents(id) on delete cascade,
  backend      text not null default 'firecracker',
  vm_id        text,              -- FC instance id
  gen          int  not null default 0,
  state        text not null,     -- starting|running|paused|hibernating|hibernated|stopped|lost
  guest_cid    text,              -- vsock cid
  snapshot_path text,
  mem_bytes    bigint,
  cpu_ms       bigint,
  created_at   timestamptz not null default now(),
  updated_at   timestamptz not null default now()
);
```

Also: catalog entry in `arch/database.md` (repo rule: `arch/` stays in sync), and
`agents.sandbox_backend text default 'tmux'` as the per-agent opt-in that makes the
cutover reversible.

States map onto `agents.status`; every transition fires `pg_notify('agent_status')` so the
dashboard keeps working unchanged.

**Reconcile** (the payoff of Postgres-as-truth): on orchestrator boot, for each row in a
non-terminal state, check the FC process — alive → adopt; gone → `lost`, then either
re-hibernate-from-last-gen or respawn cold, per a `sandbox_respawn` policy. A host reboot
must leave zero zombies and zero lying rows.

**Hibernate economics** (the reason this plan exists):

| Agent state | RAM | Disk | Wake |
|---|---|---|---|
| running | 512 MiB + ~64 MiB VMM | overlay only | — |
| paused | 512 MiB resident | overlay | instant |
| hibernated | **0** | ~512 MiB snapshot + overlay | ~150 ms class |

19 agents laid out as 3 running + 16 hibernated ≈ 1.7 GB RAM + ~10 GB disk, on a box with
~11 GB free. Today those 19 panes cost RAM 100% of the time.

## 7. Egress and credentials

Guest has no NIC, no DNS, no TLS trust store of its own. `HTTP_PROXY=127.0.0.1:3128`,
guest init forwards to the host over vsock, host proxy:

- looks the allowlist up **per agent** in Postgres (`sandbox_egress_rules`: agent_id,
  host, scheme, credential_ref);
- for allowlisted plain-`http://` requests it performs the upstream call itself (TLS from
  the host, following redirects *within* the allowlist), injecting `Authorization`;
  the guest never holds the token;
- refuses `CONNECT` to credentialed hosts — a TLS tunnel would need a MITM CA inside the
  guest, which is exactly the thing we are trying to stop paying for. A 403 with a
  diagnostic body tells the agent what to do instead;
- redirect to a non-allowlisted host = 403, not a silent pass;
- writes an audit row per allowed host and per block.

Git works through this: the guest clones `http://github.com/org/repo` with no credentials;
the proxy injects Basic auth upstream. This is why we don't need a host workspace mount in
v1.

## 8. Capacity and admission

Not optional. The crowded-host warning from Anton's bench (forks taking 2 s → 2 min when 8
started at once) and barceloneta's own incident history say the same thing: without a gate,
the host degrades into an unusable box that also happens to be the Telegram bot.

```go
// admission: refuse before FC starts, never after
if freeMB()-reserveMB < vmMB+slack { return ErrNoCapacity }  // task stays queued in Postgres
```

Config: `SANDBOX_MAX_VMS=8`, `SANDBOX_VM_MEM_MB=512`, `SANDBOX_RESERVE_MB=1500`,
`SANDBOX_IDLE_HIBERNATE=10m`. `ErrNoCapacity` is not an error the user sees: the existing
task queue already holds work; the agent simply stays `queued` until a slot frees or an
idle agent hibernates (which the idle watcher does proactively when free RAM < reserve).

## 9. Phases

| Phase | Deliverable | Gate |
|---|---|---|
| **P0** | Probe log in `docs/run-logs/` | Every gate in §3 answered with real output. **Stop if KVM/cgroup fail.** |
| **P1** | `sandbox.Provider` seam + `tmux` implementation | `make test` green; `git diff` shows zero behaviour change in `internal/sidecar`, `internal/monitor`, `cmd/maquinista` pane paths. |
| **P2** | Firecracker backend: boot a guest, run one command, kill it | `maquinista sandbox vm run -- echo ok` exits 0 on barceloneta; no orphan FC process afterwards. |
| **P3** | vsock exec channel + rootfs with the guest-agent installed | Cold boot → agent-ready **743 ms** measured on barceloneta; exec roundtrip + exit-code propagation over vsock; teardown clean. **Done 01/12 — run-log `2026-12-01-sandbox-p3.md`.** PTY + transcript and the orchestrator claude session move to P4 (guest-agent growth contract). |
| **P4** | PTY + transcript stream on the P3 exec channel → first real runner session in a VM (**pi + z.ai GLM** — 03/12 decision, no Anthropic key on the box), driven from the orchestrator; egress proxy + DB allowlist + git clone through it | A real runner session (pi on `glm-5.3-flash`) whose assistant turns land in `agent_outbox` and reach a Telegram topic. **This is the whole bet; nothing after it matters if it fails.** Agent clones a private repo inside the guest without ever holding a token; a non-allowlisted host gets 403 + audit row. |
**P4 splits in four** (02/12): P4-4 runner profiles + transcript egress and P4-5 box gates are **done** — run-log `2026-12-02-sandbox-p4-gates.md` (boot 926–935 ms with PTY answered, PTY escape/signal intact, transcript mirror byte-identical incl. rotation, 3× spawn/kill with zero orphans). **P4-6 egress proxy done** (02/12): proxy core (allowlist, credential injection, redirect policy, audit — fail closed) + plumbing (host `<uds_path>_5004` listener, guest loopback forwarder `127.0.0.1:3128` → vsock 5004, `Provider.Egress` env injection, `Instance.closers[]` lifecycle) — 7 unit proofs PASS, integration run-log `2026-12-02-sandbox-p4-egress-integration.md`; the git-clone-through-the-proxy proof folds into P4-7. **P4-7 gate legs green (03/12):** full box suite a–h **8/8 PASS, 13.25 s** on the rebaked rootfs — run-log `2026-12-03-sandbox-p4-7.md` (boot 727 ms spawn / PTY ready 928 ms; transcript 155/155 + 265/265 byte-identical across rotation; 3× kill cycles 928/921/932 ms, zero orphans; egress — proxy env in PTY, example.com 403 + audit rows, git clone via CONNECT, z.ai accepts the injected credential; **gate h = real pi 0.73.1 session in the guest, actual GLM-5.3-Flash answer through the proxy** — `PI_ZAI_GATE_OK`, 4.8 s). Three root causes fixed on the way: guest `lo` never up (`c2dabb0`), busybox `HOME=/` making every unset-HOME fallback dead code (`d58ec68`), undici tunneling plain http via CONNECT against the absolute-form credentialed proxy (baked preload `proxyTunnel:false`, `e3aafab`+`b92d452`). **Still open for the row's gate:** ~~the *orchestrator-driven* E2E — a real pi session via the daemon whose assistant turns land in `agent_outbox` and reach a Telegram topic~~ → **closed below**. **P4-8 adopted-VM survival (04/12):** the restart-survival chain proven end to end on the box — adopt → promote (`stopped → running`) → egress re-serve on the stable UDS → transcript follow resumption → vm session discovery → drive into the guest pi (run-log `2026-12-04-sandbox-p4-adopted-egress.md`; the dead-zone root cause: `pool` built *after* `sandboxProvider(cfg, pool)`). **Row CLOSED (05/12):** the orchestrator-driven E2E ran green — drive #22 in one 5 s shot: inbox INSERT → sidecar → VM PTY → pi → OpenRouter model → `bash` tool *inside the guest* → assistant reply → transcript mirror → monitor → `agent_outbox` routed → relay → `channel_deliveries telegram sent`; runner pivot: `nemotron-3.5-lightning:free` via OpenRouter carries the whole chain (no funded key needed — the z.ai 1113 blocker dissolved); fixes on the way: the `runner_type='vm'` window-marker leaking into `DefaultRunner` (cold-restart dead-zone) and the empty spawn env vs the replace-mode guest PTY (run-log `2026-12-05-sandbox-p4-full-cycle-drive.md`). **P4 CLOSED.** **Runner decision (03/12, Otavio): pi + z.ai GLM, not claude/anthropic** — no Anthropic key exists on the box; the default sandbox runner is pi on `glm-5.3-flash` with the box-verified zai/openai-completions config baked into the rootfs (guest gets a placeholder `ZAI_API_KEY`; the egress proxy rewrites the scheme and injects the real Authorization host-side from `MAQUINISTA_EGRESS_CRED_ZAI`, auto-sourced in cmd_start from the daemon's `ZAI_API_KEY`).

| **P5** | Pause / hibernate / wake + `sandbox_vms` + reconcile | Kill -9 the orchestrator: on restart no zombies, no lying rows. Hibernate→wake resumes the same conversation via `--resume` and PTY reattach. |
| **P5-cutover** (pipeline roles, ADR-0021) | implementor/fixer/merger join `GuestCapableRoles` once MAQ-301 (stage-in) + MAQ-302 (git relay) + MAQ-303 (vsock completion) are green; one real ticket through implementor → reviewer → fixer → merger with EVERY leg inside a VM; then the production flip | Run-log `docs/run-logs/2026-12-p5-cutover.md` with fresh numbers; zero `is host-bound` pin lines for pipeline roles in the journal after the flip; one full task merged from VMs. **LANDED 10/12 (MAQ-304)** — box proof green, ADR-0021 amended, prod flipped. tmux stays the default fallback through P7 (ADR-0010); healer/arbiter remain host-bound. |
| **P6** | Admission + idle hibernation + stats in the dashboard | 8 VMs up, host responsive (tailnet ping < 100 ms, no OOM); 9th request queues instead of launching. Free-RAM-triggered hibernation observed in the log. |
| **P7** | Cutover by cohort, `agents.sandbox_backend` | One canary agent on Firecracker for 24 h of real traffic, zero dropped messages, then widen. tmux remains the default until the canary is boring. |
| **P8** | Parked: k8s/Kata, E2B overflow, jailer + seccomp, multi-host | — |

Rough effort: P0 a morning, P1 a day, P2–P3 two to three days, P4–P6 two days, P7 a soft
week of watching. This is not a weekend.

## 10. Risks

| Risk | Honesty | Mitigation |
|---|---|---|
| **PVE kernel is outside Firecracker's tested list** | The single biggest unknown. | P0 measures it; bench before building. Cold boot is the well-trodden path, so worst case we ship without hibernate and keep the economics promise for later. |
| **No pmem (`39` address bits)** | Loses the shared-COW trick; per-agent disks become real bytes. | Block mode + btrfs reflink if `/home` is btrfs; small rootfs (1.2 GB); GC sweeper from day one. |
| **RAM math is thin** (16 GB, 19 panes, PG, PVE, media) | Already caused a 30 min tailnet outage. | Admission gate in P6 is a *precondition*, not a nice-to-have; baseline diet during P0. |
| **Single host** | barceloneta dies → every agent dies, including the bot that would tell you. | tmux provider stays; snapshots on `/home`; move the bot/DB to a second host before we depend on VM agents for money. Appendix A is the multi-host path. |
| **Snapshot carries secrets** | "Same snapshot, same secrets" — forks inherit userspace PRNG state and cached tokens. | Credentials live in the host proxy, never the guest; one snapshot per tenant, never across tenants. |
| **Shared memory is a side channel** | Anton's README says it plainly. | Per-tenant snapshot families; no cross-tenant pmem/reflink sharing. |
| **Host reboot loses VMs** | Postgres remembers, the VMs don't. | Reconcile loop (P5) makes this a 30 s event, not a manual cleanup. |
| **Reimplementation, not reuse** (no license in his repo) | ~1.5k LOC that could have been ~800. | Written from the design with the recipe in hand; ask Anton for MIT/Apache — if granted, we swap in his `vm.go`/`egress` internals later. |

## 11. Out of scope (v1)

jailer + per-VM seccomp profile, live migration, GPU, Windows/macOS hosts, multi-host
scheduling, host-workspace mounts into guests, per-agent network namespaces (there is no
NIC — that's the point), firecracker diff snapshots (developer preview).

## 12. Relation to other plans

- `active/retire-legacy-tmux-paths.md` — **do not retire tmux**; it becomes a provider.
  The `SendKeysWithDelay` call sites move behind `sandbox.Driver`, they don't disappear.
- `active/per-agent-sidecar.md` — the sidecar becomes the PTY-attach owner. Land the
  sidecar first or build its loop into `Driver`; don't end up with two.
- `active/detached-processes.md` — the FC supervisor wants the same `daemonize` helper
  as `orchestrator start` / `dashboard start`.
- `active/productization-saas.md` — per-tenant quotas (`SANDBOX_MAX_VMS` becomes
  per-tenant), and per-tenant snapshot families.
- `active/dashboard-cost-sse.md` — `sandbox_vms.mem_bytes/cpu_ms` is the feed for
  per-agent cost.
- ADR to write when P3 lands: **"Sandbox substrate: Firecracker microVMs, vsock-only,
  host-side egress"** — records the barceloneta-first decision, the no-license
  reimplementation, and Anton's measurements as the baseline we benchmark against.

## 13. Verification (copy-paste)

```bash
# substrate smoke, one agent
./maquinista sandbox image build                 # rootfs + guest init
./maquinista sandbox vm run -- echo ok
./maquinista sandbox vm ls                       # state from sandbox_vms, not memory

# the real gate: a runner inside a VM
./maquinista sandbox vm run --agent <id> -- claude
#   → drive it from Telegram; assistant turns must appear in agent_outbox

# economics
./maquinista sandbox bench --modes cold,restore,hibernate --iters 20
#   → docs/run-logs/, same CSV shape as Anton's bench so the numbers compare

# capacity
for i in $(seq 1 10); do ./maquinista sandbox vm run -- echo $i & done
#   → first 8 start, 9th and 10th return ErrNoCapacity and the task stays queued

# crash safety
sudo systemctl restart maquinista && ./maquinista sandbox vm ls
#   → no zombie FC processes (pgrep -c firecracker), states coherent
```

---

## Appendix A — k8s / Kata (parked, not deleted)

Rev 1's stack: `brisakube` (1× cx23 + 2× cx33, k3s v1.33 / MicroOS, Kata `kata-fc`
RuntimeClass, ArgoCD, GHCR). Kept because it is the **multi-host** answer and because the
substrate pilot already ran Kata + Cloud Hypervisor on the single-node cluster.

Revives when: (a) barceloneta's kernel can't host Firecracker, or (b) we need a second
host for HA, or (c) per-tenant isolation demands a real cluster boundary. At that point
the work is: same `sandbox.Provider` interface, a `kata` backend, pod-log tailing instead
of vsock. The seam is why rev 1 wasn't wasted.

## Appendix B — E2B (overflow only)

A managed backend behind the same interface, for burst above `SANDBOX_MAX_VMS`. Costs per
second, moves agent traffic off our hosts, and its sandbox image is not our rootfs.
Use for: a one-off 20-agent fanout, not for the fleet. `E2B_API_KEY` lives in the service
env, never in the repo or the guest.
