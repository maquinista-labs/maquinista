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
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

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

var ansiSeq = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// submitTail returns the last submitTailLen non-space characters of text,
// which is what we hunt for in the input box.
func submitTail(text string) string {
	flat := strings.Join(strings.Fields(text), "")
	if len(flat) <= submitTailLen {
		return flat
	}
	return flat[len(flat)-submitTailLen:]
}

// promptParked reports whether the driven text is still sitting in the
// runner's input box. The box is the bottom of the pane; once the runner
// takes the prompt it moves into the transcript above and the box empties.
// An empty/unknown pane (capture failed) is reported as not parked so a
// backend that cannot capture never blocks the drive path.
func promptParked(pane, text string) bool {
	tail := submitTail(text)
	if tail == "" {
		return false
	}
	pane = ansiSeq.ReplaceAllString(pane, "")
	lines := strings.Split(pane, "\n")
	var box []string
	for i := len(lines) - 1; i >= 0 && len(box) < submitBoxLines; i-- {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		box = append(box, lines[i])
	}
	return strings.Contains(strings.Join(strings.Fields(strings.Join(box, "")), ""), tail)
}

// ensureSubmitted re-sends Enter until the prompt leaves the input box. The
// first Enter already went out with SendKeysWithDelay; this only pays the
// extra keystrokes when the runner clearly did not take the prompt, so a
// healthy drive costs one CapturePane. A pane that never clears returns an
// error: the inbox row then fails with its own retry instead of hanging
// until the two-minute stall watch calls it a model stall.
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
		// Re-send the submit keystroke through the proven path: empty text
		// then Enter (`tmux send-keys Enter` on the tmux side, a bare "\r"
		// on the guest PTY). SendKeysWithDelay("", 0) is that pair, so the
		// retry needs no new seam method.
		if err := inst.SendKeysWithDelay("", 0); err != nil {
			return fmt.Errorf("re-send submit (attempt %d): %w", attempt, err)
		}
		log.Printf("sidecar: prompt still parked in the input box after the drive — re-sent Enter (attempt %d/%d)", attempt, submitAttempts)
		time.Sleep(submitSettle)
	}
	pane, err := inst.CapturePane(false)
	if err == nil && !promptParked(pane, text) {
		return nil
	}
	return fmt.Errorf("prompt never submitted: the input box still holds the drive text after %d Enters", submitAttempts)
}
