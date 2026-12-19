package sidecar

// MAQ-338: the drive path typed the prompt into the runner TUI and sent a
// single Enter 500ms later. When that one Enter is lost — the TUI is still
// painting its boot banner / update notice, or the pane was driven before the
// input loop was live — the prompt stays parked in the input box and the
// model is never called. The leg then looks exactly like a first-token stall
// (MAQ-324) although nothing ever reached the provider.
//
// Observed 10/12 on barceloneta: 14 reviewer rounds plus every implementor
// leg sat at 0.0%/200k with the /work-on-task JSON visible in the box, while
// the provider answered in 1.3s to a direct probe. A manual
// `tmux send-keys -t <win> Enter` started the very same leg instantly (90k
// tokens in two minutes), which pins the loss to the submit keystroke, not
// to the model.

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

var (
	// submitAttempts is how many Enters we are willing to spend on one
	// drive before declaring the pane unsubmittable. Var, not const, so
	// tests can drive the retry loop without real waits.
	submitAttempts = 4
	// submitSettle is the pause after each Enter: long enough for a TUI to
	// take the prompt and start painting output.
	submitSettle = 3 * time.Second
)

const (
	// submitTailLen is how much of the driven text we look for. Short on
	// purpose: a TUI wraps the prompt, and a long token can be split
	// mid-word by the wrap, which would defeat the match.
	submitTailLen = 12
	// submitBoxLines is the bottom slice of the pane that holds the input
	// box plus the status line. The transcript sits above it, so a tail hit
	// down here means the prompt has not been taken yet.
	submitBoxLines = 6
)

var (
	ansiSeq = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	// boxRule matches the horizontal rules pi/claude draw above and below the
	// input box. When present they bound the ONLY region worth searching: a
	// submitted prompt's transcript echo can sit within the last few lines of
	// the pane, and a bottom-slice heuristic would mistake that echo for a
	// parked prompt.
	boxRule = regexp.MustCompile(`^[\-─━═]{10,}$`)
)

// submitTail returns the last submitTailLen non-space characters of text,
// which is what we hunt for in the input box.
func submitTail(text string) string {
	flat := strings.Join(strings.Fields(text), "")
	if len(flat) <= submitTailLen {
		return flat
	}
	return flat[len(flat)-submitTailLen:]
}

// inputBoxLines returns the pane lines that hold the runner's input box.
// TUIs paint the box between the last two horizontal rules; searching that
// slice (instead of the bottom N non-blank lines) keeps a submitted prompt's
// transcript echo — which can still be near the bottom before output scrolls
// — from reading as parked. Panes without the two rules fall back to the
// historical bottom slice, so backends/TUI variants we cannot delimit stay
// on the conservative path.
func inputBoxLines(lines []string) []string {
	var rules []int
	for i, line := range lines {
		if boxRule.MatchString(strings.TrimSpace(line)) {
			rules = append(rules, i)
		}
	}
	if len(rules) >= 2 {
		top, bottom := rules[len(rules)-2], rules[len(rules)-1]
		if bottom > top+1 {
			return lines[top+1 : bottom]
		}
		return nil // the two rules are adjacent: the box is visibly empty
	}
	var box []string
	for i := len(lines) - 1; i >= 0 && len(box) < submitBoxLines; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		box = append(box, lines[i])
	}
	return box
}

// promptParked reports whether the driven text is still sitting in the
// runner's input box. Once the runner takes the prompt it moves into the
// transcript above and the box empties. An empty/unknown pane (capture
// failed) is reported as not parked so a backend that cannot capture never
// blocks the drive path.
func promptParked(pane, text string) bool {
	tail := submitTail(text)
	if tail == "" {
		return false
	}
	pane = ansiSeq.ReplaceAllString(pane, "")
	box := inputBoxLines(strings.Split(pane, "\n"))
	return strings.Contains(strings.Join(strings.Fields(strings.Join(box, "")), ""), tail)
}

// SubmitParkedError is the typed loud failure of the drive's submit phase:
// the text is still in the input box after every Enter attempt. The sidecar
// detects it immediately and writes a named prompt_parked event instead of
// leaving the leg to the 30-minute freeze watchdog (MAQ-342).
type SubmitParkedError struct {
	Attempts int
}

