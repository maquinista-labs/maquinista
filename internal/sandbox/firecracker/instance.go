// instance.go — the host-side PTY client: the provider IS the pane holder.
// The guest drops PTY output while no host conn is bound (pane is ephemeral;
// the durable record is the transcript mirror), so the provider keeps its
// attach conn for the whole session lifetime and a bounded scrollback ring
// in host memory — that ring is what CapturePane serves, tmux-style.
package firecracker

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/vsockdial"
)

// paneCap is the scrollback ring size (plan §4.1: 256 KiB class).
const paneCap = 256 << 10

var csiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)         // CSI sequences
var oscRe = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`) // OSC sequences

func stripANSI(s string) string {
	return csiRe.ReplaceAllString(oscRe.ReplaceAllString(s, ""), "")
}

// ringBuf is a bounded, mutex-guarded byte ring keeping the TAIL.
type ringBuf struct {
	mu  sync.Mutex
	buf []byte
	cap int
}

func (r *ringBuf) write(p []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if over := len(r.buf) - r.cap; over > 0 {
		n := copy(r.buf, r.buf[over:]) // compact to front: backing stays bounded
		r.buf = r.buf[:n]
	}
}

func (r *ringBuf) string() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

// Instance is the per-agent handle: one VM + its PTY session. Implements
// sandbox.Instance. Safe for concurrent use.
type Instance struct {
	id      string
	runDir  string
	proc    VMProcess // nil for adopted instances
	closeVM bool      // adopted instance: Kill should power off the guest too

	writeMu  sync.Mutex // serializes stdin frame writes
	mu       sync.Mutex
	conn     net.Conn
	follow   []net.Conn  // transcript follow conns (closed on Kill)
	closers  []io.Closer // host-side resources owned by this VM (egress)
	ring     ringBuf
	dead     bool
	killOnce sync.Once
	exited   chan struct{} // closed exactly once, when dead
	exitCode int

	// first-drive paint gate (MAQ-304): the first SendKeysWithDelay waits
	// for the TUI's first paint ("keys sent during terminal setup are
	// swallowed" — p4-7 gate lesson). painted flips once, first drive wins.
	firstDriveMu sync.Mutex
	painted      bool
}

// ptyAttach dials port 5002, sends the request, and waits for the status
// frame. Returns the un-pumping Instance (call init to start the frame loop).
func ptyAttach(uds string, req protocol.PTYRequest) (*Instance, error) {
	conn, err := vsockdial.DialUDS(uds, protocol.PortPTY)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(req)
	if err == nil {
		_, err = conn.Write(append(b, '\n'))
	}
	if err == nil {
		conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		typ, payload, rerr := protocol.ReadFrame(conn)
		if rerr != nil {
			err = fmt.Errorf("status frame: %w", rerr)
		} else if typ != protocol.FrameStatus {
			err = fmt.Errorf("first frame %#x, want status", typ)
		} else {
			var st protocol.StatusPayload
			if jerr := json.Unmarshal(payload, &st); jerr != nil {
				err = fmt.Errorf("status payload: %w", jerr)
			} else if !st.OK {
				err = fmt.Errorf("guest refused: %s", st.Error)
			}
		}
		conn.SetReadDeadline(time.Time{})
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	inst := &Instance{conn: conn, exited: make(chan struct{}), exitCode: -1}
	inst.ring.cap = paneCap
	return inst, nil
}

// init fills identity and starts the frame pump.
func (i *Instance) init(id, runDir string, proc VMProcess) {
	i.id = id
	i.runDir = runDir
	i.proc = proc
	go i.pump()
}

// deadInstance is the seam-contract answer when the VM is unreachable at
// attach time: a handle that reports gone on first use (like tmux).
func deadInstance(id string) *Instance {
	inst := &Instance{id: id, exited: make(chan struct{}), exitCode: -1}
	inst.mu.Lock()
	inst.dead = true
	inst.mu.Unlock()
	close(inst.exited)
	return inst
}

func (i *Instance) ID() string { return i.id }

// Exited closes when the child exited, the conn died, or the VM crashed.
func (i *Instance) Exited() <-chan struct{} { return i.exited }

// ExitCode is the child's exit status; -1 until exit (or on abnormal death).
func (i *Instance) ExitCode() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.exitCode
}

func (i *Instance) alive() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return !i.dead
}

// Alive implements sandbox.Instance: the handle's VM-side connection has
// not been marked dead (crash, exit, or a deadInstance from Attach).
func (i *Instance) Alive() bool { return i.alive() }

func (i *Instance) vmuxUDS() string { return i.runDir + "/vmux.sock" }

func (i *Instance) markDead(code int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.dead {
		return
	}
	i.dead = true
	i.exitCode = code
	close(i.exited)
	for _, c := range i.follow {
		c.Close()
	}
}

// pump is the frame loop: output → ring, exit → dead. Read errors before an
// exit frame mean the conn (or VM) died.
func (i *Instance) pump() {
	for {
		typ, payload, err := protocol.ReadFrame(i.conn)
		if err != nil {
			i.markDead(-1)
			return
		}
		switch typ {
		case protocol.FrameOutput:
			i.ring.write(payload)
		case protocol.FrameExit:
			code := -1
			var ex protocol.ExitPayload
			if json.Unmarshal(payload, &ex) == nil {
				code = ex.Code
			}
			i.conn.Close() // reply EOF to the guest; pump is done
			i.markDead(code)
			return
		}
	}
}

// SendKeys writes literal text into the pty (no implicit Enter).
func (i *Instance) SendKeys(text string) error {
	if !i.alive() {
		return fmt.Errorf("firecracker: instance %s gone", i.id)
	}
	i.writeMu.Lock()
	defer i.writeMu.Unlock()
	payload := []byte(text)
	for len(payload) > 0 {
		n := len(payload)
		if n > protocol.MaxPayload {
			n = protocol.MaxPayload
		}
		if err := protocol.WriteFrame(i.conn, protocol.FrameStdin, payload[:n]); err != nil {
			return err
		}
		payload = payload[n:]
	}
	return nil
}

// Submit sends one clean, bare CR (the Enter keystroke) with no bracketed
// paste framing. MAQ-342: the drive's first CR can be swallowed while pi is
// still finishing its paste/input setup, and the MAQ-338 retry used
// SendKeysWithDelay("", 0) — which on this backend wraps the retry in an
// EMPTY bracketed paste — so every re-sent Enter looked exactly like the
// lost one. The guest PTY needs no paste markers around a lone Enter; this
// is the proven submit path (kvm gate h sends the same raw CR after a drive).
func (i *Instance) Submit() error {
	return i.SendKeys("\r")
}

// SendKeysWithDelay sends text, waits delayMs, then sends Enter.
//
// Two box lessons live here (both live-found on real guest pi sessions):
//
//  1. MAQ-304: runner TUIs (pi, claude) enable BRACKETED PASTE (?2026h).
//     A raw text write followed by CR reads to the TUI as an unterminated
//     paste — the CR closes the paste instead of submitting and the prompt
//     sits forever in the input box. The terminal-faithful framing is
//     explicit paste markers around the text and a clean CR after (what a
//     real terminal sends on paste+Enter). Guest PTYs serve runner TUIs
//     only, so unconditional wrapping is safe here; tmux composes the same
//     wrappers itself.
//
//  2. MAQ-304 (the p4-7 gate knew it as "keys sent during the TUI's
//     terminal setup are swallowed"): the FIRST drive races the TUI's
//     boot. The sidecar drives the moment the inbox row is claimed — on a
//     fresh VM that can be while pi is still painting. Text may land, but
//     the submit machinery isn't listening yet. So the first write waits
//     for the pane to PAINT (any non-blank capture, ≤30s) plus a settle
//     beat before typing — the spawn paths deliberately skip readiness
//     for VMs ("checked at first drive"), and this IS that check.
func (i *Instance) SendKeysWithDelay(text string, delayMs int) error {
	// An empty text is the submit-only shape (the sidecar's retry fallback):
	// send the bare CR directly. Wrapping an empty string in paste markers
	// produces "open paste, close paste, CR", which is precisely the framing
	// a TUI can mistake for a paste and swallow instead of a submit (MAQ-342).
	if text == "" {
		return i.SendKeys("\r")
	}
	i.firstDriveMu.Lock()
	first := !i.painted
	i.firstDriveMu.Unlock()
	if first {
		i.waitForPaint(30 * time.Second)
	}
	if err := i.SendKeys("\x1b[200~" + text + "\x1b[201~"); err != nil {
		return err
	}
	time.Sleep(time.Duration(delayMs) * time.Millisecond)
	return i.SendKeys("\r")
}

// waitForPaint blocks until the pane shows a painted TUI (any non-blank
// capture) or the timeout expires — the first-drive readiness the spawn
// path defers to "first drive". One-second settle after the paint, then a
// loud note if it never painted (the drive proceeds anyway: the text echo
// retry machinery upstream handles a swallowed drive).
func (i *Instance) waitForPaint(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !i.alive() {
			break
		}
		if pane, err := i.CapturePane(false); err == nil && strings.TrimSpace(pane) != "" {
			i.firstDriveMu.Lock()
			i.painted = true
			i.firstDriveMu.Unlock()
			time.Sleep(time.Second) // settle: footer + input painted after the first frame
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	log.Printf("firecracker: instance %s: TUI never painted within %s — driving anyway (text may need a re-drive)", i.id, timeout)
	i.firstDriveMu.Lock()
	i.painted = true
	i.firstDriveMu.Unlock()
}

// CapturePane reads the visible pane: the ring tail, ANSI-stripped unless
// withAnsi (tmux capture-pane -e semantics).
func (i *Instance) CapturePane(withAnsi bool) (string, error) {
	s := i.ring.string()
	if !withAnsi {
		s = stripANSI(s)
	}
	return s, nil
}

// Kill terminates the instance. Provider-owned VM: stop the FC process
// (SIGTERM→wait→SIGKILL, no orphans). Adopted VM: close the PTY and
// best-effort power off the guest — the VM itself is unmanaged until the
// P5+ reconcile owns it.
func (i *Instance) Kill() error {
	return i.shutdown(false)
}

// shutdown tears the PTY side down and stops the underlying VM. keepDisk is
// the hibernation variant: the FC process exits but disk.img stays for the
// snapshot to resume from. killOnce keeps Kill and Suspend idempotent.
func (i *Instance) shutdown(keepDisk bool) error {
	var err error
	i.killOnce.Do(func() {
		i.markDead(-1)
		i.mu.Lock()
		conn := i.conn
		proc := i.proc
		closeVM := i.closeVM
		closers := i.closers
		i.closers = nil
		i.mu.Unlock()
		if conn != nil {
			conn.Close() // unblocks pump (already dead-marked)
		}
		// Host-side resources (the egress listener and its socket file) die
		// with the instance: a stale unix socket would block the next boot of
		// this agent, and a live listener would outlive its VM.
		for _, c := range closers {
			if cerr := c.Close(); cerr != nil {
				log.Printf("firecracker: %s: close: %v", i.id, cerr)
			}
		}
		switch {
		case proc != nil:
			if keepDisk {
				if keeper, ok := proc.(interface{ StopKeepDisk() error }); ok {
					err = keeper.StopKeepDisk()
				} else {
					err = proc.Stop()
				}
			} else {
				err = proc.Stop()
			}
		case closeVM:
			go func() {
				if !powerOffGuest(i.vmuxUDS()) {
					// best-effort failed; VM stays until reconcile owns it
				}
			}()
		}
	})
	return err
}

// addCloser registers a host-side resource that must be released when this
// instance dies. Callers add before the VM can be killed; Kill drains the
// list exactly once.
func (i *Instance) addCloser(c io.Closer) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.closers = append(i.closers, c)
}

// TranscriptSink consumes framed follow-channel traffic: a header frame
// names each guest transcript file before its first byte (first file and
// every rotation), data frames carry the raw appended bytes.
type TranscriptSink interface {
	// StartFile notes the guest file whose bytes follow (the mirror opens
	// or truncates its local copy here).
	StartFile(guestPath string)
	// Append appends bytes of the most recently started guest file.
	Append(chunk []byte)
}

// TailTranscript opens the transcript follow channel (port 5003) for the
// guest path — a literal file or a glob, which the guest polls with
// rotation — and consumes the frame stream into sink until the instance
// dies or the guest closes the conn. When the stream ends the sink is
// closed (if it implements io.Closer), which flushes the mirror file.
// sink must be safe for the single goroutine calling it.
func (i *Instance) TailTranscript(path string, sink TranscriptSink) error {
	return i.TailTranscriptFrom(path, 0, sink)
}

// TailTranscriptFrom opens the follow channel with an explicit start offset
// into the first matched guest file. The guest clamps an over-large offset
// down to the file's current size, so a large value means "stream only
// appends from now on" — used by Attach so a re-opened follow never replays
// the transcript's history into a fresh mirror.
func (i *Instance) TailTranscriptFrom(path string, offset int64, sink TranscriptSink) error {
	conn, err := vsockdial.DialUDS(i.vmuxUDS(), protocol.PortFollow)
	if err != nil {
		return fmt.Errorf("firecracker: follow dial %s: %w", path, err)
	}
	i.mu.Lock()
	i.follow = append(i.follow, conn)
	i.mu.Unlock()

	b, err := json.Marshal(protocol.FollowRequest{Path: path, Offset: offset})
	if err != nil {
		conn.Close()
		return err
	}
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, werr := conn.Write(append(b, '\n'))
	conn.SetWriteDeadline(time.Time{})
	if werr != nil {
		conn.Close()
		return werr
	}

	go func() {
		defer conn.Close()
		defer func() {
			if c, ok := sink.(io.Closer); ok {
				c.Close() // stream over (VM died / Kill): flush the mirror
			}
		}()
		for {
			typ, payload, err := protocol.ReadFrame(conn)
			if err != nil {
				return
			}
			switch typ {
			case protocol.FrameTranscriptFile:
				var h protocol.TranscriptFilePayload
				if json.Unmarshal(payload, &h) == nil && h.Path != "" {
					sink.StartFile(h.Path)
				}
			case protocol.FrameTranscriptData:
				if len(payload) > 0 {
					sink.Append(payload)
				}
			}
		}
	}()
	return nil
}

// powerOffGuest asks the guest to power off through the frozen exec channel:
// magic SysRq 'o' (no binaries needed), falling back to `poweroff -f`.
// Success signal: the muxer conn dies (FC process gone) BEFORE the command
// completes — if we see the __EXIT__ marker, the guest ignored the request.
func powerOffGuest(uds string) bool {
	conn, err := vsockdial.DialUDS(uds, protocol.PortExec)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "echo o > /proc/sysrq-trigger 2>/dev/null || poweroff -f\n"); err != nil {
		return false
	}
	buf := make([]byte, 512)
	sawMarker := false
	for {
		n, rerr := conn.Read(buf)
		if n > 0 && lastExitMarker(buf[:n]) >= 0 {
			sawMarker = true
		}
		if rerr != nil {
			return !sawMarker // EOF = muxer closed = VM went down
		}
	}
}
