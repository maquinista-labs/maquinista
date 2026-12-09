# ADR-0014: MicroVM sandbox for agent runners

## Context
Tmux sessions live on the host — if `maquinista` crashes or gets OOM-killed, panes die with it. Sandboxing agents in Firecracker microVMs isolates resource usage, snapshot state, and lets the orchestrator control CPU/memory per session from a DB-configurable pool. No NIC: vsock is the only channel to the host, so guests are text-only by construction.

## Decisions
1. **Firecracker as the backend.** Process-per-session microVM, each booting its own writable copy of the rootfs image (`launcher.materializeDisk`: stale copy removed, then one `cp --sparse=always` per boot — concurrent VMs must never journal-replay one shared ext4; pinned by gate E2, MAQ-300). No openrc, no systemd — busybox init launches the guest-agent directly.
2. **PTY via vsock port 5002.** The guest-agent owns the PTY master and streams raw bytes to the host through a FramePty binary framing layer. Host-side `Instance.SendKeys`/`CapturePane`/`Kill` are all done over this port.
3. **Transcript follow via vsock port 5003.** Glob-based file watching inside the guest: waits for first match, follows newest by mtime, rotates on new files. Each rotation announces a `FrameTranscriptFile` header before data starts. The host side keeps an append-only mirror under `<RunDir>/<agentID>/transcript/*.jsonl`, byte-identical to the guest source.
4. **One connection per session, multiplexed by stream ID.** Departure from Anton's repo (one-connection-per-call). A PTY needs one persistent bidirectional stream; transcript follow and exec share the same vsock mux.
5. **Snapshot / restore via FC native API.** Snapshot captures the entire VM memory+disk state. Restore reopens the api-sock and vsock handles. The PTY client replays its last `CapturePane` output on attach (scrollback fill), then drains any buffered bytes still flowing in.
6. **No network stack in the guest.** `/etc/inittab` has no networking service, `/etc/network/` is removed, and the rootfs is built without udev/resolvconf/systemd-networkd — credentials and workspace repos never leave the host. P4-6 adds a proxy path: outbound HTTP goes through the egress listener on the host unix socket `<uds_path>_5004`; the guest's loopback forwarder pipes requests there over AF_VSOCK CID 2 port 5004, so TLS and secrets stay entirely host-side.
7. **Runner profiles are static tables** (`internal/sandbox/runner`). Each profile names the binary, static args, env vars, and (if applicable) a JSONL glob for transcript egress. `opencode` is profiled but has no glob — its conversation lives in SQLite which the monitor reads directly on the host path.
8. **Disk images:** per-VM sparse full copies (`cp --sparse=always`), not overlay files: the shared base rootfs is never opened rw (two kernels replaying one ext4 was the concurrent-boot failure mode; `Stop()` removes the per-VM copy, so teardown orphans nothing on storage). Btrfs reflinks stay an option where the filesystem supports them; correctness never depends on it.

## Consequences
- **Orphan run dirs are swept by the daemon doctor (MAQ-293).** The
  no-orphan rule (launcher `Stop()` removes the per-VM disk copy) only
  holds on paths that run code: a daemon SIGKILL, host crash or hand-
  killed FC process strands the per-VM run dir — `disk.img` (≥400MB
  materialized rootfs), `serial.log`, `api.sock`/`vmux.sock*` sockets —
  and the next spawn of the same agent materializes a fresh disk next to
  the stale one. The doctor sweep loop's firecracker arm
  (`internal/doctor` → `firecracker.SweepOrphans`, every sweep pass under
  a firecracker backend) collects those artifacts from dirs no live
  process binds (`/proc` cmdline: `--api-sock`/`--config-file` name the
  run dir), past a just-booted grace
  (`MAQUINISTA_DOCTOR_ORPHAN_GRACE`, default 5 m), skipping
  `snapshot-*` dirs (hibernated/restorable). The durable record
  (`transcript/`, `config.json`, `profile.txt`) stays; collection is
  logged with reclaimed bytes, never carded. See
  `arch/agent-lifecycle.md` §doctor.
