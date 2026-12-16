package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/daemonize"
)

// TestLogsCommandRegistered asserts the top-level daemon tailer is
// installed on rootCmd.
func TestLogsCommandRegistered(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Use == "logs" {
			return
		}
	}
	t.Error("expected 'logs' command to be registered on rootCmd")
}

// TestAgentLogsCommandRegistered asserts the pre-D.5 tmux-pane
// capture moved under `maquinista agent logs`.
func TestAgentLogsCommandRegistered(t *testing.T) {
	for _, c := range agentCmd.Commands() {
		if c.Use == "logs <agent-id>" {
			return
		}
	}
	t.Error("expected 'agent logs' command to be registered")
}

func TestAgentLogsCommandFlags(t *testing.T) {
	if agentLogsCmd.Flags().Lookup("lines") == nil {
		t.Error("expected --lines flag on agent logs command")
	}
}

func TestLogsCommandFlags(t *testing.T) {
	if logsCmd.Flags().Lookup("follow") == nil {
		t.Error("expected --follow flag on logs command")
	}
	if logsCmd.Flags().Lookup("component") == nil {
		t.Error("expected --component flag on logs command")
	}
}

func TestRunDaemonLogs_ComponentOrchestrator(t *testing.T) {
	dir := t.TempDir()
	orchLog := filepath.Join(dir, "orch.log")
	if err := os.WriteFile(orchLog, []byte("orch-line-one\norch-line-two\n"), 0o644); err != nil {
		t.Fatalf("seed orch: %v", err)
	}

	spec := daemonize.Spec{Name: "orchestrator", LogPath: orchLog}

	var buf strings.Builder
	if err := runDaemonLogsFor(context.Background(), false, "orch", &buf, spec); err != nil {
		t.Fatalf("runDaemonLogsFor: %v", err)
	}
	if !strings.Contains(buf.String(), "orch-line-one") {
		t.Fatalf("component=orch output = %q; want orch lines", buf.String())
	}
}

func TestRunDaemonLogs_UnknownComponent(t *testing.T) {
	spec := daemonize.Spec{Name: "orchestrator", LogPath: filepath.Join(t.TempDir(), "orch.log")}
	for _, component := range []string{"nope", "dashboard"} {
		err := runDaemonLogsFor(context.Background(), false, component, nil, spec)
		if err == nil || !strings.Contains(err.Error(), "unknown component") {
			t.Fatalf("component %q err = %v; want unknown component error", component, err)
		}
	}
}
