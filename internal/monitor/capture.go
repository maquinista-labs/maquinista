package monitor

// ADR-0032 transcript persistence lives in internal/transcriptcapture so the
// terminal transitions in the pipeline/gateway/bot/sidecar/cmd layers can call
// the same capture path without an import cycle. The monitor keeps the
// throttled terminal sweep as the backstop; transition hooks narrow the
// VM-destroy-beats-sweep race.

import (
	"context"
	"log"
	"time"

	"github.com/maquinista-labs/maquinista/internal/transcriptcapture"
)

const transcriptCaptureSweepInterval = 10 * time.Second

// captureTerminalTranscripts is the poll-loop entry point. It throttles the
// sweep; exported CaptureTerminalTranscripts is the direct/test entry.
func (m *Monitor) captureTerminalTranscripts(ctx context.Context) {
	if m == nil || m.pool == nil || m.config == nil || !m.config.TranscriptPersist {
		return
	}
	if !m.lastCaptureSweep.IsZero() && time.Since(m.lastCaptureSweep) < transcriptCaptureSweepInterval {
		return
	}
	m.lastCaptureSweep = time.Now()
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		log.Printf("monitor: transcript capture: %v", err)
	}
}

// CaptureTerminalTranscripts copies every terminal agent's transcript files
// into the transcripts table. A no-op when the feature flag is off or the
// pool is unavailable. Errors are per-file best-effort: one unreadable file
// never blocks the rest of the sweep.
func (m *Monitor) CaptureTerminalTranscripts(ctx context.Context) error {
	if m == nil || m.pool == nil || m.config == nil || !m.config.TranscriptPersist {
		return nil
	}
	return (&transcriptcapture.Capturer{Config: m.config, Pool: m.pool}).CaptureTerminal(ctx)
}

// CaptureAgentTranscript is the transition-hook entry point on a Monitor.
func (m *Monitor) CaptureAgentTranscript(ctx context.Context, agentID, reason string) error {
	if m == nil || m.pool == nil || m.config == nil || !m.config.TranscriptPersist {
		return nil
	}
	return transcriptcapture.CaptureAgent(ctx, m.config, m.pool, agentID, reason)
}
