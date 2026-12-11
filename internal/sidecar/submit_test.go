package sidecar

// MAQ-336 regression tests: a drive whose Enter is lost leaves the prompt
// parked in the runner's input box and the model is never called. The leg
// then reports as a first-token stall (MAQ-324) although nothing reached the
// provider. Observed 10/12 on barceloneta: 14 reviewer rounds plus every
// implementor leg at 0.0%/200k with the /work-on-task JSON visible in the
// box; one manual `tmux send-keys … Enter` started the same leg instantly.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// paneInstance models a TUI pane: CapturePane returns the queued frames and
// Submit (falling back to SendKeysWithDelay("", 0)) is the keystroke that
// empties the box.
type paneInstance struct {
	frames      []string // frames[0] is what the pane shows right after the drive
	enters      int
	cleanSubmit int // Submit() calls (the MAQ-342 bare-Enter retry path)
	sendErr     error
	capErr      error
	submitsA    int // how many Enter presses it takes before the box clears
}

func (p *paneInstance) ID() string            { return "@1" }
func (p *paneInstance) SendKeys(string) error { return nil }
func (p *paneInstance) Kill() error           { return nil }
func (p *paneInstance) Alive() bool           { return true }
func (p *paneInstance) SendKeysWithDelay(text string, _ int) error {
	if p.sendErr != nil {
		return p.sendErr
	}
	if text == "" { // the fallback re-send submit path
		p.enters++
	}
	return nil
}

// Submit is the clean MAQ-342 retry: a bare Enter, never an empty paste.
func (p *paneInstance) Submit() error {
	if p.sendErr != nil {
		return p.sendErr
	}
	p.enters++
	p.cleanSubmit++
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

// TestPromptParkedIgnoresEchoAboveEmptyBox pins the box-boundary check: a
// submitted prompt's transcript echo can sit in the last few pane lines
// before any output scrolls, while the box between the rules is empty. The
// old bottom-slice heuristic would call that parked and burn four Enters on a
// healthy leg.
func TestPromptParkedIgnoresEchoAboveEmptyBox(t *testing.T) {
	pane := strings.Join([]string{
		"❯ " + driveText,
		"⠏ Working...",
		"──────────────────────────────────────────────────────────────",
		"──────────────────────────────────────────────────────────────",
		"~/code/maquinista.maq342 (maq342)",
		"↑0 ↓0 R0 0.0%/200k (auto)                    glm-5.3-flash • medium",
	}, "\n")
	if promptParked(pane, driveText) {
		t.Fatal("a transcript echo above an empty input box must not read as parked")
	}
}

// TestPromptParkedFindsLongWrappedPrompt: a prompt taller than the fallback
// bottom slice still sits between the box rules and must be detected, or the
// clean-Enter retry never fires for long task payloads.
func TestPromptParkedFindsLongWrappedPrompt(t *testing.T) {
	var box []string
	for i := 0; i < 10; i++ {
		box = append(box, "wrapped prompt line "+string(rune('a'+i)))
	}
	box = append(box, "tail "+submitTail(driveText))
	pane := strings.Join(append(append([]string{
		"❯ previous transcript entry",
		"──────────────────────────────────────────────────────────────",
	}, box...),
		"──────────────────────────────────────────────────────────────",
		"~/code/maquinista.maq342 (maq342)",
		"↑0 ↓0 R0 0.0%/200k (auto)",
	), "\n")
	if !promptParked(pane, driveText) {
		t.Fatal("a wrapped prompt between the box rules must be reported as parked")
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
	if inst.cleanSubmit == 0 {
		t.Fatal("the retry must use the clean Submit path (bare Enter, no empty paste framing)")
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

// TestParkedSubmitFailsLoudAtDrive is the MAQ-342 regression: a driven guest
// leg whose submit is swallowed must not sit silent until the freeze bound.
// The drive returns the typed parked error, the inbox row fails immediately,
// and a named prompt_parked observation lands on the task ledger.
func TestParkedSubmitFailsLoudAtDrive(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	const inboxID = "11111111-1111-1111-1111-111111111111"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_inbox (id, agent_id, from_kind, content, status, attempts, max_attempts)
		VALUES ($1, 'impl-tw', 'user', '{"type":"text","text":"prompt"}'::jsonb, 'pending', 0, 1)
	`, inboxID); err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	cfg := watchConfig("impl-tw")
	cfg.SubmitConfirmTimeout = 0
	s := New(pool, cfg, PtyDriverFunc(func(ctx context.Context, text string) error {
		return &SubmitParkedError{Attempts: 4}
	}), noopTailer{})

	processed, err := s.processOneInbox(ctx)
	if err != nil {
		t.Fatalf("processOneInbox: %v", err)
	}
	if !processed {
		t.Fatal("the inbox row must be claimed and driven")
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM task_context WHERE cause = 'prompt_parked'`); n != 1 {
		t.Fatalf("prompt_parked observations = %d, want 1", n)
	}
	var lastError string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(last_error,'') FROM agent_inbox WHERE id=$1`, inboxID).Scan(&lastError); err != nil {
		t.Fatalf("read inbox: %v", err)
	}
	if !strings.Contains(lastError, "never submitted") {
		t.Fatalf("inbox last_error = %q, want the parked submit error", lastError)
	}
}
