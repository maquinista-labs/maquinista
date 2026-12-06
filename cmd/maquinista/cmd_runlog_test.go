package main

import (
	"strings"
	"testing"
)

// TestRunlogCommandRegistered (ADR-0016 R-08, AC5): the CLI read paths
// (list/show/export) hang off the root command.
func TestRunlogCommandRegistered(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if strings.HasPrefix(c.Use, "runlog") {
			for _, sub := range c.Commands() {
				switch sub.Use {
				case "show <task-id>", "export <task-id>":
				default:
					t.Errorf("unexpected runlog subcommand %q", sub.Use)
				}
			}
			return
		}
	}
	t.Error("expected 'runlog' command to be registered")
}
