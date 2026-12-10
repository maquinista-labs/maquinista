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
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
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
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, role, status, stop_requested, started_at, last_seen)
		VALUES ($1, 'maquinista', $1, 'reviewer', $2, $3, NOW(), NOW())
		ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, stop_requested = EXCLUDED.stop_requested
	`, id, status, stopRequested); err != nil {
		t.Fatalf("seed agent row %s: %v", id, err)
	}
}

func TestSweepRetiredVMLegs(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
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
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	// tmux provider has no Destroyer: the sweep must return silently.
	sweepRetiredVMLegs(context.Background(), pool, sandboxtmux.Provider{})
}

func TestSweepRetiredVMLegsDestroyFailureKeepsGoing(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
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
