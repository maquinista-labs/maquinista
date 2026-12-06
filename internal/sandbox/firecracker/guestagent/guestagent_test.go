//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

const testTimeout = 5 * time.Second

func mustWriteFrame(t *testing.T, c net.Conn, typ byte, payload []byte) {
	t.Helper()
	c.SetWriteDeadline(time.Now().Add(testTimeout))
	if err := protocol.WriteFrame(c, typ, payload); err != nil {
		t.Fatalf("WriteFrame(%#x): %v", typ, err)
	}
}

func mustReadFrame(t *testing.T, c net.Conn) (byte, []byte) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(testTimeout))
	typ, payload, err := protocol.ReadFrame(c)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	return typ, payload
}

func mustStatus(t *testing.T, c net.Conn) protocol.StatusPayload {
	t.Helper()
	typ, payload := mustReadFrame(t, c)
	if typ != protocol.FrameStatus {
		t.Fatalf("got frame %#x, want status", typ)
	}
	var st protocol.StatusPayload
	if err := json.Unmarshal(payload, &st); err != nil {
		t.Fatalf("status unmarshal: %v", err)
	}
	return st
}

func mustExit(t *testing.T, c net.Conn) int {
	t.Helper()
	for {
		typ, payload := mustReadFrame(t, c)
		if typ == protocol.FrameExit {
			var ex protocol.ExitPayload
			if err := json.Unmarshal(payload, &ex); err != nil {
				t.Fatalf("exit unmarshal: %v", err)
			}
			return ex.Code
		}
		// Drain trailing echo/output frames the tty flushed before exit.
	}
}

// mustOutputContains drains output frames until the accumulated stream
// contains sub (terminal echo and ONLCR translation make exact frame
// boundaries unreliable — that is exactly the fidelity we want exercised).
func mustOutputContains(t *testing.T, c net.Conn, sub string) string {
	t.Helper()
	var acc []byte
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		if strings.Contains(string(acc), sub) {
			return string(acc)
		}
		c.SetReadDeadline(deadline)
		typ, payload, err := protocol.ReadFrame(c)
		if err != nil {
			t.Fatalf("output read: %v (acc=%q)", err, acc)
		}
		if typ != protocol.FrameOutput {
			continue // tolerate interleaved control frames
		}
		acc = append(acc, payload...)
	}
	t.Fatalf("timeout waiting for %q in output (acc=%q)", sub, acc)
	return ""
}

func spawnRequest(cmd []string, env map[string]string) string {
	b, _ := json.Marshal(protocol.PTYRequest{Cmd: cmd, Cwd: "/tmp", Rows: 24, Cols: 80, Env: env})
	return string(b) + "\n"
}

// cleanupSession kills the active test child (^C to its foreground group)
// and drains the exit frame, leaving the registry empty for the next test.
func cleanupSession(t *testing.T, c net.Conn) {
	t.Helper()
	mustWriteFrame(t, c, protocol.FrameStdin, []byte{0x03}) // SIGINT
	for {
		typ, payload := mustReadFrame(t, c)
		if typ == protocol.FrameExit {
			var ex protocol.ExitPayload
			json.Unmarshal(payload, &ex)
			if ex.Code != 0 && ex.Code != 130 && ex.Code != -1 {
				t.Logf("cleanup exit code: %d", ex.Code)
			}
			return
		}
	}
}

func TestPTYSpawnEchoExit(t *testing.T) {
	host, guest := net.Pipe()
	go ptyServe(guest)

	fmt.Fprintf(host, "%s", spawnRequest([]string{"/bin/cat"}, nil))
	st := mustStatus(t, host)
	if !st.OK || st.Attached {
		t.Fatalf("spawn status = %+v, want ok&&!attached", st)
	}

	mustWriteFrame(t, host, protocol.FrameStdin, []byte("hello\n"))
	mustOutputContains(t, host, "hello")

	// Ctrl-D (EOF in canonical mode) ends cat with code 0.
	mustWriteFrame(t, host, protocol.FrameStdin, []byte{0x04})
	if code := mustExit(t, host); code != 0 {
		t.Fatalf("cat exit = %d, want 0", code)
	}
	host.Close()
}

