package main

import (
	"github.com/spf13/cobra"
)

// Top-level `stop` tears down the orchestrator daemon (bot + monitor +
// dispatcher + tmux/DB cleanup). The dashboard is no longer a local daemon
// since MAQ-89; the UI runs on brisakube and is stopped/rolled out there.

var stopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop the orchestrator daemon",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runOrchestratorStop()
	},
}
