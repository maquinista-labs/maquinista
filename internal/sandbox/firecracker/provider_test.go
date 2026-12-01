// provider_test.go — host-side provider tests against a scripted fake guest
// agent. The fake speaks the real wire contracts (CONNECT handshake on the
// muxer UDS, exec marker on 5001, PTYRequest + frames on 5002, raw follow on
// 5003) so the provider is tested end-to-end without KVM or a VM image.
package firecracker

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// ---------------------------------------------------------------- fake guest

type fakeChild struct {
	writeMu sync.Mutex
	conn    net.Conn // host conn currently bound
	dead    bool
}

func (c *fakeChild) writeFrame(typ byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.conn == nil || c.dead {
		return fmt.Errorf("fake guest: no bound conn")
	}
	return protocol.WriteFrame(c.conn, typ, payload)
}

type fakeGuest struct {
	t   *testing.T
	uds string

	mu    sync.Mutex
	ln    net.Listener
	child *fakeChild
	conns []net.Conn
	cmds  []string              // exec commands received
	reqs  []protocol.PTYRequest // PTY requests received
	down  bool                  // powered off: muxer + conns closed
	fbuf  []byte                // bytes served on the follow channel
}

func newFakeGuest(t *testing.T, uds string) *fakeGuest {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(uds), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	os.Remove(uds)
	ln, err := net.Listen("unix", uds)
	if err != nil {
		t.Fatalf("listen %s: %v", uds, err)
	}
	g := &fakeGuest{t: t, uds: uds, ln: ln}
	go g.accept()
	t.Cleanup(g.shutdown)
	return g
}

func (g *fakeGuest) shutdown() {
	g.mu.Lock()
	if g.ln != nil {
		g.ln.Close()
		g.ln = nil
	}
	conns := g.conns
	g.conns = nil
	g.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

func (g *fakeGuest) powerOff() {
	g.mu.Lock()
	g.down = true
	g.mu.Unlock()
	g.shutdown()
}

func (g *fakeGuest) isDown() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.down
}

func (g *fakeGuest) accept() {
	for {
		c, err := g.ln.Accept()
		if err != nil {
			return
		}
		g.mu.Lock()
		g.conns = append(g.conns, c)
		g.mu.Unlock()
		go g.serve(c)
	}
}

func (g *fakeGuest) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	var port int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "CONNECT %d", &port); err != nil {
		return
	}
	fmt.Fprintf(c, "OK 1025\n")
	switch port {
	case protocol.PortExec:
		g.serveExec(c, br)
	case protocol.PortPTY:
		g.servePTY(c, br)
	case protocol.PortFollow:
		g.serveFollow(c, br)
	}
}

func (g *fakeGuest) serveExec(c net.Conn, br *bufio.Reader) {
	for {
		cmd, err := br.ReadString('\n')
		if err != nil {
			return
		}
		cmd = strings.TrimSpace(cmd)
		g.mu.Lock()
		g.cmds = append(g.cmds, cmd)
		g.mu.Unlock()
		if strings.Contains(cmd, "sysrq-trigger") {
			g.powerOff() // guest dies before the marker: host sees bare EOF
			return
		}
		if _, err := fmt.Fprintf(c, "__EXIT__:0\n"); err != nil {
			return
		}
	}
}

func (g *fakeGuest) servePTY(c net.Conn, br *bufio.Reader) {
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	var req protocol.PTYRequest
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		return
	}
	g.mu.Lock()
	g.reqs = append(g.reqs, req)
	g.mu.Unlock()

	if req.Attach {
		g.mu.Lock()
		child := g.child
		g.mu.Unlock()
		if child == nil {
			writeStatus(c, protocol.StatusPayload{OK: false, Error: "no active session"})
			return
		}
		child.writeMu.Lock()
		if child.dead {
			child.writeMu.Unlock()
			writeStatus(c, protocol.StatusPayload{OK: false, Error: "session exited"})
			return
		}
		child.conn = c
		child.writeMu.Unlock()
		if writeStatus(c, protocol.StatusPayload{OK: true, Attached: true}) != nil {
			return
		}
		g.pumpStdin(c, br, child)
		return
	}

	g.mu.Lock()
	if g.child != nil {
		old := g.child
		old.writeMu.Lock()
		dead := old.dead
		old.writeMu.Unlock()
		if !dead {
			g.mu.Unlock()
			writeStatus(c, protocol.StatusPayload{OK: false, Error: "session active"})
			return
		}
	}
	child := &fakeChild{conn: c}
	g.child = child
	g.mu.Unlock()

	if writeStatus(c, protocol.StatusPayload{OK: true}) != nil {
		return
	}
	child.writeFrame(protocol.FrameOutput, []byte("ready\r\n"))
	g.pumpStdin(c, br, child)
}

