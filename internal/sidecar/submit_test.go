package sidecar

// MAQ-336 regression tests: a drive whose Enter is lost leaves the prompt
// parked in the runner's input box and the model is never called. The leg
// then reports as a first-token stall (MAQ-324) although nothing reached the
// provider. Observed 10/12 on barceloneta: 14 reviewer rounds plus every
// implementor leg at 0.0%/200k with the /work-on-task JSON visible in the
// box; one manual `tmux send-keys … Enter` started the same leg instantly.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// paneInstance models a TUI pane: CapturePane returns the queued frames and
// SendKeysWithDelay("", 0) is the submit keystroke that empties the box.
type paneInstance struct {
	frames   []string // frames[0] is what the pane shows right after the drive
	enters   int
	sendErr  error
	capErr   error
	submitsA int // how many Enter presses it takes before the box clears
}

func (p *paneInstance) ID() string            { return "@1" }
func (p *paneInstance) SendKeys(string) error { return nil }
func (p *paneInstance) Kill() error           { return nil }
func (p *paneInstance) Alive() bool           { return true }
func (p *paneInstance) SendKeysWithDelay(text string, _ int) error {
	if p.sendErr != nil {
		return p.sendErr
	}
	if text == "" { // the re-send submit path
		p.enters++
	}
	return nil
}
func (p *paneInstance) CapturePane(bool) (string, error) {
	if p.capErr != nil {
		return "", p.capErr
	}
	if len(p.frames) == 0 {
		return "", nil
	}
	// Each Enter clears one frame, so a pane that needs two presses shows
	// the parked box once more after the first re-send.
	if p.enters > p.submitsA && len(p.frames) > 1 {
		return p.frames[len(p.frames)-1], nil
	}
	return p.frames[0], nil
}

var _ sandbox.Instance = (*paneInstance)(nil)

const driveText = `{"type":"task","task_id":"059029e4-f81f-4a86-8e12-62c2cce18d35","prompt":"/work-on-task 059029e4-f81f-4a86-8e12-62c2cce18d35"}`

// parkedPane is the real capture from the stalled leg: the prompt wrapped in
// the input box, status line below.
func parkedPane() string {
	return strings.Join([]string{
		"  New version 0.73.2 is available. Run: npm i -g @pi/cli",
		"──────────────────────────────────────────────────────────────",
		` {"type":"task","task_id":"059029e4-f81f-4a86-8e12-`,
		` 62c2cce18d35","prompt":"/work-on-task 059029e4-f81f-4a86-`,
		` 8e12-62c2cce18d35"}`,
		"──────────────────────────────────────────────────────────────",
		"~/code/maquinista.maq335 (maq335)",
		"↑0 ↓0 R0 0.0%/200k (auto)                    glm-5.3-flash • medium",
	}, "\n")
}

// workingPane is the same pane once the runner took the prompt: the message
// scrolled into the transcript, the box is empty, tokens are moving.
func workingPane() string {
	return strings.Join([]string{
		`❯ {"type":"task","task_id":"059029e4-f81f-4a86-8e12-62c2cce18d35",...}`,
		"Now I understand the task. It's MAQ-335: retired agent legs leak their",
		"Firecracker VM.",
		"⠏ Working...",
		"──────────────────────────────────────────────────────────────",
		"──────────────────────────────────────────────────────────────",
		"~/code/maquinista.maq335 (maq335)",
		"↑90k ↓6.4k R649k 27.5%/200k (auto)             glm-5.3-flash • medium",
	}, "\n")
}

func TestPromptParkedDetectsStalledBox(t *testing.T) {
	if !promptParked(parkedPane(), driveText) {
		t.Fatal("parked prompt in the input box must be reported as parked")
	}
	if promptParked(workingPane(), driveText) {
		t.Fatal("a submitted prompt (transcript echo, empty box) must not be reported as parked")
	}
}

func TestPromptParkedIgnoresAnsiAndTranscript(t *testing.T) {
	ansi := "\x1b[38;5;240m" + parkedPane() + "\x1b[0m"
	if !promptParked(ansi, driveText) {
		t.Fatal("ANSI colour codes must not hide a parked prompt")
	}
}

func TestPromptParkedEmptyTail(t *testing.T) {
	if promptParked(parkedPane(), "") {
		t.Fatal("an empty drive text must never report as parked")
	}
}

func TestEnsureSubmittedResendsEnterUntilTaken(t *testing.T) {
	inst := &paneInstance{frames: []string{parkedPane(), workingPane()}, submitsA: 1}
	m := &Manager{}
	if err := m.ensureSubmitted(inst, driveText); err != nil {
		t.Fatalf("ensureSubmitted: %v", err)
	}
	if inst.enters == 0 {
		t.Fatal("a parked prompt must trigger at least one re-sent Enter")
	}
}

func TestEnsureSubmittedNoopWhenTaken(t *testing.T) {
	inst := &paneInstance{frames: []string{workingPane()}}
	m := &Manager{}
	if err := m.ensureSubmitted(inst, driveText); err != nil {
		t.Fatalf("ensureSubmitted: %v", err)
	}
	if inst.enters != 0 {
		t.Fatalf("a taken prompt must cost no extra Enter, got %d", inst.enters)
	}
}

func TestEnsureSubmittedFailsWhenNeverTaken(t *testing.T) {
	oldSettle, oldAttempts := submitSettle, submitAttempts
	submitSettle, submitAttempts = time.Millisecond, 3
	t.Cleanup(func() { submitSettle, submitAttempts = oldSettle, oldAttempts })
	inst := &paneInstance{frames: []string{parkedPane(), parkedPane()}}
	m := &Manager{}
	err := m.ensureSubmitted(inst, driveText)
	if err == nil {
		t.Fatal("a prompt that never leaves the box must surface an error, not hang the leg")
	}
	if !strings.Contains(err.Error(), "never submitted") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnsureSubmittedBlindBackendIsBestEffort(t *testing.T) {
	inst := &paneInstance{capErr: fmt.Errorf("no pane")}
	m := &Manager{}
	if err := m.ensureSubmitted(inst, driveText); err != nil {
		t.Fatalf("a backend that cannot capture must not fail the drive: %v", err)
	}
}
