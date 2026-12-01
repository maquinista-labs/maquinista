//go:build linux

// Command vsockexec runs one command inside a sandbox microVM over unix
// vsock (the P3 hand-proof host side, and the seed of P4's exec channel).
//
// Usage:
//   vsockexec --uds <uds-path> <port> <command...>
//   vsockexec --af  <cid> <port> <command...>
//
// --uds: Firecracker mode. FC implements virtio-vsock in userspace; the host
// reaches the guest through FC's UDS mux (the vsock uds_path). Handshake is
// TEXT per docs/vsock.md: connect to the UDS, send "CONNECT <port>\n", wait
// for "OK <port>\n"; from then on the same connection is a byte stream to
// the guest port. If nobody listens on the guest, FC terminates the
// connection (EOF without OK → exit 3). This is the production path.
//
// --af: raw AF_VSOCK connect (hosts with real vhost_vsock). Kept for
// benchmarks and non-FC setups; fails with exit 3 when unsupported.
//
// Protocol with the guest agent (internal/sandbox/firecracker/guestagent):
// send the command as one line; the agent streams stdout+stderr and closes
// with an "__EXIT__:<code>\n" marker, which becomes this process's exit
// code. Exit 3 = connect failed (guest still booting / not listening).
package main

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const exitConnectFail = 3

func main() {
	args := os.Args[1:]
	udsMode := ""
	switch {
	case len(args) > 1 && args[0] == "--uds":
		udsMode, args = args[1], args[2:]
	case len(args) > 0 && args[0] == "--af":
		args = args[1:]
	default:
		usage()
	}
	// uds mode: <port> <cmd...>; af mode: <cid> <port> <cmd...>
	var (
		fd  int
		err error
	)
	if udsMode != "" {
		if len(args) < 2 {
			usage()
		}
		port, perr := strconv.ParseUint(args[0], 10, 32)
		if perr != nil {
			usage()
		}
		fd, err = connectMux(udsMode, uint32(port))
		args = args[1:]
	} else {
		if len(args) < 3 {
			usage()
		}
		cid, cerr := strconv.ParseUint(args[0], 10, 32)
		port, perr := strconv.ParseUint(args[1], 10, 32)
		if cerr != nil || perr != nil {
			usage()
		}
		fd, err = connectAFVsock(uint32(cid), uint32(port))
		args = args[2:]
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "vsockexec: connect: %v\n", err)
		os.Exit(exitConnectFail)
	}
	f := os.NewFile(uintptr(fd), "vsock")
	fmt.Fprintf(f, "%s\n", strings.Join(args, " "))

	buf := make([]byte, 0, 64<<10)
	tmp := make([]byte, 16<<10)
	for {
		n, rerr := f.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if rerr != nil {
			break // EOF: agent closes after the marker
		}
	}

	out := string(buf)
	code := -1
	const marker = "__EXIT__:"
	if i := strings.LastIndex(out, marker); i >= 0 {
		if j := strings.IndexByte(out[i:], '\n'); j > 0 {
			if c, perr := strconv.Atoi(strings.TrimSpace(out[i+len(marker) : i+j])); perr == nil {
				code = c
			}
			out = out[:i]
		}
	}
	os.Stdout.WriteString(out)
	os.Exit(code)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: vsockexec --uds <uds-path> <port> <command...>\n       vsockexec --af <cid> <port> <command...>")
	os.Exit(2)
}

// connectMux opens FC's vsock UDS mux and dials the guest port via the
// documented text handshake ("CONNECT <port>\n" → "OK <port>\n"); afterwards
// the socket is a plain stream to the guest listener.
func connectMux(path string, port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return 0, err
	}
	if err := unix.Connect(fd, &unix.SockaddrUnix{Name: path}); err != nil {
		unix.Close(fd)
		return 0, fmt.Errorf("uds %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), "vsock")
	fmt.Fprintf(f, "CONNECT %d\n", port)
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil {
		unix.Close(fd)
		return 0, fmt.Errorf("mux handshake to port %d: no OK (%v) — guest not listening?", port, err)
	}
	if !strings.HasPrefix(line, "OK ") {
		unix.Close(fd)
		return 0, fmt.Errorf("mux handshake to port %d: %q", port, strings.TrimSpace(line))
	}
	return fd, nil
}

func connectAFVsock(cid, port uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
	if err != nil {
		return 0, err
	}
	if err := unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port}); err != nil {
		unix.Close(fd)
		return 0, err
	}
	return fd, nil
}