func (g *fakeGuest) pumpStdin(c net.Conn, br *bufio.Reader, child *fakeChild) {
	// Input arrives frame-by-frame (SendKeysWithDelay sends text, then "\r" in
	// a second frame), so the line matcher accumulates.
	var line []byte
	for {
		typ, payload, err := protocol.ReadFrame(br)
		if err != nil {
			child.writeMu.Lock()
			if child.conn == c {
				child.conn = nil
			}
			child.writeMu.Unlock()
			return
		}
		if typ != protocol.FrameStdin {
			continue
		}
		child.writeFrame(protocol.FrameOutput, payload) // echo, like a tty
		line = append(line, payload...)
		if strings.Contains(string(line), "exit\r") {
			child.writeMu.Lock()
			child.dead = true
			child.writeMu.Unlock()
			ex, _ := json.Marshal(protocol.ExitPayload{Code: 0})
			protocol.WriteFrame(c, protocol.FrameExit, ex)
			return
		}
	}
}

func (g *fakeGuest) serveFollow(c net.Conn, br *bufio.Reader) {
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	var req protocol.FollowRequest
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		return
	}
	g.mu.Lock()
	data := append([]byte(nil), g.fbuf...)
	g.mu.Unlock()
	c.Write(data)
}

func (g *fakeGuest) setFollow(data string) {
	g.mu.Lock()
	g.fbuf = []byte(data)
	g.mu.Unlock()
}

func (g *fakeGuest) snapshot() (cmds []string, reqs []protocol.PTYRequest) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.cmds...), append([]protocol.PTYRequest(nil), g.reqs...)
}

func writeStatus(w io.Writer, st protocol.StatusPayload) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return protocol.WriteFrame(w, protocol.FrameStatus, b)
}

// ------------------------------------------------------------- fake launcher

type fakeLauncher struct {
	t          *testing.T
	startGuest bool

	mu       sync.Mutex
	guests   []*fakeGuest
	launches []VMSpec
	stops    int
}

func (l *fakeLauncher) Launch(spec VMSpec) (VMProcess, error) {
	l.mu.Lock()
	l.launches = append(l.launches, spec)
	l.mu.Unlock()
	uds := filepath.Join(spec.RunDir, "vmux.sock")
	if l.startGuest {
		if err := os.MkdirAll(spec.RunDir, 0o755); err != nil {
			return nil, err
		}
		g := newFakeGuest(l.t, uds)
		l.mu.Lock()
		l.guests = append(l.guests, g)
		l.mu.Unlock()
	}
	return &fakeProc{l: l, uds: uds, done: make(chan struct{})}, nil
}

func (l *fakeLauncher) stopCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stops
}

func (l *fakeLauncher) launchSpecs() []VMSpec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]VMSpec(nil), l.launches...)
}

type fakeProc struct {
	l    *fakeLauncher
	uds  string
	done chan struct{}
	once sync.Once
}

func (p *fakeProc) VsockUDS() string      { return p.uds }
func (p *fakeProc) Done() <-chan struct{} { return p.done }

func (p *fakeProc) Stop() error {
	p.once.Do(func() {
		p.l.mu.Lock()
		p.l.stops++
		p.l.mu.Unlock()
		close(p.done)
	})
	return nil
}

// ------------------------------------------------------------------- helpers

func waitContains(t *testing.T, inst *Instance, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		out, _ = inst.CapturePane(true)
		if strings.Contains(out, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pane never contained %q; last pane %q", want, out)
}

func waitCond(t *testing.T, cond func() bool, why string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", why)
}

func testProvider(t *testing.T, l *fakeLauncher) (*Provider, string) {
	t.Helper()
	runDir := t.TempDir()
	p := NewProvider(Config{
		RunDir:      runDir,
		VCPUs:       1,
		MemMib:      128,
		BootTimeout: 3 * time.Second,
	}, l)
	return p, runDir
}

// --------------------------------------------------------------------- tests

func TestSpawnPTYRoundtripAndKill(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, _ := testProvider(t, l)

	if err := p.EnsureSession("maq"); err != nil {
		t.Fatalf("EnsureSession with injected launcher must not preflight: %v", err)
	}

	handle, err := p.Spawn("maq", "a1", "/work", "pi --resume", map[string]string{"TERM": "xterm-256color"})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	inst := handle.(*Instance)
	waitContains(t, inst, "ready") // guest status OK + first output frame

	if err := inst.SendKeys("hello"); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	waitContains(t, inst, "hello")

	out, err := inst.CapturePane(false)
	if err != nil {
		t.Fatalf("CapturePane: %v", err)
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("CapturePane(withAnsi=false) leaked escape sequences: %q", out)
	}

	// The provider's request must carry the full env + cwd + shell line.
	_, reqs := l.guests[0].snapshot()
	if len(reqs) != 1 {
		t.Fatalf("want 1 pty request, got %d", len(reqs))
	}
	req := reqs[0]
	if strings.Join(req.Cmd, " ") != "/bin/sh -c pi --resume" {
		t.Fatalf("pty cmd = %v", req.Cmd)
	}
	if req.Cwd != "/work" || req.Env["TERM"] != "xterm-256color" {
		t.Fatalf("pty cwd/env = %q / %v", req.Cwd, req.Env)
	}

	// Attach of a live, provider-owned instance returns the same handle.
	again, err := p.Attach("maq", "a1")
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if again.(*Instance) != inst {
		t.Fatalf("Attach returned a different handle for a live instance")
	}

	if err := inst.SendKeysWithDelay("exit", 5); err != nil {
		t.Fatalf("SendKeysWithDelay: %v", err)
	}
	select {
	case <-inst.Exited():
	case <-time.After(3 * time.Second):
		t.Fatalf("exit frame never arrived")
	}
	if code := inst.ExitCode(); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}

	if err := inst.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	waitCond(t, func() bool { return l.stopCount() == 1 }, "VM stop")
	if spec := l.launchSpecs()[0]; spec.GuestCID < 3 {
		t.Fatalf("guest CID %d collides with reserved CIDs", spec.GuestCID)
	}
}

