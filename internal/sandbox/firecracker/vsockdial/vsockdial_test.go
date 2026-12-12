package vsockdial

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// shortTempDir keeps the muxer socket path under sockaddr_un.sun_path even
// when TMPDIR is a deep merge-gate clone path. See the firecracker package's
// shortTempDir for the same rationale.
func shortTempDir(t *testing.T) string {
	t.Helper()
	const relative = "/vmux.sock_5004"
	const sunPathMax = 108 // Linux sockaddr_un.sun_path, including trailing NUL

	for _, base := range []string{os.TempDir(), "/tmp"} {
		if len(base)+len("/maq-0123456789")+len(relative) >= sunPathMax {
			continue
		}
		dir, err := os.MkdirTemp(base, "maq-")
		if err != nil {
			continue
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		return dir
	}
	t.Fatalf("shortTempDir: no temp root leaves room for a unix socket path")
	return ""
}

// fakeMuxer is a stand-in for FC's vsock UDS muxer: it verifies the exact
// CONNECT line (the wire contract), replies OK, then echoes bytes so the
// test can prove the stream passes through after the handshake.
func fakeMuxer(t *testing.T, reply string, requireConnect bool) string {
	t.Helper()
	dir := shortTempDir(t)
	path := filepath.Join(dir, "vmux.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if requireConnect {
					line, err := bufio.NewReader(c).ReadString('\n')
					if err != nil || line != "CONNECT 5002\n" {
						return // contract violation: drop
					}
				}
				if _, err := io.WriteString(c, reply); err != nil {
					return
				}
				io.Copy(c, c) // echo mode after handshake
			}(c)
		}
	}()
	return path
}

func TestDialUDSHappyPath(t *testing.T) {
	path := fakeMuxer(t, "OK 1073741824\n", true)
	conn, err := DialUDS(path, 5002)
	if err != nil {
		t.Fatalf("DialUDS: %v", err)
	}
	defer conn.Close()

	// Stream passes through after the handshake (echo).
	msg := "ping through the muxer\n"
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(buf) != msg {
		t.Fatalf("echo mismatch: %q", buf)
	}
}

func TestDialUDSGuestNotListening(t *testing.T) {
	// Muxer accepts the UDS conn but closes without OK (guest port closed).
	path := fakeMuxer(t, "", true)
	if _, err := DialUDS(path, 5002); err == nil {
		t.Fatal("EOF-without-OK accepted")
	}
}

func TestDialUDSBadReply(t *testing.T) {
	path := fakeMuxer(t, "ERR nope\n", true)
	_, err := DialUDS(path, 5002)
	if err == nil {
		t.Fatal("non-OK reply accepted")
	}
	if want := "mux handshake to port 5002"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q lacks %q", err, want)
	}
}

func TestDialUDSStaleSocket(t *testing.T) {
	path := filepath.Join(shortTempDir(t), "gone.sock")
	if _, err := DialUDS(path, 5002); err == nil {
		t.Fatal("missing socket accepted")
	}
}

// TestDialUDSHandshakeLine pins the exact wire bytes: FC's muxer parser is
// strict (P3 burned a binary-frame variant and an empty-line variant).
func TestDialUDSHandshakeLine(t *testing.T) {
	dir := shortTempDir(t)
	path := filepath.Join(dir, "vmux.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		line, _ := bufio.NewReader(c).ReadString('\n')
		got <- line
		c.Close()
	}()

	DialUDS(path, 5002) // error expected (no reply); we only care about the line
	select {
	case line := <-got:
		if line != "CONNECT 5002\n" {
			t.Fatalf("handshake line = %q, want %q", line, "CONNECT 5002\n")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("muxer never received CONNECT line")
	}
}
