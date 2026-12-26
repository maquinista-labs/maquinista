package pipeline

// ADR-0032 transition hook: the freeze/egress retires live in this package but
// must not import internal/monitor (monitor imports pipeline). The cmd layer
// wires the same transcriptcapture.CaptureAgent call here at daemon start.
// The monitor sweep remains the backstop; this narrows the VM-destroy race.

import (
	"context"
	"log"
)

var transcriptCapture func(ctx context.Context, agentID, reason string) error

// SetTranscriptCapture wires the ADR-0032 capture hook used by terminal
// pipeline transitions. nil disables the hook (tests / flag-off deployments).
func SetTranscriptCapture(fn func(ctx context.Context, agentID, reason string) error) {
	transcriptCapture = fn
}

func captureTranscriptAtTransition(ctx context.Context, agentID, reason string) {
	if transcriptCapture == nil || agentID == "" {
		return
	}
	if err := transcriptCapture(ctx, agentID, reason); err != nil {
		log.Printf("pipeline: transcript capture agent=%s reason=%s: %v", agentID, reason, err)
	}
}
