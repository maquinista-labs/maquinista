# Sandbox P4-6 — guest→host vsock probe (egress prerequisite)

- **Date:** 02/12/2026 (~10:19 UTC+1)
- **Host:** barceloneta, FC `firecracker-v1.17.0-x86_64`, kernel `vmlinux-6.1.155`
- **Question:** FC's UDS muxer proves HOST→GUEST (`CONNECT <port>` on `<runDir>/vmux.sock`,
  P3/P4 exec/PTY/follow). Egress needs the other direction: GUEST dials `AF_VSOCK CID 2`
  and FC must connect back to a unix socket the HOST listens on (`<uds_path>_<port>`).
  Not proven on this box before this probe. If it failed, the P4-6 design decision
  belonged to Otavio — it did not fail.
- **Probe code:** throwaway, under `/tmp/vsockprobe` (local) + `~/sandbox-gate-probe`
  (box). NOT committed to the repo.

## Setup

1. Probe binaries (Go, static): `hostprobe` (listens on `<uds_path>_<port>`, echoes one
   line back) and `guestprobe` (retries `connect(AF_VSOCK, CID=2, port=5999)` up to 20×,
   sends `hello-from-guest`, reads the reply, prints to `/dev/console` → serial.log).
   Built with `CGO_ENABLED=0 GOOS=linux GOARCH=amd64` (Alpine rootfs rule).
2. Probe rootfs built **from scratch on the box** (recipe copied from
   `scripts/mkrootfs.sh`, plus `/sbin/vsockprobe` launched backgrounded from
   `/etc/rc.sandbox`); the shared `~/sandbox-assets/rootfs.img` was NOT touched:

```bash
MKE2FS=$(command -v mke2fs || echo /sbin/mke2fs)
"$MKE2FS" -q -t ext4 -d stage probe-rootfs.img 512M
```

3. Host listener started BEFORE FC boot (FC connects on demand; a missing socket =
   guest sees ECONNREFUSED):

```bash
nohup ~/sandbox-gate-probe/hostprobe-x86_64 \
    ~/sandbox-gate-probe/run/vmux.sock 5999 > run/hostprobe.log 2>&1 &
```

4. FC booted config-file style, identical shape to `internal/sandbox/firecracker/launcher.go`
   (`vsock.guest_cid: 20`, `vsock.uds_path: <runDir>/vmux.sock`):

```bash
nohup ~/sandbox-assets/firecracker-v1.17.0-x86_64 \
    --api-sock $R/api.sock --config-file $R/config.json > $R/serial.log 2>&1 &
```

## Raw evidence

Host listener (`run/hostprobe.log`):

```
PROBE-HOST: listening on /home/barceloneta/sandbox-gate-probe/run/vmux.sock_5999 (guest dials cid=2 port=5999)
PROBE-HOST: RECEIVED "hello-from-guest attempt=1\n" at 2026-12-02T10:19:59.543210618+01:00
PROBE-HOST: replied "PROBE-HOST-REPLY: guest-to-host vsock works"
```

Guest serial (`run/serial.log` tail) — guest dialed on the FIRST attempt, 0.6 s into
kernel boot, before the guest-agent even finished binding its listeners:

```
[    0.091847] NET: Registered PF_VSOCK protocol family
2026-12-02T10:19:59.017253729 [anonymous-instance:fc_vcpu 0] [Vsock:vsock] notifying queues
[    0.610148] VFS: Mounted root (ext4 filesystem) on device 254:0.
PROBE-GUEST: SUCCESS dial cid=2 port=5999 sent="hello-from-guest attempt=1" reply="PROBE-HOST-REPLY: guest-to-host vsock works\n"
guest-agent: 09:19:59.497833 listening on vsock port 5003
guest-agent: 09:19:59.497865 listening on vsock port 5001
guest-agent: 09:19:59.497871 listening on vsock port 5002
```

## Verdict

**Guest→host vsock WORKS on FC v1.17.0 in this exact setup** (guest dials CID 2, FC
connects to `<uds_path>_<port>`): first dial attempt succeeded, both directions carried
bytes. The egress design (guest forwarder on 127.0.0.1:3128 → vsock → host proxy) stands
on proven ground. P4-6 proceeds.

## Not covered here

- Throughput/concurrency of the guest-initiated direction (one probe conn only).
- Whether the direction survives snapshot/restore (vsock channels are re-established
  after restore per ADR-0014 decision 5; egress re-establishment is part of that work).
- The real-VM `git clone` through the proxy — that is the P4 gate, a separate task.