- **Boot time gate (P3):** cold boot measured from kick-off to "guest agent ready" frame must be < 3s on barceloneta.
- **vsock does not survive snapshot.** The host reconnects after restore and replays the scrollback ring.
- **Snapshots break the vsock connection.** Kill-and-restage is the fallback during resume — the instance becomes a new vsock handle.
- **Egress proxy.** The guest has no NIC but can reach outbound HTTP through the host egress listener (`<uds_path>_5004`): the allowlist lives in the DB, credential injection happens host-side via the `MAQUINISTA_EGRESS_CRED_` env convention, and redirect-following is performed by the host so TLS never touches the VM. Children inherit `HTTP_PROXY` set to the loopback address; NO_PROXY keeps loopback direct.
- **Git relay (MAQ-302, ADR-0021 unblock #1).** `internal/sandbox/gitrelay` closes the credentialed-git half of the guest boundary without weakening the egress model: an agent with a `sandbox_egress_rules` row `host='git.relay'` gets the relay mounted in-process on its egress Proxy (`Proxy.LocalRoutes` — same allowlist gate, CONNECT refused for routed hosts, every hop audited). The guest clones/pushes plain `http://git.relay/<owner>/<repo>.git`; the relay rewrites to the upstream (default `https://github.com`), injects the HOST-held token (`MAQUINISTA_EGRESS_CRED_GITHUB`, form `basic:x-access-token:<PAT>`), and streams both directions (chunked receive-pack bodies included). Hard rules: a missing token is refused loudly (upstream never contacted — no silent empty-auth), guest-supplied Authorization headers are REPLACED by the host's, and the relay is SCOPED to the agent's task repo (slug resolved from its worktree origin; no slug → no route, fail closed). Spawn wiring: `agentspawn.spawnFreshVM` inserts the rule row + exports `MAQUINISTA_GIT_REMOTE` (`gitrelay.RemoteURL`); `cmd_start.egressFactory` mounts the per-agent scoped route. Box proof: `scripts/sandbox-gitrelay-proof.sh` (clone + push from a real VM through the chain).
- **Completion channel (MAQ-303, port 5005).** The guest's `maquinista-done` verb is a vsock envelope, not the host script: `/usr/bin/vsockdone` (baked by mkrootfs, behind the `maquinista-done` shim so the souls' contract reads verbatim) dials AF_VSOCK CID 2 on `protocol.PortDone`; Firecracker lands the connection on `<uds_path>_5005`, where the provider serves a per-VM listener (spawn + adoption re-serve, same lifecycle as the egress proxy). One JSON `DoneEnvelope` line in — `done` (task, proof, optional pr, seq) or `pr_create` (optional title/body) — one `DoneAck` line back. The orchestrator injects `internal/completion.Handler` as the sink: `done` performs the EXISTING guarded transition (db.MarkDone — claim-checked against both claimed_by spellings, result row, release; pipeline tasks re-enter `review`), `pr_create` enqueues a durable `guest_open_pr` intent (arch/outbox.md) so `gh pr create` runs host-side in the task worktree — the token never crosses to the guest. Exactly-once = (task, agent id, envelope seq) dedupe + the DB guards; refused envelopes don't burn the dedupe key (a corrected retry must process). ADR-0008 (as amended) admits the transport; the silent-success escape stays forbidden. NOTE: this is the completion unblock only — a guest still cannot push or proof (ADR-0021 conditions 1/3/4 open), so the pin in `GuestCapableRoles` stays.
- **Agent_outbox comes from the mirror file**, which is what `monitor.Sink` already parses. The tmux sources remain unchanged.
- **Drive/adopt paths dispatch on the instance-handle shape, not the fleet backend (MAQ-288).** tmux window ids are `@<n>` (`#{window_id}`), firecracker instance ids (the agent id) can never carry `@` — `sandbox.IsTmuxHandle` is the discriminator. The sidecar driver, the reconcile VM-adopt probe, and the window→runner mapping all consult it, so a firecracker global backend with tmux-native members (the agentspawn default) stays drivable and observable. The sidecar's tmux branch attaches through its own tmux provider seam, never the fleet provider (a firecracker Attach rejects `@N`). The global backend remains a spawn-time default only.
- **SpawnFresh is provider-aware with a default-deny host-bound pin (MAQ-289, ADR-0021; first cutover MAQ-301).** Job-spawned and pipeline agents route through the daemon provider when the fleet backend can host the role: the firecracker branch mirrors reconcile respawn semantics (guest runner profile via `cmd=""`, cwd `sandbox.GuestWorkDir` — `/work`, no tmux readiness wait, transcript mirror on, agents row carries the guest path so respawn stays valid). `agentspawn.GuestCapableRoles` holds the roles that may leave the host: `reviewer` since MAQ-301 (its whole review surface is read-only and its VERDICT is parsed host-side from the transcript mirror — walls 1–3 of ADR-0021 don't apply to it); implementor/fixer/merger stay pinned (RW worktree + DB completion verbs — the git relay MAQ-302 closed the credentialed-push unblock, but guest proofs and the guest→host completion channel are still open). Guest-capable roles stage the task worktree into the VM pre-boot (below); a missing stage capability or worktree FAILS the spawn loud — no empty-VM boot, no tmux fallback. Guest env is groomed (`DATABASE_URL` / host `PATH` / `MAQUINISTA_DONE` stripped, `RUNNER_TYPE` set to the resolved profile). `ResolveRunnerCmd` keys the DATABASE_URL question off the TARGET substrate, not the fleet backend — tmux-native panes under a firecracker fleet keep DB credentials.
- **Pre-boot stage-in (MAQ-301, ADR-0021 unblock 4).** A task-scoped guest-capable role enters the VM WITH its worktree, as two artifacts written into the fresh per-VM `disk.img` via debugfs before boot (`sandbox.Stager` seam; `firecracker.StageIn` parks them under `<RunDir>/<id>/stage/`, the launcher injects between disk materialization and FC start, `rc.sandbox` in the rootfs expands `/stage` into `/work` and bootstraps git from the staged bundle — refs `task` + `origin/main`, so `git diff origin/main...task` works offline): `worktree.tar` (`git archive HEAD` — committed content only; untracked files, and their secrets, never cross) and `task.bundle` (a seed-replay bundle — merge-base tree + every task-branch commit's exact tree/subject linearly chained, built read-only against the shared object store via alternates; a full-history bundle measures 385 MB on this repo from `standalone.tgz` churn, the replay 36 MB, at the cost of SHA parity the guest never needs). One-way: no write-back channel exists (reviewer never writes). Crash-consistency: staging rides the fresh per-VM disk copy — crashed VM = respawn = fresh stage, and reconcile `respawnAgent` restages guest-capable rows on restart the same way.

## Pitfalls (found on the box, not by unit tests)
- **Deployment-level config must never decide per-agent behavior (MAQ-277,
  07/12).** Keying the spawn env policy on `cfg.SandboxBackend` — withholding
  `DATABASE_URL` from `ResolveRunnerCmd` when the deployment was firecracker —
  silently broke every HOST-pane spawn (SpawnFresh pipeline reviewer/fixer/
  healer dispatch, tier-3 topic spawn, jobs): the runner hook had no DB, no
  `agents.session_id` was ever registered, and the review loop churned
  reviewer spawns on the 10-min watchdog for three hours (21 doctor cards in
  one morning). The fix has two layers with a stated split of duties: the
  env QUESTION keys on the TARGET substrate at the call site (`ResolveRunnerCmd`'s
  backend parameter, MAQ-289 — tmux targets keep the URL under any fleet
  backend), while the ENFORCED credential boundary (ADR-0014 D6) lives where
  the vsock is actually crossed: `firecracker.Provider.Spawn` runs
  `redactDaemonSecrets` on every guest PTY request, so the guest can never
  receive the credential regardless of what the caller built (`guestEnvFrom`'s
  own `DATABASE_URL` strip is redundant defense-in-depth, not the owner).
  Same granularity lesson hit the sidecar side in parallel: per-agent
  PTY driving landed via MAQ-288 (`sandbox.IsTmuxHandle` dispatch, see the
  bullet above) — a firecracker deployment still hosts tmux panes, and
  routing their inbox text into `prov.Attach` fails every drive.
- **`net.FileConn` cannot wrap an accepted `AF_VSOCK` fd.** It probes the family with `getsockname` and only knows inet/inet6/unix, so it fails `EAFNOSUPPORT` before the protocol reads a byte. Accepted fds go through `guestagent/vsockConnFromFD`: set non-blocking (which registers the runtime poller and is what makes `SetDeadline` work for follow's poll loop), then a `net.Conn` over `*os.File`.
- **The guest image needs a static agent.** Alpine has no glibc; a CGO build installs fine and dies at boot with `can't run '/sbin/guest-agent': No such file or directory`. Build with `CGO_ENABLED=0` — `scripts/mkrootfs.sh` now refuses a dynamically linked binary.
- **The PTY channel needs `devpts`.** devtmpfs alone gives `/dev/ptmx` without the slave side, so children cannot open a pty.

## TODOs
- [x] Egress proxy + credential allowlist (DB-backed) — P4-6.
- [x] Gate: PTY fidelity tests — escape passthrough and Ctrl+C delivery pass on barceloneta (`docs/run-logs/2026-12-02-sandbox-p4-gates.md`); live resize is out of v1 scope.
- [x] Gate E2 (MAQ-300): per-VM disk under concurrency — two cold boots race the same base image, each booted from its own `disk.img` (read back from the live `config.json`), no `Device or resource busy` on either serial, both exec channels answered while the pair is up, `ORPHAN_CHECK=clean`; plus stale run-dir recovery (garbage `disk.img` + dead socket files + a live `vmux.sock` listener must not break the next boot). `TestE2ConcurrentBoot` (`MAQUINISTA_E2_GATE=1`) + `scripts/sandbox-e2-gate.sh` (`docs/run-logs/2026-12-07-maq300-e2-concurrent-boot-gate.md`).
- [x] Dashboard surface, read-only (MAQ-58): backend badge (`agents.runner_type='vm'` marker), instance state derived from the run dir + `/proc` (`running` / `adopted` / `hibernated` / `stopped` / `absent`), VM panel with overlay + egress allowlist + audit (fail-closed rows visible), fleet disk summary vs `SANDBOX_MAX_VMS` × per-VM budget, GC surfaced as a button that execs the existing `maquinista sandbox disk gc` verb via `MAQUINISTA_BIN`. See `arch/dashboard.md` §"Sandbox / VM surface" and `internal/dashboard/web/src/lib/sandbox.ts`.
- [ ] E2E: provider → guest PTY → transcript mirror → monitor.outbox → relay → Telegram topic.
- [ ] Multi-tenant config: how tenant_id flows from `agents` row → sandbox spawn env.
