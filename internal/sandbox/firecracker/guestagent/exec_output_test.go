//go:build linux

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCappedExecWriterPassesSmallOutput(t *testing.T) {
	var got bytes.Buffer
	w := newCappedExecWriter(&got)
	input := []byte(strings.Repeat("small output\n", 100))
	if _, err := w.Write(input); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := w.Finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if got.String() != string(input) {
		t.Fatalf("small output changed: got %d bytes, want %d", got.Len(), len(input))
	}
}

func TestCappedExecWriterHeadTailAndMarker(t *testing.T) {
	var got bytes.Buffer
	w := newCappedExecWriter(&got)

	head := strings.Repeat("H", execHeadBytes)
	middle := strings.Repeat("M", 10000)
	tail := strings.Repeat("T", execTailBytes)
	input := head + middle + tail

	// Chunked writes exercise the tail ring, not just the single-write path.
	for rest := []byte(input); len(rest) > 0; {
		n := 997
		if n > len(rest) {
			n = len(rest)
		}
		if _, err := w.Write(rest[:n]); err != nil {
			t.Fatalf("write: %v", err)
		}
		rest = rest[n:]
	}
	if err := w.Finish(); err != nil {
		t.Fatalf("finish: %v", err)
	}

	out := got.String()
	if !strings.HasPrefix(out, head) {
		t.Fatal("output does not start with the exact head bytes")
	}
	if !strings.HasSuffix(out, tail) {
		t.Fatal("output does not end with the exact tail bytes")
	}
	if strings.Contains(out, middle[:64]) {
		t.Fatal("omitted middle bytes leaked into the capped output")
	}
	for _, want := range []string{
		fmt.Sprintf("%d bytes total", len(input)),
		fmt.Sprintf("%d bytes omitted", len(input)-execOutputCap),
		"kept first",
		"last",
		"rg -n",
		"sed -n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("truncation marker missing %q:\n%s", want, out[len(head):len(out)-len(tail)])
		}
	}
	if got.Len() < execOutputCap {
		t.Fatalf("capped output = %d bytes, want at least the %d-byte cap", got.Len(), execOutputCap)
	}
}

func TestHandleExecCapsLargeOutput(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	host := os.NewFile(uintptr(fds[0]), "host")
	defer host.Close()

	done := make(chan struct{})
	go func() {
		handleExec(fds[1])
		close(done)
	}()

	host.SetDeadline(time.Now().Add(testTimeout))
	if _, err := fmt.Fprintf(host, "awk 'BEGIN{for(i=1;i<=20000;i++) print i}'\n"); err != nil {
		t.Fatalf("send command: %v", err)
	}
	data, err := io.ReadAll(host)
	if err != nil {
		t.Fatalf("read exec output: %v", err)
	}
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("handleExec did not return")
	}

	out := string(data)
	if !bytes.HasSuffix(data, []byte("__EXIT__:0\n")) {
		t.Fatalf("missing exit marker, tail = %q", out[max(0, len(out)-200):])
	}
	if !bytes.HasPrefix(data, []byte("1\n2\n")) {
		t.Fatalf("head lost, got %q", data[:min(200, len(data))])
	}
	if !strings.Contains(out, "guest exec output truncated") {
		t.Fatal("large exec output was not capped")
	}
	if !strings.Contains(out, "19999\n20000\n") {
		t.Fatal("tail lost")
	}
}