func TestPTYEnvInjection(t *testing.T) {
	host, guest := net.Pipe()
	go ptyServe(guest)
	defer host.Close()

	// Env non-nil replaces the child environment entirely — the provider
	// contract sends a complete env; prove the guest honors it exactly.
	fmt.Fprintf(host, "%s", spawnRequest(
		[]string{"/bin/sh", "-c", "echo w=$MC_WITNESS"},
		map[string]string{"MC_WITNESS": "witness42"},
	))
	if st := mustStatus(t, host); !st.OK {
		t.Fatalf("spawn refused: %+v", st)
	}
	acc := mustOutputContains(t, host, "w=")
	if !strings.Contains(acc, "w=witness42") {
		t.Fatalf("env not injected: %q", acc)
	}
	cleanupSession(t, host) // sh got its output but never exits on its own
}

// TestPTYAttachSurvival is the load-bearing P4 behavior: the child survives
// a host disconnect, a reattach resumes streaming, and the exit propagates.
// Output produced while UNBOUND is dropped by design (pane is ephemeral; the
// durable record is the transcript mirror on the follow port) — so the child
// here produces its assertions AFTER the reattach.
func TestPTYAttachSurvival(t *testing.T) {
	host1, guest1 := net.Pipe()
	go ptyServe(guest1)

	fmt.Fprintf(host1, "%s", spawnRequest(
		[]string{"/bin/sh", "-c", "sleep 0.4; echo mid; sleep 0.5; echo postattach; exit 9"},
		map[string]string{"PATH": "/bin:/usr/bin"},
	))
	if st := mustStatus(t, host1); !st.OK {
		t.Fatalf("spawn refused: %+v", st)
	}
	host1.Close() // detach immediately: pre-attach output may drop
	time.Sleep(100 * time.Millisecond)

	host2, guest2 := net.Pipe()
	go ptyServe(guest2)
	defer host2.Close()

	fmt.Fprintf(host2, `{"attach":true}`+"\n")
	st := mustStatus(t, host2)
	if !st.OK || !st.Attached {
		t.Fatalf("attach status = %+v, want ok&&attached", st)
	}
	mustOutputContains(t, host2, "mid")        // produced after attach
	mustOutputContains(t, host2, "postattach") // later tick, same session
	if code := mustExit(t, host2); code != 9 {
		t.Fatalf("exit = %d, want 9 (propagated through pty + frames)", code)
	}
}

func TestPTYSpawnRefusedWhileActive(t *testing.T) {
	host1, guest1 := net.Pipe()
	go ptyServe(guest1)

	fmt.Fprintf(host1, "%s", spawnRequest([]string{"/bin/sleep", "10"}, nil))
	if st := mustStatus(t, host1); !st.OK {
		t.Fatalf("first spawn refused: %+v", st)
	}

	host2, guest2 := net.Pipe()
	go ptyServe(guest2)
	fmt.Fprintf(host2, "%s", spawnRequest([]string{"/bin/sleep", "10"}, nil))
	st := mustStatus(t, host2)
	if st.OK || st.Attached || st.Error == "" {
		t.Fatalf("double spawn accepted: %+v", st)
	}
	host2.Close()

	// ^C kills sleep's foreground group → sh/sleep die → slot frees.
	cleanupSession(t, host1)
	host1.Close()
}

func TestPTYAttachNoSession(t *testing.T) {
	ptyMu.Lock()
	empty := active == nil
	ptyMu.Unlock()
	if !empty {
		t.Skip("another test leaked a session; skipping registry-empty case")
	}
	host, guest := net.Pipe()
	go ptyServe(guest)
	defer host.Close()

	fmt.Fprintf(host, `{"attach":true}`+"\n")
	st := mustStatus(t, host)
	if st.OK || st.Error == "" {
		t.Fatalf("attach on empty registry accepted: %+v", st)
	}
}

