// Package vsockdial dials guest vsock ports through Firecracker's UDS muxer
// — the production path proven by the P3 hand-proof on barceloneta.
//
// FC implements virtio-vsock in userspace; the host never opens AF_VSOCK
// directly but connects to the muxer unix socket (the VM's vsock.uds_path)
// and speaks the documented text handshake: send "CONNECT <port>\n", wait
// for "OK <allocated-local-port>\n"; from then on the same connection is a
// raw byte stream to the guest listener. If nobody listens on the guest
// port, FC terminates the connection (EOF without OK).
//
// The handshake strings here are canonical for P4 and unit-pinned by the
// fake-muxer test. cmd/vsockexec carries its own frozen copy (connectMux)
// that must stay byte-compatible — it is box-proven and must not churn; if
// FC ever changes the protocol, both copies fail CI against the fake muxer
// contract or the box gate, never silently.
package vsockdial

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"time"
)

// DialTimeout bounds the UDS connect and the handshake reply wait.
const DialTimeout = 5 * time.Second

// DialUDS connects to the guest vsock port through FC's UDS muxer at path.
// Returns a net.Conn (supports deadlines) usable as a raw byte stream to the
// guest listener. Errors when the socket is stale, the VM is down, or the
// guest is not listening on the port yet.
func DialUDS(path string, port uint32) (net.Conn, error) {
	conn, err := net.DialTimeout("unix", path, DialTimeout)
	if err != nil {
		return nil, fmt.Errorf("uds %s: %w (stale socket or VM down?)", path, err)
	}
	if err := conn.SetDeadline(time.Now().Add(DialTimeout)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("set deadline: %w", err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		conn.Close()
		return nil, fmt.Errorf("mux CONNECT %d: %w", port, err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("mux handshake to port %d: no OK (%v) — guest not listening?", port, err)
	}
	if !strings.HasPrefix(line, "OK ") {
		conn.Close()
		return nil, fmt.Errorf("mux handshake to port %d: %q", port, strings.TrimSpace(line))
	}
	// Handshake done: clear the deadline; the caller owns the stream from here.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("clear deadline: %w", err)
	}
	return conn, nil
}
