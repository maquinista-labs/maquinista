//go:build linux

// Egress channel (P4-6): the guest has no NIC and holds no credentials, so
// outbound HTTP leaves through the host. The agent runs a plain TCP
// forwarder on 127.0.0.1:3128 (egressLoopback); every accepted connection is
// piped byte-for-byte over a GUEST-initiated vsock connection — AF_VSOCK,
// CID 2 (the host), port protocol.PortEgress — which Firecracker bridges to
// the host unix socket <uds_path>_5004. The host serves the egress HTTP
// proxy there (internal/egress): allowlist, credential injection and TLS
// stay host-side; only the raw byte stream crosses the boundary, and no
// credential ever enters the VM. The guest→host direction and the
// <uds>_<port> naming are proven by
// docs/run-logs/2026-12-02-sandbox-p4-egress-probe.md.
package main

import (
	"context"
	"io"
	"log"
	"net"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"golang.org/x/sys/unix"
)

// egressLoopback is the fixed guest-side proxy address, shared with the host
// through protocol: the host bakes the same value into every child
// environment, so a mismatch here would silently point children at a dead
// proxy.
const egressLoopback = protocol.EgressLoopback

// Egress dial retry policy (MAQ-357). A host-side reset/restart — the
// egress listener being re-served, a transient vsock muxer reset, or the
// host under spawn load — used to close the client on the FIRST failed
// connect. The guest runner then saw a refused proxy, its LLM client
// reconnected in a tight loop, and the whole leg stayed mute until the
// 30-minute watchdog. Retry the host dial with bounded exponential backoff
// instead: a blip is absorbed, and a genuinely dead host still fails
// loudly (and quickly) after the final attempt.
const (
	egressDialAttempts = 5
	egressDialBackoff  = 100 * time.Millisecond
	egressDialMaxDelay = 800 * time.Millisecond
)

// egressDialer dials the host side of the egress channel. Injectable so the
// forwarder is unit-testable without a VM (net.Pipe fake); the real one is
// realEgressDial.
type egressDialer func(ctx context.Context) (net.Conn, error)

// realEgressDial dials the host over AF_VSOCK. net.Dial("vsock", ...) does
// not exist (no endpoint support in the resolver), so this is a raw socket:
// syscall-level socket + connect, then vsockConnFromFD for the net.Conn
// wrapper (conn.go explains why net.FileConn cannot be used). CID 2 is the
// host per the vsock spec — the same address family serve() already binds
// for the inbound channels. Retry/backoff lives in dialEgressWithRetry:
// one failed connect is the transient class MAQ-357 measured, not a reason
// to kill the runner's request.
func realEgressDial(_ context.Context) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	sa := &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: protocol.PortEgress}
	if err := unix.Connect(fd, sa); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return vsockConnFromFD(fd, "vsock-egress")
}

// startEgressForwarder binds the loopback proxy address and serves it in the
// background. A failure to start is logged and swallowed on purpose: egress
// is an enhancement, never a prerequisite — PID 1's exec/PTY/follow duties
// must keep working when the forwarder cannot come up.
func startEgressForwarder(dial egressDialer) {
	startEgressForwarderOn(egressLoopback, dial)
}

// startEgressForwarderOn is startEgressForwarder at an explicit address.
// Production passes egressLoopback; tests pass an ephemeral port so the
// suite never fights whatever on the host already owns 3128.
func startEgressForwarderOn(addr string, dial egressDialer) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("egress: listen %s: %v (continuing without egress)", addr, err)
		return
	}
	go serveEgressForwarder(ln, dial)
}

// serveEgressForwarder accepts loopback connections forever and pipes each
// one to the host. Accept errors are logged; the loop only ends when the
// listener itself is closed, which never happens while the VM lives.
func serveEgressForwarder(ln net.Listener, dial egressDialer) {
	for {
		client, err := ln.Accept()
		if err != nil {
			log.Printf("egress: accept: %v", err)
			return
		}
		go forwardEgressConn(client, dial)
	}
}

// forwardEgressConn serves one client connection: dial the host with bounded
// retries, then pipe. Dial failure after every attempt closes the client so
// the proxied client sees a refused proxy instead of a hang — but a single
// transient reset no longer kills the request (MAQ-357).
func forwardEgressConn(client net.Conn, dial egressDialer) {
	up, err := dialEgressWithRetry(context.Background(), dial)
	if err != nil {
		log.Printf("egress: host dial failed after %d attempts: %v; closing client", egressDialAttempts, err)
		client.Close()
		return
	}
	pipeEgress(client, up)
}

// dialEgressWithRetry attempts the host dial up to egressDialAttempts times
// with exponential backoff (100ms, 200ms, 400ms, 800ms). Failures are logged
// per attempt so serial.log tells the difference between a blip that healed
// and a host side that is genuinely down; the latter ends with the loud
// "failed after N attempts" line in forwardEgressConn. A success after a
// retry is logged too — recovery is an event worth seeing in a post-mortem.
func dialEgressWithRetry(ctx context.Context, dial egressDialer) (net.Conn, error) {
	delay := egressDialBackoff
	var lastErr error
	for attempt := 1; attempt <= egressDialAttempts; attempt++ {
		up, err := dial(ctx)
		if err == nil {
			if attempt > 1 {
				log.Printf("egress: host dial recovered on attempt %d/%d", attempt, egressDialAttempts)
			}
			return up, nil
		}
		lastErr = err
		if attempt == egressDialAttempts {
			break
		}
		log.Printf("egress: host dial attempt %d/%d: %v (retrying in %s)", attempt, egressDialAttempts, err, delay)
		time.Sleep(delay)
		if delay < egressDialMaxDelay {
			delay *= 2
			if delay > egressDialMaxDelay {
				delay = egressDialMaxDelay
			}
		}
	}
	return nil, lastErr
}

// pipeEgress copies client<->up until both directions are done, then closes
// both conns. Direction completion is independent, with two rules:
//
//   - a clean EOF on one side half-closes the other (CloseWrite where the
//     transport supports it — TCP and net.Pipe do, the vsock wrapper does
//     not), so a client that finished sending still receives its response
//     instead of stalling;
//   - a FAILED side (peer reset or hard close) tears both conns down
//     immediately: the other copy may still be parked in Read on the dead
//     side and would otherwise leak a goroutine and a conn per hard-closed
//     client.
func pipeEgress(client, up net.Conn) {
	res := make(chan bool, 2) // clean EOF per direction
	go func() { res <- copyHalf(up, client) }()
	go func() { res <- copyHalf(client, up) }()
	for i := 0; i < 2; i++ {
		if !<-res {
			client.Close()
			up.Close()
			return
		}
	}
	// Both directions drained cleanly (each saw EOF and half-closed its
	// peer): full teardown.
	client.Close()
	up.Close()
}

// copyHalf copies src→dst once. It reports whether it ended with a clean EOF
// on src (the peer finished sending) rather than an error (conn broken). On
// a clean EOF it half-closes dst so the peer sees end-of-stream and can
// finish its side — the CloseWrite precedent from the PTY and follow
// handlers, applied where the transport supports it.
func copyHalf(dst, src net.Conn) bool {
	_, err := io.Copy(dst, src)
	if err != nil {
		return false
	}
	if c, ok := dst.(interface{ CloseWrite() error }); ok {
		c.CloseWrite()
	}
	return true
}
