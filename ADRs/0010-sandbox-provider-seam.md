# ADR-0010: sandbox.Provider — Execution-Substrate Seam with tmux as First Backend

- **Status:** **Accepted** (2026-12-05 — the promotion clause fired: P3 proved the Firecracker substrate with measured gates on 01/12, run-log `docs/run-logs/2026-12-01-sandbox-p3.md`, and the P4 bet closed green 03–05/12 — run-logs `2026-12-03-sandbox-p4-7.md`, `2026-12-04-sandbox-p4-adopted-egress.md`, `2026-12-05-sandbox-p4-full-cycle-drive.md`. tmux remains the default backend and permanent fallback.)
- **Date:** 2026-11-30
- **Deciders:** repo owner
- **Scope:** introduces `internal/sandbox` (+ `internal/sandbox/tmux` adapter); wiring in `cmd/maquinista/reconcile_agents.go`, `cmd/maquinista/cmd_start.go`, `internal/sidecar/manager.go`, `internal/config`
- **Depends on / feeds:** plan `plans/draft/sandbox-deployment.md` rev 2 (P1–P8); ADR-0004 (barceloneta as execution box — P3 target); narrows ADR-0002 (executor port) rather than executing it as written

## Context

The sandbox deployment plan (rev 2) moves agent execution from tmux windows on
the shared host into Firecracker microVMs on barceloneta, in eight phases
(P1–P8), with **tmux as the default backend and permanent fallback through
P7**. Phase 1's contract is a seam with *zero behaviour change*: `make test`
green, and no observable change in `internal/sidecar`, `internal/monitor`,
`cmd/maquinista`.

Two prior anchors:

- **ADR-0002 (Proposed, 2026-09-21)** proposed `internal/executor`: a
  session-centric port over all 25 tmux functions (~90 call sites), with
  `TenantID` threaded from day one. Well-reasoned, never executed — the
  2–3-day migration never beat more urgent work.
- **ADR-0004 (Accepted)** picked barceloneta (owned silicon) as the execution
  box, which is where P3 will boot real microVMs.

External reference for the Firecracker phases: Anton's Nau Firecracker agent
sandbox (Go, ~2.2k lines): 3 MiB VM forks in ~150 ms, pause-vs-hibernate
priced separately, NIC-less vsock proxy — design input for P3/P4, not for
this ADR.

## Options Considered

1. **Execute ADR-0002 as written** — full executor port first, then a
   Firecracker adapter. Rejected for now: ~90 call-site edits before any
   second backend exists, and the port vocabulary (List, Alive, Rename,
   HumanUI) is only justified once a non-tmux substrate is real.
2. **Wait for Firecracker, migrate call sites directly** — no seam; every
   spawn/attach site forks on `cfg.SandboxBackend`. Rejected: worst-case
   churn, untestable in between.
3. **Narrow substrate seam now (`sandbox.Provider`), full port later if
   needed** — P1 lands lifecycle + per-instance I/O vocabulary only
   (EnsureSession/Spawn/Attach; ID/SendKeys/SendKeysWithDelay/CapturePane/
   Kill). Call sites that still need tmux-only verbs (`tmuxWindowExists`,
   `WaitForReady`, `MonitorProfile` scraping, `AttachOrSwitch` human UX) stay
   on `internal/tmux` until their phase touches them. **Chosen.**

## Decision

**Option 3.** `internal/sandbox` defines:

- `Provider` — `Backend()`, `EnsureSession(session)`, `Spawn(session, id,
  dir, cmd, env)`, `Attach(session, id)`; safe for concurrent use; Attach
  never probes liveness (same contract as today's tmux paths — liveness is
  observable only at I/O time).
- `Instance` — `ID()`, `SendKeys`, `SendKeysWithDelay`, `CapturePane`,
  `Kill`.
- Sentinels `ErrNoCapacity` (P6 admission control) and `ErrBackendUnknown`
  (resolver).

`internal/sandbox/tmux` is the first adapter: a thin wrapper over the
existing `internal/tmux` functions **unchanged** (same session handling,
window naming, send-keys semantics, error shapes). `For(backend)` resolves
`""`/`"tmux"` → tmux provider; unknown names return an error wrapping
`ErrBackendUnknown`, and **both wiring sites fall back to tmux with a log
line** — a bad env var can never strand agents offline.

Wiring (P1, behaviour-identical):

- `MAQUINISTA_SANDBOX_BACKEND` env (default `tmux`, trimmed) →
  `Config.SandboxBackend`.
- `reconcileAgentPanes`/`respawnAgent` route `EnsureSession`/`NewWindow`/
  `KillWindow` through `Spawn`/`Instance`.
