package maquinista

import (
	"testing"

	"github.com/maquinista-labs/maquinista/internal/monitor"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// TestRegisterVMTranscriptSource: the boot wiring must register the VM source
// under the "vm" runner name that firecracker windows carry, so the bot's
// GetSource lookup resolves it instead of falling back to ClaudeProfile.
func TestRegisterVMTranscriptSource(t *testing.T) {
	src := registerVMTranscriptSource(t.TempDir(), state.NewMonitorState())
	got, err := monitor.GetSource("vm")
	if err != nil {
		t.Fatalf("GetSource(\"vm\"): %v", err)
	}
	if got != src {
		t.Fatalf("GetSource(\"vm\") = %T %p, want registered VMSource %p", got, got, src)
	}
}
