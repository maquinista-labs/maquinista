// reconcile_vmsweep_test.go — MAQ-335: the two VM-leak closes, against a
// real Postgres: sweepRetiredVMLegs destroys exactly the booted legs whose
// agent row is gone/terminal/operator-killed and never touches rows the
// reconcile and adoption passes own; killLegFunc routes VM ids to the
// provider's Destroyer and keeps tmux handles on the tmux path.
package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	sandboxtmux "github.com/maquinista-labs/maquinista/internal/sandbox/tmux"
)

// fakeDestroyer records Destroy calls; LiveLegs answers from a fixed list.
type fakeDestroyer struct {
	legs      []string
	destroyed []string
	failOn    string // id to fail Destroy on ("" = never fails)
}

func (f *fakeDestroyer) Backend() string            { return "firecracker" }
func (f *fakeDestroyer) EnsureSession(string) error { return nil }
func (f *fakeDestroyer) Spawn(string, string, string, string, map[string]string) (sandbox.Instance, error) {
	return nil, nil
}
func (f *fakeDestroyer) Attach(string, string) (sandbox.Instance, error) { return nil, nil }
func (f *fakeDestroyer) LiveLegs() ([]string, error)                     { return f.legs, nil }
func (f *fakeDestroyer) Destroy(id string) error {
	if f.failOn == id {
		return context.DeadlineExceeded
	}
	f.destroyed = append(f.destroyed, id)
	return nil
}

var (
	_ sandbox.Provider  = (*fakeDestroyer)(nil)
	_ sandbox.Destroyer = (*fakeDestroyer)(nil)
)

func seedVMLegRow(t *testing.T, pool *pgxpool.Pool, id, status string, stopRequested bool) {
	t.Helper()
	// Firecracker shape (MAQ-339): the leg instance id is agents.id, while
	// tmux_window is left empty because it is a tmux-backend concept.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, role, status, stop_requested, window_name, started_at, last_seen)
		VALUES ($1, 'maquinista', '', 'reviewer', $2, $3, $1, NOW(), NOW())
		ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, stop_requested = EXCLUDED.stop_requested
	`, id, status, stopRequested); err != nil {
		t.Fatalf("seed agent row %s: %v", id, err)
	}
}

// TestSweepRetiredVMLegsMatchesFirecrackerRowsByID is the MAQ-339
// regression: a live Firecracker leg (empty tmux_window, id == leg name)
// must survive a sweep pass instead of being destroyed as "row gone".
func TestSweepRetiredVMLegsMatchesFirecrackerRowsByID(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	leg := "implementor-84ec719a-r93"
	seedVMLegRow(t, pool, leg, "running", false)

	var tmuxWindow string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(tmux_window,'') FROM agents WHERE id = $1`, leg).Scan(&tmuxWindow); err != nil {
		t.Fatalf("read seeded row: %v", err)
	}
	if tmuxWindow != "" {
		t.Fatalf("seed tmux_window = %q, want empty (Firecracker shape)", tmuxWindow)
	}

	prov := &fakeDestroyer{legs: []string{leg}}
	sweepRetiredVMLegs(ctx, pool, prov)
	if len(prov.destroyed) != 0 {
		t.Fatalf("live Firecracker leg destroyed by sweep: %v", prov.destroyed)
	}

	// The same row, once retired, is still reaped by the id-keyed sweep.
	if _, err := pool.Exec(ctx, `UPDATE agents SET status = 'dead' WHERE id = $1`, leg); err != nil {
		t.Fatalf("retire row: %v", err)
	}
	sweepRetiredVMLegs(ctx, pool, prov)
	if len(prov.destroyed) != 1 || prov.destroyed[0] != leg {
		t.Fatalf("destroyed = %v, want [%s] after the row retired", prov.destroyed, leg)
	}
}

func TestSweepRetiredVMLegs(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	dead, archived, gone, running, parked, killed := "leg-dead", "leg-archived", "leg-gone", "leg-running", "leg-stopped", "leg-stopped-req"
	legs := []string{dead, archived, gone, running, parked, killed}
	seedVMLegRow(t, pool, dead, "dead", false)
	seedVMLegRow(t, pool, archived, "archived", false)
	// gone: no row — the substrate outlived the agents table.
	seedVMLegRow(t, pool, running, "running", false)
	seedVMLegRow(t, pool, parked, "stopped", false)
	seedVMLegRow(t, pool, killed, "stopped", true)

	prov := &fakeDestroyer{legs: legs}
	sweepRetiredVMLegs(ctx, pool, prov)

	destroyed := map[string]bool{}
	for _, id := range prov.destroyed {
		destroyed[id] = true
	}
	for _, id := range []string{dead, archived, gone, killed} {
		if !destroyed[id] {
			t.Errorf("leaked leg %s was not destroyed", id)
		}
	}
	for _, id := range []string{running, parked} {
		if destroyed[id] {
			t.Errorf("live/parkable leg %s was destroyed — the reconcile/adoption passes own it", id)
		}
	}
}