func TestSpawnProbeFailureStopsVM(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: false} // no guest: probe never answers
	runDir := t.TempDir()
	p := NewProvider(Config{RunDir: runDir, BootTimeout: 300 * time.Millisecond}, l)

	if _, err := p.Spawn("maq", "a2", "/work", "pi", nil); err == nil {
		t.Fatalf("Spawn must fail when the guest never becomes ready")
	}
	if got := l.stopCount(); got != 1 {
		t.Fatalf("half-booted VM left behind: stops = %d, want 1", got)
	}
}

func TestAttachAdoptsRunningVM(t *testing.T) {
	runDir := t.TempDir()
	// A previous process owns this VM: muxer socket + a live child.
	g := newFakeGuest(t, filepath.Join(runDir, "a3", "vmux.sock"))
	g.mu.Lock()
	g.child = &fakeChild{}
	g.mu.Unlock()

	l := &fakeLauncher{t: t}
	p := NewProvider(Config{RunDir: runDir, BootTimeout: time.Second}, l)

	handle, err := p.Attach("maq", "a3")
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	inst := handle.(*Instance)
	if err := inst.SendKeys("adopted"); err != nil {
		t.Fatalf("SendKeys on adopted instance: %v", err)
	}
	waitContains(t, inst, "adopted")

	// Kill on an adopted instance powers the guest off (no FC process to
	// signal — the guest is asked to go down, best-effort).
	if err := inst.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	waitCond(t, g.isDown, "guest power off")
	cmds, _ := g.snapshot()
	found := false
	for _, c := range cmds {
		if strings.Contains(c, "sysrq-trigger") {
			found = true
		}
	}
	if !found {
		t.Fatalf("power-off command never reached the guest: %v", cmds)
	}
}

func TestAttachMissingVMReturnsDeadHandle(t *testing.T) {
	l := &fakeLauncher{t: t}
	p, runDir := testProvider(t, l)

	inst, err := p.Attach("maq", "gone")
	if err != nil {
		t.Fatalf("Attach must not fail on a missing instance: %v", err)
	}
	if err := inst.SendKeys("x"); err == nil {
		t.Fatalf("SendKeys on a dead handle must error")
	}
	if out, _ := inst.CapturePane(false); out != "" {
		t.Fatalf("dead handle pane = %q", out)
	}
	if err := inst.Kill(); err != nil {
		t.Fatalf("Kill on dead handle: %v", err)
	}
	if len(l.launchSpecs()) != 0 {
		t.Fatalf("Attach must never launch a VM")
	}
	_ = runDir
}

func TestBadInstanceIDRejected(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, _ := testProvider(t, l)
	for _, bad := range []string{"", "../etc", "a/b", "-rf"} {
		if _, err := p.Spawn("maq", bad, "/work", "pi", nil); err == nil {
			t.Fatalf("Spawn(%q) must be rejected", bad)
		}
	}
}

func TestTailTranscriptPassthrough(t *testing.T) {
	tmp := t.TempDir()
	g := newFakeGuest(t, filepath.Join(tmp, "vmux.sock"))
	g.setFollow("{\"type\":\"assistant\"}\n")

	inst := &Instance{id: "x", runDir: tmp, exited: make(chan struct{}), exitCode: -1}
	inst.ring.cap = 16

	var mu sync.Mutex
	var got []byte
	if err := inst.TailTranscript("/transcript.jsonl", func(chunk []byte) {
		mu.Lock()
		got = append(got, chunk...)
		mu.Unlock()
	}); err != nil {
		t.Fatalf("TailTranscript: %v", err)
	}
	waitCond(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) > 0
	}, "follow bytes")
	mu.Lock()
	s := string(got)
	mu.Unlock()
	if s != "{\"type\":\"assistant\"}\n" {
		t.Fatalf("follow bytes = %q (must be byte-identical)", s)
	}
	inst.Kill()
}

func TestRingTrimAndANSIScrub(t *testing.T) {
	if s := stripANSI("\x1b[1;31mred\x1b[0m plain \x1b]0;title\x07tail"); s != "red plain tail" {
		t.Fatalf("stripANSI = %q", s)
	}
	var r ringBuf
	r.cap = 5
	r.write([]byte("abc"))
	r.write([]byte("def"))
	if s := r.string(); s != "bcdef" {
		t.Fatalf("ring tail = %q, want bcdef", s)
	}
}
