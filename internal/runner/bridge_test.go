package runner

import (
	"strings"
	"testing"
)

// The brisar-bridge runner (ADR-0014 P1): registry key must equal the
// runner_type column value the spec pins ('brisar-bridge').
func TestBridgeRunner_NameAndRegistration(t *testing.T) {
	r, err := Get("brisar-bridge")
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	if r.Name() != "brisar-bridge" {
		t.Errorf("Name = %q", r.Name())
	}
}

// LaunchCommand is the bare REPL — deliberately NO soul injection: the
// persona lives in Brisar's published snapshot (no-second-copy law), and
// agentspawn.ResolveRunnerCmd only appends --system-prompt for the claude
// family, so the default path stays correct.
func TestBridgeRunner_LaunchCommand(t *testing.T) {
	r := &BridgeRunner{}
	cmd := r.LaunchCommand(Config{WorkDir: "/tmp"})
	if cmd != "brisar-bridge --serve" {
		t.Errorf("LaunchCommand = %q", cmd)
	}
	if strings.Contains(cmd, "system-prompt") || strings.Contains(cmd, "soul render") {
		t.Errorf("LaunchCommand must not inject a soul (persona is Brisar-side): %q", cmd)
	}
}

func TestBridgeRunner_InteractiveCommand(t *testing.T) {
	r := &BridgeRunner{}
	cmd := r.InteractiveCommand(`diz "oi" agora`, Config{})
	if !strings.HasPrefix(cmd, "brisar-bridge --serve ") {
		t.Errorf("InteractiveCommand = %q", cmd)
	}
	if !strings.Contains(cmd, `"diz \"oi\" agora"`) {
		t.Errorf("prompt quotes not escaped: %q", cmd)
	}
}

// Sessionless: no hook, no resume arm. The BridgeSource backfills
// agents.session_id from the transcript header.
func TestBridgeRunner_Hookless(t *testing.T) {
	r := &BridgeRunner{}
	if r.HasSessionHook() {
		t.Error("HasSessionHook = true, want false")
	}
	if len(r.EnvOverrides()) != 0 {
		t.Errorf("EnvOverrides = %v, want empty (BRISAR_* is operator env)", r.EnvOverrides())
	}
	mp := r.MonitorProfile()
	if mp.SpinnerChars != "" || mp.SeparatorRunes != nil || mp.UIPatterns != nil {
		t.Errorf("MonitorProfile must be empty (plain REPL pane), got %+v", mp)
	}
}

// ResolveDefault must never land on the bridge: it is a per-persona runner
// (operator-minted agent rows), never a system default or fallback.
func TestBridgeRunner_NeverDefaultFallback(t *testing.T) {
	for _, name := range fallbackOrder {
		if name == "brisar-bridge" {
			t.Error("brisar-bridge must not join fallbackOrder")
		}
	}
}
