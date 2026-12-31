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
	if len(calls) != 1 || calls[0] != "atlas:tmux:wa" {
		t.Fatalf("kill calls = %v, want [atlas:tmux:wa]", calls)
	}

	var status, window, ref string
	if err := pool.QueryRow(ctx, `
		SELECT status, COALESCE(tmux_window,''), COALESCE(instance_ref,'') FROM agents WHERE id='atlas'
	`).Scan(&status, &window, &ref); err != nil {
		t.Fatalf("read atlas: %v", err)
	}
	if status != "provisioning" || window != "" || ref != "" {
		t.Fatalf("atlas = (%s, %q, ref=%q), want (provisioning, \"\", ref=\"\")", status, window, ref)
	}

	// A teardown failure must not clear the handle: reconcile would then
	// spawn against the still-running instance and feed the breaker.
	s.cfg.KillLeg = func(string, string) error { return context.DeadlineExceeded }
	if _, err := s.dashRespawn(ctx, "atlas"); err == nil {
		t.Fatal("dashRespawn swallowed a teardown failure")
	}
}

// MAQ-521: respawn reads the canonical instance_ref, not tmux_window, so a
// Firecracker leg reaches KillLeg as "firecracker:<id>" and the cleared row
// has no stale handle left behind.
func TestDashRespawnUsesCanonicalInstanceRefForFirecracker(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		UPDATE agents
		SET status='running', runner_type='vm', tmux_window='', instance_ref='firecracker:atlas-vm'
		WHERE id='atlas'
	`); err != nil {
		t.Fatalf("seed vm atlas: %v", err)
	}

	var calls []string
	s := New(pool, DefaultConfig(""))
	s.cfg.KillLeg = func(agentID, instanceRef string) error {
		calls = append(calls, agentID+":"+instanceRef)
		return nil
	}
	ok, err := s.dashRespawn(ctx, "atlas")
	if err != nil || !ok {
		t.Fatalf("dashRespawn: ok=%v err=%v", ok, err)
	}
	if len(calls) != 1 || calls[0] != "atlas:firecracker:atlas-vm" {
		t.Fatalf("kill calls = %v, want [atlas:firecracker:atlas-vm]", calls)
	}

	var status, ref, window string
	if err := pool.QueryRow(ctx, `
		SELECT status, COALESCE(instance_ref,''), COALESCE(tmux_window,'')
		FROM agents WHERE id='atlas'
	`).Scan(&status, &ref, &window); err != nil {
		t.Fatalf("read atlas: %v", err)
	}
	if status != "running" || ref != "" || window != "" {
		t.Fatalf("atlas = (%s, ref=%q, window=%q), want running with both handles cleared", status, ref, window)
	}
}
