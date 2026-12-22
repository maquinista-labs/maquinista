// dashboard_respawn_maq463_test.go — MAQ-463: dashRespawn tears the old
// substrate instance down BEFORE clearing its handle and flips stopped/dead
// rows into the explicit reconcile boot state. The KillLeg seam is what makes
// the dashboard path substrate-aware (VM instance ids go to Destroyer).
package gateway

import (
	"context"
	"testing"
)

func TestDashRespawnTearsDownBeforeClearingHandle(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE agents SET status='stopped' WHERE id='atlas'`); err != nil {
		t.Fatalf("seed stopped atlas: %v", err)
	}

	var calls []string
	s := New(pool, DefaultConfig(""))
	s.cfg.KillLeg = func(agentID, windowID string) error {
		calls = append(calls, agentID + ":" + windowID)
		return nil
	}
	ok, err := s.dashRespawn(ctx, "atlas")
	if err != nil {
		t.Fatalf("dashRespawn: %v", err)
	}
	if !ok {
		t.Fatal("dashRespawn reported no row")
	}
	if len(calls) != 1 || calls[0] != "atlas:wa" {
		t.Fatalf("kill calls = %v, want [atlas:wa]", calls)
	}

	var status, window string
	if err := pool.QueryRow(ctx, `
		SELECT status, COALESCE(tmux_window,'') FROM agents WHERE id='atlas'
	`).Scan(&status, &window); err != nil {
		t.Fatalf("read atlas: %v", err)
	}
	if status != "provisioning" || window != "" {
		t.Fatalf("atlas = (%s, %q), want (provisioning, \"\")", status, window)
	}

	// A teardown failure must not clear the handle: reconcile would then
	// spawn against the still-running instance and feed the breaker.
	s.cfg.KillLeg = func(string, string) error { return context.DeadlineExceeded }
	if _, err := s.dashRespawn(ctx, "atlas"); err == nil {
		t.Fatal("dashRespawn swallowed a teardown failure")
	}
}