func TestFollowStreamAppend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	if err := os.WriteFile(path, []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", path)
	// Header frame first: names the file whose bytes follow.
	typ, payload := mustReadFrame(t, host)
	if typ != protocol.FrameTranscriptFile {
		t.Fatalf("first frame %#x, want transcript header", typ)
	}
	var h protocol.TranscriptFilePayload
	if err := json.Unmarshal(payload, &h); err != nil {
		t.Fatal(err)
	}
	if h.Path != path {
		t.Fatalf("header path = %q, want %q", h.Path, path)
	}
	// Then the initial content as data frames.
	if got := mustFollowData(t, host); got != "line1\n" {
		t.Fatalf("initial = %q", got)
	}

	// Append lands on the open stream.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("line2\n")
	f.Close()
	if got := mustFollowData(t, host); got != "line2\n" {
		t.Fatalf("append = %q", got)
	}

	host.Close() // host abort = follow ends
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("followServe did not return after host close")
	}
}

// TestFollowAdoptStreamsOnlyTail: the adopt path requests a huge offset
// ("follow from now"). The guest clamps it to the file size and — after the
// P4-8 drive bug — must SEEK the fd to that offset: the first send was
// replaying the file's head into the fresh mirror. Two consecutive appends
// also prove the poll loop keeps running after the first send.
func TestFollowAdoptStreamsOnlyTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	os.WriteFile(path, []byte("head\n"), 0o644)

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":9223372036854775807}`+"\n", path)
	mustFollowHeader(t, host, path)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("tail1\n")
	f.Close()
	if got := mustFollowData(t, host); got != "tail1\n" {
		t.Fatalf("first append = %q, want only the tail (head replay bug?)", got)
	}

	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("tail2\n")
	f.Close()
	if got := mustFollowData(t, host); got != "tail2\n" {
		t.Fatalf("second append = %q, loop died after first send?", got)
	}

	host.Close()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("followServe did not return after host close")
	}
}

func TestFollowWaitsForLazyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "late.jsonl") // does not exist yet

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", path)
	time.Sleep(300 * time.Millisecond) // file appears "late", like pi/claude
	if err := os.WriteFile(path, []byte("arrived\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustFollowHeader(t, host, path)
	if got := mustFollowData(t, host); got != "arrived\n" {
		t.Fatalf("content = %q", got)
	}
	host.Close()
	<-done
}

// TestFollowGlobFollowsNewestFile: the request path is a GLOB; when several
// files match, the newest by mtime is followed.
func TestFollowGlobFollowsNewestFile(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "aaa.jsonl")
	newest := filepath.Join(dir, "zzz.jsonl")
	if err := os.WriteFile(old, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // mtime must strictly separate them
	if err := os.WriteFile(newest, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", filepath.Join(dir, "*.jsonl"))
	mustFollowHeader(t, host, newest) // newest wins, not the alphabetically first
	if got := mustFollowData(t, host); got != "new\n" {
		t.Fatalf("content = %q, want the newest file's bytes", got)
	}
	host.Close()
	<-done
}

// TestFollowGlobLazyFirstMatch: the glob matches nothing at request time —
// the handler waits instead of erroring (transcripts are created lazily).
func TestFollowGlobLazyFirstMatch(t *testing.T) {
	dir := t.TempDir()
	pattern := filepath.Join(dir, "sess-*.jsonl") // matches nothing yet

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", pattern)
	time.Sleep(300 * time.Millisecond)
	first := filepath.Join(dir, "sess-abc.jsonl")
	if err := os.WriteFile(first, []byte("late first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustFollowHeader(t, host, first)
	if got := mustFollowData(t, host); got != "late first\n" {
		t.Fatalf("content = %q", got)
	}
	host.Close()
	<-done
}

// TestFollowRotation: a newer file appearing mid-follow switches the stream
// to it — header frame first, then the new file's bytes from zero.
func TestFollowRotation(t *testing.T) {
	dir := t.TempDir()
	sessA := filepath.Join(dir, "sess-a.jsonl")
	if err := os.WriteFile(sessA, []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", filepath.Join(dir, "sess-*.jsonl"))
	mustFollowHeader(t, host, sessA)
	if got := mustFollowData(t, host); got != "a1\n" {
		t.Fatalf("first file content = %q", got)
	}

	// Rotate: a new session file appears with a strictly newer mtime.
	time.Sleep(20 * time.Millisecond)
	sessB := filepath.Join(dir, "sess-b.jsonl")
	if err := os.WriteFile(sessB, []byte("b1\nb2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustFollowHeader(t, host, sessB)
	if got := mustFollowData(t, host); got != "b1\nb2\n" {
		t.Fatalf("rotated content = %q, want full new file from zero", got)
	}

	// Appends keep flowing on the new file.
	f, err := os.OpenFile(sessB, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("b3\n")
	f.Close()
	if got := mustFollowData(t, host); got != "b3\n" {
		t.Fatalf("post-rotation append = %q", got)
	}

	host.Close()
	<-done
}

func TestFollowHostGoneWhileWaiting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "never.jsonl")

	host, guest := net.Pipe()
	done := make(chan struct{})
	go func() { followServe(guest); close(done) }()

	fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", path)
	host.Close()
	select {
	case <-done:
	case <-time.After(testTimeout):
		t.Fatal("followServe did not notice host close while waiting")
	}
}

// TestFollowCancelNoLeak: canceling a live follow must end the goroutine AND
// release the followed file's fd (the handler owns exactly one fd at a time).
func TestFollowCancelNoLeak(t *testing.T) {
	countFDs := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			return -1 // /proc unavailable: skip the fd half of the assertion
		}
		return len(entries)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	if err := os.WriteFile(path, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseline := countFDs()
	for i := 0; i < 20; i++ {
		host, guest := net.Pipe()
		done := make(chan struct{})
		go func() { followServe(guest); close(done) }()
		fmt.Fprintf(host, `{"path":%q,"offset":0}`+"\n", path)
		mustFollowHeader(t, host, path)
		host.Close()
		select {
		case <-done:
		case <-time.After(testTimeout):
			t.Fatal("followServe did not return on cancel")
		}
	}
	if baseline >= 0 {
		if after := countFDs(); after > baseline+2 {
			t.Fatalf("fd leak: %d open after 20 canceled follows, baseline %d", after, baseline)
		}
	}
}

// mustFollowHeader reads one frame and asserts it is the transcript header
// for wantPath.
func mustFollowHeader(t *testing.T, c net.Conn, wantPath string) {
	t.Helper()
	typ, payload := mustReadFrame(t, c)
	if typ != protocol.FrameTranscriptFile {
		t.Fatalf("frame %#x, want transcript header", typ)
	}
	var h protocol.TranscriptFilePayload
	if err := json.Unmarshal(payload, &h); err != nil {
		t.Fatalf("header unmarshal: %v", err)
	}
	if h.Path != wantPath {
		t.Fatalf("header path = %q, want %q", h.Path, wantPath)
	}
}

// mustFollowData drains frames until it has data-frame bytes, asserting no
// second header sneaks in.
func mustFollowData(t *testing.T, c net.Conn) string {
	t.Helper()
	var acc []byte
	deadline := time.Now().Add(testTimeout)
	for {
		c.SetReadDeadline(deadline)
		typ, payload, err := protocol.ReadFrame(c)
		if err != nil {
			t.Fatalf("follow data read: %v (acc=%q)", err, acc)
		}
		switch typ {
		case protocol.FrameTranscriptData:
			acc = append(acc, payload...)
			// Frame boundaries are unreliable under the poll loop; wait a
			// beat for more, then return what settled.
			c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			typ2, payload2, err2 := protocol.ReadFrame(c)
			if err2 == nil && typ2 == protocol.FrameTranscriptData {
				acc = append(acc, payload2...)
			}
			return string(acc)
		case protocol.FrameTranscriptFile:
			t.Fatalf("unexpected header mid-file: %q", payload)
		}
	}
}

// TestPTYBinaryIsStatic documents the build contract: the guest agent must
// cross-compile static for the Alpine guest (CGO off). Not a behavior test —
// it fails loudly if someone adds a cgo dependency.
func TestGuestAgentCrossCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("build check skipped in -short")
	}
	tmp := t.TempDir()
	out := filepath.Join(tmp, "guest-agent")
	cmd := exec.Command("go", "build", "-o", out, ".")
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if err := cmd.Run(); err != nil {
		t.Fatalf("static cross-compile failed: %v", err)
	}
}
