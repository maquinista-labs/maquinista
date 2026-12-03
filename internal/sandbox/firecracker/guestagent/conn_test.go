package main

import (
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The P4 box gate failed at the very first handshake because net.FileConn
// cannot wrap an AF_VSOCK fd (it probes getsockname and only understands
// inet/inet6/unix). These tests pin the replacement's contract on a socket
// pair, which is the same kind of fd the vsock listener accepts.
func TestVsockConnRoundTrip(t *testing.T) {
	c, peer := connPair(t)

	msg := []byte("\x1b[1;31mRED\x1b[0m\n")
	if _, err := peer.Write(msg); err != nil {
		t.Fatalf("peer write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != string(msg) {
		t.Fatalf("bytes changed in transit: %q", got)
	}
	if c.LocalAddr().Network() != "vsock" || c.RemoteAddr().Network() != "vsock" {
		t.Fatalf("addr network = %q/%q", c.LocalAddr().Network(), c.RemoteAddr().Network())
	}
}

// follow.go polls with a short read deadline to notice the host going away;
// a deadline that does not fire would hang the guest goroutine forever.
func TestVsockConnReadDeadline(t *testing.T) {
	c, peer := connPair(t)

	if err := c.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	start := time.Now()
	if _, err := c.Read(make([]byte, 8)); err == nil {
		t.Fatal("read returned nil error past the deadline")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("deadline took %v to fire", d)
	}

	if err := c.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear deadline: %v", err)
	}
	if _, err := peer.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := c.Read(make([]byte, 1)); err != nil {
		t.Fatalf("read after clearing deadline: %v", err)
	}
}

// connPair returns the fd-adapter side plus a plain peer to write into it.
func connPair(t *testing.T) (net.Conn, *os.File) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	peer := os.NewFile(uintptr(fds[1]), "pair-peer")
	t.Cleanup(func() { peer.Close() })

	c, err := vsockConnFromFD(fds[0], "pair-conn")
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c, peer
}