func TestSweepRetiredVMLegsTmuxBackendNoop(t *testing.T) {
	pool := migratedPool(t)
	// tmux provider has no Destroyer: the sweep must return silently.
	sweepRetiredVMLegs(context.Background(), pool, sandboxtmux.Provider{})
}

func TestSweepRetiredVMLegsDestroyFailureKeepsGoing(t *testing.T) {
	pool := migratedPool(t)
	legs := []string{"leg-fail", "leg-ok"}
	prov := &fakeDestroyer{legs: legs, failOn: "leg-fail"}
	sweepRetiredVMLegs(context.Background(), pool, prov) // must not panic / abort on the failure
	if len(prov.destroyed) != 1 || prov.destroyed[0] != "leg-ok" {
		t.Fatalf("destroyed = %v, want [leg-ok] (a failed destroy never blocks the rest)", prov.destroyed)
	}
}

func TestKillLegFuncRoutesByHandleShape(t *testing.T) {
	prov := &fakeDestroyer{}
	kill := killLegFunc(prov)

	// Empty handle: nothing to do, no Destroy call.
	if err := kill("maquinista", ""); err != nil {
		t.Fatalf("empty handle: %v", err)
	}
	// VM instance id (the agents row's tmux_window for a firecracker leg is
	// the agent id, never "@N"): routed to Destroyer.Destroy.
	if err := kill("maquinista", "reviewer-t1-r16"); err != nil {
		t.Fatalf("VM leg: %v", err)
	}
	if len(prov.destroyed) != 1 || prov.destroyed[0] != "reviewer-t1-r16" {
		t.Fatalf("destroyed = %v, want the VM id torn down via Destroyer", prov.destroyed)
	}
	// A Destroyer-less backend with a VM-shaped handle: loud error, not a
	// silent no-op (that silence was the leak).
	if err := killLegFunc(sandboxtmux.Provider{})("maquinista", "reviewer-t1-r16"); err == nil {
		t.Fatal("backend without Destroyer must fail loud for a VM leg")
	}
}

// TestKillLegFuncWithCaptureRunsBeforeDestroy pins ADR-0032's transition
// hook ordering: the host-side transcript capture must complete before the
// pane/VM teardown, otherwise a pipeline retire can reap the mirror before
// the monitor sweep reads it.
func TestKillLegFuncWithCaptureRunsBeforeDestroy(t *testing.T) {
	prov := &fakeDestroyer{}
	captured := false
	kill := killLegFuncWithCapture(prov, func(session, windowID string) {
		if session != "maquinista" || windowID != "reviewer-t1-r16" {
			t.Fatalf("capture args = %q/%q", session, windowID)
		}
		if len(prov.destroyed) != 0 {
			t.Fatalf("capture ran after Destroy: %v", prov.destroyed)
		}
		captured = true
	})
	if err := kill("maquinista", "reviewer-t1-r16"); err != nil {
		t.Fatalf("kill: %v", err)
	}
	if !captured {
		t.Fatal("capture hook did not run")
	}
	if len(prov.destroyed) != 1 || prov.destroyed[0] != "reviewer-t1-r16" {
		t.Fatalf("destroyed = %v, want the VM id torn down", prov.destroyed)
	}
}

// TestTeardownAgentLegDestroysByIDWhenHandleEmpty pins the explicit-resume
// fix (MAQ-463): a Firecracker row whose handle was already cleared still
// owns its instance under the agent id, so teardown must Destroy(id) instead
// of letting reconcile Spawn bounce off "instance already running". A
// non-empty VM handle is torn down by that handle; tmux handles keep the
// tmux path.
func TestTeardownAgentLegDestroysByIDWhenHandleEmpty(t *testing.T) {
	prov := &fakeDestroyer{}
	if err := teardownAgentLeg(prov, "maquinista", "agent-coord", ""); err != nil {
		t.Fatalf("teardown empty handle: %v", err)
	}
	if len(prov.destroyed) != 1 || prov.destroyed[0] != "agent-coord" {
		t.Fatalf("destroyed = %v, want [agent-coord] (instance id == agent id)", prov.destroyed)
	}

	prov = &fakeDestroyer{}
	if err := teardownAgentLeg(prov, "maquinista", "agent-coord", "vm-leg-7"); err != nil {
		t.Fatalf("teardown VM handle: %v", err)
	}
	if len(prov.destroyed) != 2 || prov.destroyed[0] != "vm-leg-7" || prov.destroyed[1] != "agent-coord" {
		t.Fatalf("destroyed = %v, want [vm-leg-7, agent-coord]", prov.destroyed)
	}
}
