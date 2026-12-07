# ADR-0014: MicroVM sandbox for agent runners

## Context
Tmux sessions live on the host — if `maquinista` crashes or gets OOM-killed, panes die with it. Sandboxing agents in Firecracker microVMs isolates resource usage, snapshot state, and lets the orchestrator control CPU/memory per session from a DB-configurable pool. No NIC: vsock is the only channel to the host, so guests are text-only by construction.

## Decisions
1. **Firecracker as the backend.** Process-per-session microVM with read-only rootfs + writable overlay image. No openrc, no systemd — busybox init launches the guest-agent directly.
2. **PTY via vsock port 5002.** The guest-agent owns the PTY master and streams raw bytes to the host through a FramePty binary framing layer. Host-side `Instance.SendKeys`/`CapturePane`/`Kill` are all done over this port.
3. **Transcript follow via vsock port 5003.** Glob-based file watching inside the guest: waits for first match, follows newest by mtime, rotates on new files. Each rotation announces a `FrameTranscriptFile` header before data starts. The host side keeps an append-only mirror under `<RunDir>/<agentID>/transcript/*.jsonl`, byte-identical to the guest source.
4. **One connection per session, multiplexed by stream ID.** Departure from Anton's repo (one-connection-per-call). A PTY needs one persistent bidirectional stream; transcript follow and exec share the same vsock mux.
5. **Snapshot / restore via FC native API.** Snapshot captures the entire VM memory+disk state. Restore reopens the api-sock and vsock handles. The PTY client replays its last `CapturePane` output on attach (scrollback fill), then drains any buffered bytes still flowing in.
6. **No network stack in the guest.** `/etc/inittab` has no networking service, `/etc/network/` is removed, and the rootfs is built without udev/resolvconf/systemd-networkd — credentials and workspace repos never leave the host. P4-6 adds a proxy path: outbound HTTP goes through the egress listener on the host unix socket `<uds_path>_5004`; the guest's loopback forwarder pipes requests there over AF_VSOCK CID 2 port 5004, so TLS and secrets stay entirely host-side.
7. **Runner profiles are static tables** (`internal/sandbox/runner`). Each profile names the binary, static args, env vars, and (if applicable) a JSONL glob for transcript egress. `opencode` is profiled but has no glob — its conversation lives in SQLite which the monitor reads directly on the host path.
8. **Disk images:** btrfs reflink snapshots for per-agent writable overlays where available, falling back to sparse ext4 overlay if the filesystem doesn't support them.

## Consequences
- **Boot time gate (P3):** cold boot measured from kick-off to "guest agent ready" frame must be < 3s on barceloneta.
- **vsock does not survive snapshot.** The host reconnects after restore and replays the scrollback ring.
- **Snapshots break the vsock connection.** Kill-and-restage is the fallback during resume — the instance becomes a new vsock handle.
- **Egress proxy.** The guest has no NIC but can reach outbound HTTP through the host egress listener (`<uds_path>_5004`): the allowlist lives in the DB, credential injection happens host-side via the `MAQUINISTA_EGRESS_CRED_` env convention, and redirect-following is performed by the host so TLS never touches the VM. Children inherit `HTTP_PROXY` set to the loopback address; NO_PROXY keeps loopback direct.
- **Agent_outbox comes from the mirror file**, which is what `monitor.Sink` already parses. The tmux sources remain unchanged.
- **Drive/adopt paths dispatch on the instance-handle shape, not the fleet backend (MAQ-288).** tmux window ids are `@<n>` (`#{window_id}`), firecracker instance ids (the agent id) can never carry `@` — `sandbox.IsTmuxHandle` is the discriminator. The sidecar driver, the reconcile VM-adopt probe, and the window→runner mapping all consult it, so a firecracker global backend with tmux-native members (the agentspawn default) stays drivable and observable. The sidecar's tmux branch attaches through its own tmux provider seam, never the fleet provider (a firecracker Attach rejects `@N`). The global backend remains a spawn-time default only.

## Pitfalls (found on the box, not by unit tests)
- **`net.FileConn` cannot wrap an accepted `AF_VSOCK` fd.** It probes the family with `getsockname` and only knows inet/inet6/unix, so it fails `EAFNOSUPPORT` before the protocol reads a byte. Accepted fds go through `guestagent/vsockConnFromFD`: set non-blocking (which registers the runtime poller and is what makes `SetDeadline` work for follow's poll loop), then a `net.Conn` over `*os.File`.
- **The guest image needs a static agent.** Alpine has no glibc; a CGO build installs fine and dies at boot with `can't run '/sbin/guest-agent': No such file or directory`. Build with `CGO_ENABLED=0` — `scripts/mkrootfs.sh` now refuses a dynamically linked binary.
- **The PTY channel needs `devpts`.** devtmpfs alone gives `/dev/ptmx` without the slave side, so children cannot open a pty.

## TODOs
- [x] Egress proxy + credential allowlist (DB-backed) — P4-6.
- [x] Gate: PTY fidelity tests — escape passthrough and Ctrl+C delivery pass on barceloneta (`docs/run-logs/2026-12-02-sandbox-p4-gates.md`); live resize is out of v1 scope.
- [x] Dashboard surface, read-only (MAQ-58): backend badge (`agents.runner_type='vm'` marker), instance state derived from the run dir + `/proc` (`running` / `adopted` / `hibernated` / `stopped` / `absent`), VM panel with overlay + egress allowlist + audit (fail-closed rows visible), fleet disk summary vs `SANDBOX_MAX_VMS` × per-VM budget, GC surfaced as a button that execs the existing `maquinista sandbox disk gc` verb via `MAQUINISTA_BIN`. See `arch/dashboard.md` §"Sandbox / VM surface" and `internal/dashboard/web/src/lib/sandbox.ts`.
- [ ] E2E: provider → guest PTY → transcript mirror → monitor.outbox → relay → Telegram topic.
- [ ] Multi-tenant config: how tenant_id flows from `agents` row → sandbox spawn env.
