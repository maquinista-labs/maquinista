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

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"golang.org/x/sys/unix"
)

// egressLoopback is the fixed guest-side proxy address, shared with the host
// through protocol: the host bakes the same value into every child
// environment, so a mismatch here would silently point children at a dead
// proxy.
const egressLoopback = protocol.EgressLoopback

// egressDialer dials the host side of the egress channel. Injectable so the
// forwarder is unit-testable without a VM (net.Pipe fake); the real one is
// realEgressDial.
type egressDialer func(ctx context.Context) (net.Conn, error)

// realEgressDial dials the host over AF_VSOCK. net.Dial("vsock", ...) does
// not exist (no endpoint support in the resolver), so this is a raw socket:
// syscall-level socket + connect, then vsockConnFromFD for the net.Conn
// wrapper (conn.go explains why net.FileConn cannot be used). CID 2 is the
// host per the vsock spec — the same address family serve() already binds
// for the inbound channels. No retry loop: a missing host listener surfaces
// as ECONNREFUSED immediately (FC connects on demand — probe run-log), and
// retry policy belongs to the proxied client, not to PID 1.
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
	listenAndServeEgress(egressLoopback, dial)
}

// listenAndServeEgress is startEgressForwarder's address seam: the unit
// tests exercise the log-and-continue path on an ephemeral address, since a
// dev host may legitimately hold 3128 (barceloneta runs a Proxmox spiceproxy
// on *:3128) — the production address stays exactly as wired above.
func listenAndServeEgress(addr string, dial egressDialer) {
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

// forwardEgressConn serves one client connection: dial the host once, then
// pipe. Dial failure closes the client promptly so the proxied client (git,
// curl) sees a refused proxy instead of a hang.
func forwardEgressConn(client net.Conn, dial egressDialer) {
	up, err := dial(context.Background())
	if err != nil {
		log.Printf("egress: host dial: %v", err)
		client.Close()
		return
	}
	pipeEgress(client, up)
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
