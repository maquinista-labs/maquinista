package main

import "testing"

// TestDashboardCommandRemoved pins the MAQ-89 gate: the embedded serve path
// is gone, so `maquinista dashboard start` (and the whole dashboard command
// group) must not be registered anymore.
func TestDashboardCommandRemoved(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Use == "dashboard" {
			t.Fatal("`maquinista dashboard` is still registered; MAQ-89 removed the embedded serve path")
		}
	}
}