- `sidecar.NewManager` gains a `prov sandbox.Provider` parameter (nil =
  tmux provider); `makeTmuxDriver` attaches through it before send-keys.
- `cmd_start` resolves the provider once per daemon and passes it down.

## Consequences

- **Positive:** Firecracker becomes an additive adapter (P3) instead of a
  rewrite; `ErrNoCapacity` gives P6 admission control a stable contract
  before the backend that enforces it; test fakes are trivial (the seam has
  no tmux dependency).
- **Negative / deferred:** ~a dozen call sites still hit `internal/tmux`
  directly (monitor profiling, bot status, planner, spawn readiness) — they
  migrate phase by phase; two vocabularies (`sandbox`, `tmux`) coexist
  during P1–P7; ADR-0002's `TenantID`-from-day-one idea is *not* honoured —
  multi-tenant context lands with the first backend that needs it (accepting
  the churn ADR-0002 warned about, because the substrate phases only touch
  spawn/attach/kill sites anyway).
- **Contract pins:** `Attach` never probes; unknown backend = fallback +
  log, never hard failure; error *classification* (`isTmuxWindowMissing`)
  stays a sidecar helper, not a port method.

## Amendment (2026-12-14): shared-ext4 incident, per-VM disk, rootfs size (MAQ-95 / MAQ-295 / MAQ-300)

**Incident.** Before PRs #87/#88, every Firecracker VM booted the one
`~/sandbox-assets/rootfs.img` **read-write**. Two concurrent boots therefore
mounted and journal-replayed the same ext4 filesystem: the second mount saw
mid-replay metadata, `/bin/sh` (and other symlinks) resolved to garbage, and
guest exec died with `ENOENT` / `can't run '/bin/sh': No such file or
directory`. This was a shared-mutable-disk bug, not an image-content or
capacity bug — sequential boots hid it because there was no concurrent
journal replay.

**Decision (per-VM disk).** `firecrackerLauncher.materializeDisk` gives every
boot its own writable sparse copy at `<runDir>/disk.img` (remove any stale
copy, then `cp --sparse=always <base> <disk>`). The shared base rootfs is
never opened read-write; `Stop()` removes the per-VM copy so teardown leaves
no disk orphan. Correctness never depends on reflinks/overlayfs (available
later as a COW optimisation). Pinned by the E2 gate (MAQ-300): two concurrent
cold boots read back distinct `path_on_host` values from each live
`config.json`, neither disk equals the base, neither serial carries
`Device or resource busy` / ext4 errors, both exec channels answer while the
pair is up, and teardown is orphan-clean. Receipt:
`docs/run-logs/2026-12-07-maq300-e2-concurrent-boot-gate.md`.

**Rootfs size policy (MAQ-295).** A 512 MiB base was evaluated and rejected
for pipeline-capable images: the pre-MAQ-492 baked base content was ~398.7 MiB
(MAQ-351), and pre-boot stage-in needs either the RO artifacts
(`worktree.tar` ~46 MiB + `task.bundle` ~36 MiB) or the RW artifacts
(`task.pack` ~36 MiB + `task.meta`, no tar) under `/stage` while extracting
`/work` and `.git`, so a 512 MiB disk hits ENOSPC (live-found on the P5
cutover, 10/12; the deployed image was rebuilt at 1536 MiB). MAQ-492 bakes the
proof toolchain, adding a measured ~381 MiB installed (base content ≈780 MiB),
so the floor remains **≥1536 MiB** with the stage headroom still intact. Also,
`mke2fs -d` produces a sparse image: the apparent `SIZE` shrinking 1G→512M does
not shrink the allocated content blocks that `cp --sparse=always` copies, so it
does not by itself make per-VM materialize faster or smaller in real bytes;
real savings need content pruning (apk/npm caches, dev deps) or overlay COW.
Receipt and measurement details:
`docs/run-logs/2026-12-14-maq295-rootfs-policy.md`.

## References

- `plans/draft/sandbox-deployment.md` rev 2 — phase gates, P3 acceptance
- `internal/sandbox/sandbox.go`, `internal/sandbox/tmux/tmux.go` — the seam
- ADR-0002 — the wider executor port this ADR defers
- ADR-0004 — barceloneta as execution box (P3 substrate)
- Anton's Nau Firecracker agent sandbox (capture 2026-11-30) — 150 ms forks,
  pause/hibernate economics, vsock proxy — input to P3/P4 design
- `docs/run-logs/2026-12-07-maq300-e2-concurrent-boot-gate.md` — concurrent-boot proof of per-VM `disk.img`
- `docs/run-logs/2026-12-14-maq295-rootfs-policy.md` — 512M evaluation and rootfs size decision
