# Reference: `agents-micro-vm` (Anton Nau / gophernaut)

> Reviewed 30/11/2026 against maquinista `b467c3f`. Companion code to the post
> ["One MicroVM per Agent"](https://antonau.tech). Read this before touching
> `plans/draft/sandbox-deployment.md`.

## What it is

One Firecracker microVM per agent session, warm snapshots shared copy-on-write,
idle-aware checkpointing, snapshot-fork, and a guest with **no NIC** whose only route
out is vsock to a host proxy that holds the credentials. ~2.2k lines of Go, single
author, no framework.

```
host                                                   guest (no NIC)
┌──────────────────────────────────────────┐           ┌─────────────────────────────┐
│ orchestrator / bench                     │  vsock    │ guest-agent (PID 1)         │
│   vm.Restore(snapshot) ×N ───────────────┼──────────►│   :10000 exec/ping/status   │
│   egress.Proxy per VM  ◄─────────────────┼───────────┤   127.0.0.1:3128 → host     │
│     allowlist + token injection          │  vsock    │   (HTTP_PROXY for tools)    │
└──────────────────────────────────────────┘           └─────────────────────────────┘
```

Source: `git@github.com:gophernaut/llm-learning`, subdir `agents-micro-vm`. Local clone
at `/tmp/agents-micro-vm`. Go 1.26.0. Direct deps: `firecracker-go-sdk`
(`v1.0.1-0.20251224190957-6fb280e993d4`), `mdlayer/vsock v1.3.0`, `logrus`, `x/sys`.

## Component map

| Path | Lines | What it actually does |
|---|---|---|
| `internal/vm/vm.go` | ~300 | firecracker-go-sdk wrapper: `ColdBoot`, `Restore`, `WaitReady`, `Exec`, `Snapshot`, `Pause`, `Resume`, `Stop`, `Status`. Raw API calls where the SDK lags Firecracker (`vsock_override` on snapshot load — the thing forks depend on; virtio-pmem). |
| `internal/proto/proto.go` | 72 | One JSON request/response **per vsock connection**. Deliberate: vsock dies across snapshot, so no long-lived stream to lose. |
| `internal/egress/proxy.go` | 232 | Host-side proxy per VM over vsock. Allowlist by host. Header/token injection **only for plain-`http://` hosts**; refuses `CONNECT` to credentialed hosts because that would need a MITM CA inside the guest. Token cache with TTL, per-socket identity, 403 body that tells the agent why, block audit. |
| `internal/idle/session.go` | 195 | Idle detection, pause (cheap, RAM resident) vs hibernate (memory written to disk, freed), background-process guard (won't freeze a guest that still has `&` work), gen-numbered checkpoints, wake on next `Exec`, transition timings. |
| `internal/vm/mem.go` | 70 | Host memory accounting from `smaps_rollup` + `MemAvailable`; RSS/anon/file split with deferred-file sharing for pmem. |
| `cmd/guest-agent/main.go` | 317 | PID 1 inside the guest: mounts, loopback, `exec` via `/bin/sh -c`, tracks in-flight **and** background work, forwards `127.0.0.1:3128` → host vsock, resets the clock from the host timestamp on every request. |
| `cmd/orchestrator/main.go` | ~250 | Demo driver: `template` (cold boot → warm → snapshot), `fork -n N`, `session` (stdin loop + idle mode). |
| `cmd/bench/main.go` | ~400 | Cold boot / restore / fork / pause-resume / hibernate-wake latency + per-VM memory → CSV + charts. |
| `scripts/setup-host.sh` | — | Host preflight (Linux, `/dev/kvm` rw, cgroup v2, swap, nested-virt, Go) + downloads Firecracker v1.17.0 and the CI guest kernel + checks guest config (`VIRTIO_VSOCKETS`, `PMEM`, `FS_DAX`, `VMGENID`). |
| `scripts/build-rootfs.sh` | — | Ubuntu squashfs → ext4 with `guest-agent` as init, extra packages via chroot, 4 KiB blocks for DAX, `/etc/hosts` pinned because there is no DNS without a NIC. |

## Measured facts we can cite

From the repo's own README/bench (host: i7-6700K, **bare metal**; guest 512 MiB / 2 vCPU):

- Cold boot and fork-to-ready are **sub-second / ~150 ms** class; 64 forks ≈ **4 GiB** of
  free host RAM.
- **Snapshot = one guest-memory-sized file** (512 MiB default), plus ~3 GB of base disk.
- Host kernels Firecracker supports: **5.10 / 6.1 / 6.18**. Anything else is untested.
- Needs **cgroup v2** — restore latency is bad on v1.
- `virtio-pmem` needs **> 39 physical address bits**; many client Intel CPUs make KVM
  reject the region with `EINVAL`, so `MODES=block` is the fallback. Pmem is the COW
  sharing trick; block loses it.
- **Crowded-host warning, quotable:** in the density run (8 starts in parallel), forks
  took anywhere from 2 s to over 2 minutes to become ready. The author explicitly says
  the latency numbers from that run aren't worth quoting. Concurrency control is not
  optional.
- Per-VM cost must be read as **PSS/private memory**, not RSS (RSS double-counts shared
  pages).

## The three gaps that decide the integration

These are not nitpicks. Each one is a piece of maquinista that has nowhere to run inside
Anton's guest:

1. **No PTY.** `Exec` is one-shot `sh -c` with captured stdout/stderr. Maquinista drives
   an **interactive TUI** (`claude`, `opencode`, `pi`) with keystrokes and reads a screen
   back. Without a PTY there is no runner, so there is no product.
2. **No filesystem RPC.** No read/stat/readdir/tail. `internal/monitor` tails
   `~/.claude/projects/*.jsonl` from the host; inside a guest that file is unreachable,
   so no transcript, so no `agent_outbox` rows, so the whole relay pipeline goes silent.
3. **No per-agent durable disk.** The rootfs is a shared base (pmem, or a block file).
   There is no writable per-agent layer, so an agent's workspace evaporates at snapshot
   restore and the guest can't be rebuilt from Postgres.

Everything else Anton's repo does, we want. Everything maquinista already has, it doesn't
try to do.

## Verdicts

| Component | Verdict | Why |
|---|---|---|
| `vm.go` (FC wiring, vsock, snapshot) | **Reimplement, don't copy** | The value is the hard-won detail (pinned SDK commit for `vsock_override`, pmem+DAX rootfs, one-conn-per-call). ~250 lines to re-derive with the recipe in hand. Also: no license (below). |
| `proto.go` | Reimplement | 70 lines, and our schema diverges anyway (we need PTY attach + file ops + stream multiplexing). |
| Guest agent | **Reimplement with PTY + file RPC** | Its exec model is not our exec model. The parts worth keeping verbatim in spirit: clock reset on every request, in-flight/background work reporting, egress forwarding. |
| Egress proxy | **Reimplement; steal the design** | The security reasoning is the prize: allowlist from **our DB** per agent, header injection on plain-HTTP only, refuse `CONNECT` to credentialed hosts, token TTL cache, 403 with a diagnostic body, audit every block. |
| `idle/session.go` | **Port nearly 1:1** | Small, and pause-vs-hibernate + background-work guard + gen checkpoints is exactly the lifecycle we need. Maps to `agents.status`. |
| `vm/mem.go` | Port the idea | We need the same accounting for admission control on a 16 GB box. |
| `setup-host.sh` | **Reuse as our Phase 0 probe list** | Same probes; run them against barceloneta and record the answers. |
| `build-rootfs.sh` | Reuse the recipe | Plus our runners installed, and a guest init that isn't systemd. |
| `bench` harness | **Reuse as acceptance gate** | Gives us barceloneta numbers in the same shape as his, so the plan has a scoreboard. |
| `cmd/orchestrator` | Skip | Demo driver. We have `cmd/maquinista`. |

## What it does not have (and we do not get for free)

| Missing | Consequence for us |
|---|---|
| Admission control / capacity accounting | A 16 GB host happily accepts an 11th VM and then the box drops off the tailnet. We must gate on measured free RAM. |
| Any durable state | His sessions live in Go structs. Ours must be rows; the orchestrator must reconcile after a crash. |
| Identity / tenant / quota | Socket identity is an API path. Ours is an agent + workspace. |
| Cost accounting | No CPU-seconds or memory-seconds per agent. The dashboard KPIs need it. |
| Hardening: jailer, seccomp tuning, cgroups per VM | Explicit in his README. We close the cgroup hole with a systemd scope per VM; jailer is out of scope for v1 (documented). |
| Multi-tenant snapshot safety | "Same snapshot, same secrets" + shared memory as a side channel. One snapshot per **tenant**, never across tenants. |
| Artifact/log sink | `maxOutput` truncation only. We need the transcript stream and capped artifacts. |
| Runner semantics | No resume flags, no soul injection, no readiness markers. That's `arch/runners.md`, unchanged by any of this. |

## License

No `LICENSE`/`COPYING` anywhere in the repo (checked `maxdepth 2` and grepped for
`licen[cs]e|copyright|MIT|Apache` across `.go`/`.md` — only `omitempty` tags and README
prose matched). Default position is **all rights reserved**.

Consequence: **reimplement from the design, do not vendor the files.** Credit Anton in
the ADR and in the plan. If we later want to lift code verbatim, ask him for MIT/Apache
first — one message, and it removes the whole question.

## What we take

1. **Topology**: no NIC, vsock-only, host-side credentialed egress proxy. Unprivileged
   Firecracker on a box we don't want to give `NET_ADMIN` to.
2. **Snapshot-fork economics**: hibernate → the agent costs disk, not RAM. This is what
   makes an always-on agent fleet fit on a 16 GB machine.
3. **Idle lifecycle**: pause vs hibernate, background-work guard, generation numbers.
4. **The honest limits list**, which becomes the risks section of our plan.
5. **The bench harness** as the acceptance scoreboard.

## What we don't

1. His exec protocol (we need PTY + streams).
2. His demo orchestrator.
3. Any verbatim code, until a license exists.