func (e *SubmitParkedError) Error() string {
	return fmt.Sprintf("prompt never submitted: the input box still holds the drive text after %d Enters", e.Attempts)
}

// submitEnter sends the bare submit keystroke through the backend's clean
// path when it has one. On the VM backend the historical retry
// (SendKeysWithDelay("", 0)) frames an EMPTY bracketed paste before the CR —
// the exact framing that can lose the first Enter — so a parked prompt never
// clears. tmux maps the same request to its native Enter key name.
func submitEnter(inst sandbox.Instance) error {
	if s, ok := inst.(sandbox.Submitter); ok {
		return s.Submit()
	}
	return inst.SendKeysWithDelay("", 0)
}

// ensureSubmitted re-sends Enter until the prompt leaves the input box. The
// first Enter already went out with SendKeysWithDelay; this only pays the
// extra keystrokes when the runner clearly did not take the prompt, so a
// healthy drive costs one CapturePane. A pane that never clears returns a
// SubmitParkedError: the inbox row then fails with its own retry AND the
// sidecar records the named event immediately, instead of hanging until the
// two-minute stall watch (or the 30-minute freeze bound) notices.
func (m *Manager) ensureSubmitted(inst sandbox.Instance, text string) error {
	for attempt := 1; attempt <= submitAttempts; attempt++ {
		pane, err := inst.CapturePane(false)
		if err != nil {
			// A backend that cannot show us the box must not turn a
			// successful drive into a failed one: best effort only.
			return nil
		}
		if !promptParked(pane, text) {
			return nil
		}
		// Re-send the submit keystroke through the clean path: tmux `Enter`,
		// the guest PTY's bare "\r" — never an empty bracketed paste.
		if err := submitEnter(inst); err != nil {
			return fmt.Errorf("re-send submit (attempt %d): %w", attempt, err)
		}
		log.Printf("sidecar: prompt still parked in the input box after the drive — re-sent Enter (attempt %d/%d)", attempt, submitAttempts)
		time.Sleep(submitSettle)
	}
	pane, err := inst.CapturePane(false)
	if err == nil && !promptParked(pane, text) {
		return nil
	}
	return &SubmitParkedError{Attempts: submitAttempts}
}

// recordSubmitParked writes the named MAQ-342 event the moment the drive
// gives up on the input box. It lands on the pipeline's task_context ledger
// (cause prompt_parked) and — on the first inbox attempt — as one Pipeline
// note, so a stuck leg is visible immediately instead of only as a freeze
// 30 minutes later. The inbox row is failed separately and keeps its normal
// retry/dead-row lifecycle.
func (s *SidecarRunner) recordSubmitParked(ctx context.Context, parked *SubmitParkedError, inboxAttempt int) {
	li, ok := s.legInfo(ctx)
	if !ok || li.taskID == "" {
		log.Printf("sidecar %s: PROMPT PARKED after %d Enters (no task row — journal only)", s.cfg.AgentID, parked.Attempts)
		return
	}
	content := fmt.Sprintf("prompt parked (MAQ-342): the drive text stayed in the input box after %d clean Enters; the runner never took the prompt and the transcript never grew. The inbox row fails with its own retry instead of waiting for the freeze watchdog.", parked.Attempts)
	log.Printf("sidecar %s: PROMPT PARKED — %s", s.cfg.AgentID, content)
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, $2, 'observation', $3, $4)
	`, li.taskID, s.cfg.AgentID, content, pipeline.CausePromptParked); err != nil {
		log.Printf("sidecar %s: prompt-parked observation row: %v", s.cfg.AgentID, err)
	}
	if inboxAttempt <= 1 {
		pipeline.NotifyTaskf(ctx, s.pool, li.taskID,
			"🆘 Prompt not accepted — %s: the runner never took its prompt — the text stayed in the input box after %d clean Enters and no transcript was produced. The message will retry; if it keeps failing the freeze watchdog re-dispatches the leg.",
			pipeline.TaskTitle(ctx, s.pool, li.taskID), parked.Attempts)
	}
}
