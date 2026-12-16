package main

import (
	"context"
	"fmt"
	"io"

	"github.com/maquinista-labs/maquinista/internal/daemonize"
	"github.com/spf13/cobra"
)

// Top-level `logs` tails the orchestrator log file. Before MAQ-89 it
// interleaved orchestrator + dashboard streams; the dashboard is no longer a
// local daemon, so there is exactly one stream now.
//
// The pre-D.5 `maquinista logs <agent-id>` (tmux-pane capture) moved
// to `maquinista agent logs <agent-id>` — see cmd_agent.go.

var (
	logsFollow    bool
	logsComponent string
)

var logsCmd = &cobra.Command{
	Use:   "logs",
	Short: "Tail the orchestrator log file",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runDaemonLogs(cmd.Context(), logsFollow, logsComponent, cmd.OutOrStdout())
	},
}

func init() {
	logsCmd.Flags().BoolVarP(&logsFollow, "follow", "f", false, "follow the log file as it grows")
	logsCmd.Flags().StringVar(&logsComponent, "component", "", "only tail one component (orchestrator)")
	rootCmd.AddCommand(logsCmd)
}

// runDaemonLogs is the public entry point for the `maquinista logs`
// command. It resolves the production spec and delegates to
// runDaemonLogsFor so tests can inject a synthetic spec without touching
// ~/.maquinista.
func runDaemonLogs(ctx context.Context, follow bool, component string, out io.Writer) error {
	return runDaemonLogsFor(ctx, follow, component, out, orchestratorSpec())
}

func runDaemonLogsFor(ctx context.Context, follow bool, component string, out io.Writer, spec daemonize.Spec) error {
	switch component {
	case "", "orchestrator", "orch":
		return daemonize.TailLogs(ctx, spec, follow, out)
	case "dashboard", "dash":
		return fmt.Errorf("unknown component %q: the local dashboard daemon was removed in MAQ-89 (the UI runs on brisakube)", component)
	default:
		return fmt.Errorf("unknown component %q (want orchestrator)", component)
	}
}
