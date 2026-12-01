# Sandbox P4-4/P4-5 — runner profiles, transcript egress, box gates

- **Date:** 02/12/2026 (gate run ~00:50 UTC)
- **Host:** barceloneta — same box/assets as P3 (`~/sandbox-assets/`, never `/tmp`);
  worktree `~/code/maquinista.p4gate`
- **Ran as:** `barceloneta@` over tailscale ssh; unprivileged (KVM via the P0 ACL fix)
- **Plan:** `plans/draft/sandbox-deployment.md` phase P4 (slices P4-4 + P4-5)
- **Scope note:** this proves the *substrate* half of P4 — a runner inside the VM whose
  turns can leave the guest, and the box gates that keep it honest. The P4 gate itself
  (a real `claude` session driven by the orchestrator into `agent_outbox` → Telegram)
  needs P4-6 (egress/allowlist/git clone) and P4-7 (E2E) and is **not** claimed here.

## Verdict

**Substrate passes; the P4 bet is still open.** A microVM boots with the PTY channel
answered in 926–935 ms, PTY bytes arrive uninterpreted, Ctrl-C interrupts a foreground
child, the transcript mirror is byte-identical to the guest file including rotation onto
a new session file, and three spawn/kill cycles leave no Firecracker process behind.

Three real bugs surfaced on the way, none of them visible to the unit tests:

1. `net.FileConn` cannot wrap an `AF_VSOCK` fd — every PTY/follow connection died at the
   first handshake with `EAFNOSUPPORT` (`getsockname: address family not supported by
   protocol`).
2. The accepted fd was blocking, so `os.File` deadlines answered `file type does not
   support deadline` — follow's poll loop would block on `Read` forever instead of
   noticing the host closing.
3. The image built from a CGO/default `go build` has a glibc interpreter Alpine does not
   ship: the agent installs fine and then dies at boot with `can't run
   '/sbin/guest-agent': No such file or directory`.

## Results

| # | Gate | Expected | Actual | Gate |
|---|---|---|---|---|
| 1 | Boot + PTY answered | instance up, prompt in pane | ready in **935 / 929 / 926 ms** over 3 cycles (FC v1.17.0, kernel 6.1.155) | **PASS** |
| 2 | PTY fidelity — bytes | escape sequences intact | `printf '\033[1;31mR\033[0m'` → raw `ESC[1;31mR ESC[0m` in the pane, uninterpreted | **PASS** |
| 3 | PTY fidelity — signal | Ctrl-C reaches the child | shell confirmed blocked on `sleep 100`, then raw `0x03` interrupted it and the shell ran again | **PASS** |
| 4 | PTY size | spawn size honored | `stty size` → `24 80` (live resize frame is out of v1 scope) | **PASS** |
| 5 | Transcript stream | mirror == guest, header first | `FrameTranscriptFile` at 50 ms, then 155/155 bytes byte-identical | **PASS** |
| 6 | Transcript rotation | new file → new header, no mixed offsets | second header on newer `/work/t2.jsonl`, 265/265 bytes identical, `t1` mirror intact (155 B) | **PASS** |
| 7 | No orphan on kill | no FC, no live sockets | process gone ≤ 5 s; `api.sock` and `vmux.sock` dead or absent | **PASS** |
| 8 | Repeatability | no accumulation | 3× spawn/kill → CIDs 4, 5, 6; zero FC processes left under the run dir | **PASS** |
| 9 | Repo hygiene | vet + race suite | `go vet ./internal/sandbox/... ./internal/monitor/...` clean; `-race -count=3` green (monitor 300 s); `TestPTY -count=5` green | **PASS** |

## Detail

### The vsock fd wrapper (bugs 1 + 2)

`net.FileConn` sniffs the socket family with `getsockname` and only knows inet/inet6/unix;
on an `AF_VSOCK` fd it returns `EAFNOSUPPORT` and the connection is dropped before the
protocol reads a byte — serial showed `pty: fileconn: ... address family not supported by
protocol` and the host saw `status frame: EOF`. The replacement (`guestagent/conn.go`)
takes the fd, sets it non-blocking (which is what registers it with the runtime poller,
making `SetDeadline` work and letting follow poll for host close/rotation) and exposes it
as a `net.Conn` over `*os.File`. `exec` keeps its frozen P3 raw-file shape: it needs no
deadlines.

### The glibc interpreter (bug 3)

`go build` with CGO enabled produces a dynamically linked binary; installed into an Alpine
rootfs it looks present but every respawn prints `can't run '/sbin/guest-agent': No such
file or directory` (missing interpreter) and the boot gate times out with "guest not
listening". `scripts/mkrootfs.sh` now refuses a dynamically linked agent instead of baking
an image that fails at boot.

### Image changes for P4

`mkrootfs.sh` mounts `devpts` in `rc.sandbox` (and lists it in `fstab`): the PTY channel
spawns children on a real pty, and devtmpfs alone supplies `/dev/ptmx` without the slave
side. It also creates `/work`, the cwd P4 spawns sessions in.

## Not covered here

- Live PTY resize (the channel takes a spawn size; a resize frame is post-P4 work).
- `opencode` transcripts (SQLite, not JSONL — no stream by design).
- Path confinement for the follow glob (the guest holds no credentials; hardening backlog).
- The orchestrator E2E: no `agent_outbox` row, no Telegram delivery, no real `claude`.
