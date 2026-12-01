package main

import (
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// vsockConn adapts an accepted AF_VSOCK fd to net.Conn.
//
// net.FileConn cannot be used here: it probes the socket family with
// getsockname and only understands AF_INET/AF_INET6/AF_UNIX, so on a vsock fd
// it fails with EAFNOSUPPORT ("address family not supported by protocol") and
// the connection is dropped before the handshake — exactly how the P4 box gate
// first failed.
//
// The fd is switched to non-blocking on the way in: that is what registers the
// file with the runtime poller, and without it every SetDeadline call fails
// with "file type does not support deadline" and follow's poll loop would
// block on Read forever instead of noticing the host going away.
type vsockConn struct {
	f *os.File
}

// vsockConnFromFD takes ownership of fd and returns it as a net.Conn.
func vsockConnFromFD(fd int, name string) (net.Conn, error) {
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	return &vsockConn{f: os.NewFile(uintptr(fd), name)}, nil
}

func (c *vsockConn) Read(b []byte) (int, error)  { return c.f.Read(b) }
func (c *vsockConn) Write(b []byte) (int, error) { return c.f.Write(b) }
func (c *vsockConn) Close() error                { return c.f.Close() }

func (c *vsockConn) LocalAddr() net.Addr  { return vsockAddr{"local"} }
func (c *vsockConn) RemoteAddr() net.Addr { return vsockAddr{"host"} }

func (c *vsockConn) SetDeadline(t time.Time) error      { return c.f.SetDeadline(t) }
func (c *vsockConn) SetReadDeadline(t time.Time) error  { return c.f.SetReadDeadline(t) }
func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.f.SetWriteDeadline(t) }

// vsockAddr is a placeholder address: nothing in the handlers inspects it.
type vsockAddr struct{ side string }

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return a.side }
