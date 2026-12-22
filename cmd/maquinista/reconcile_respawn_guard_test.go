// reconcile_respawn_guard_test.go — MAQ-463: stopped rows are never revived
// by a reconcile tick, and a row that should boot trips the consecutive
// failure breaker after five attempts instead of churning forever.
package main

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

type maq463FakeInstance struct{ id string }

func (i *maq463FakeInstance) ID() string                          { return i.id }
func (i *maq463FakeInstance) SendKeys(string) error               { return nil }
func (i *maq463FakeInstance) SendKeysWithDelay(string, int) error { return nil }
func (i *maq463FakeInstance) CapturePane(bool) (string, error)    { return "", nil }
func (i *maq463FakeInstance) Kill() error                         { return nil }
func (i *maq463FakeInstance) Alive() bool                         { return true }

type maq463FakeProvider struct {
	fail     bool
	attempts map[string]int
}

func (f *maq463FakeProvider) Backend() string            { return "firecracker" }
func (f *maq463FakeProvider) EnsureSession(string) error { return nil }
func (f *maq463FakeProvider) Spawn(_, id, _, _ string, _ map[string]string) (sandbox.Instance, error) {
	if f.attempts == nil {
		f.attempts = map[string]int{}
	}
	f.attempts[id]++
	if f.fail {
		return nil, errors.New("fork/exec /bin/sh: no such file or directory")
	}
	return &maq463FakeInstance{id: id}, nil
}
func (f *maq463FakeProvider) Attach(string, string) (sandbox.Instance, error) { return nil, nil }

func maq463Config(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		TmuxSessionName: "maquinista",
		MaquinistaDir:   t.TempDir(),
		DefaultRunner:   "pi",
		SandboxBackend:  "firecracker",
	}
}

// parkMAQ463Coordinator removes the seeded coordinator from the reconcile
// selection so each breaker/stopped test observes only the row it seeds.
// Migration 064 intentionally seeds the coordinator as `provisioning` (the
// explicit boot state), so a test that wants a quiet reconcile must park it.
func parkMAQ463Coordinator(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		UPDATE agents SET status = 'stopped', stop_requested = FALSE
		WHERE id = 'coordinator'
	`); err != nil {
		t.Fatalf("park coordinator: %v", err)
	}
}

func seedMAQ463Agent(t *testing.T, pool *pgxpool.Pool, id, status string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents
			(id, tmux_session, tmux_window, role, status, runner_type,
			 stop_requested, window_name, started_at, last_seen)
		VALUES ($1, 'maquinista', '', 'user', $2, 'pi', FALSE, $1, NOW(), NOW())
		ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, tmux_window = ''
	`, id, status); err != nil {
		t.Fatalf("seed agent %s: %v", id, err)
	}
}

func TestReconcileNeverRespawnsStoppedRows(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	parkMAQ463Coordinator(t, pool)
	seedMAQ463Agent(t, pool, "user-parked", "stopped")
	prov := &maq463FakeProvider{attempts: map[string]int{}}

	for tick := 0; tick < 4; tick++ {
		if _, err := reconcileAgentPanes(context.Background(), maq463Config(t), pool, nil, t.TempDir(), prov); err != nil {
			t.Fatalf("reconcile tick %d: %v", tick, err)
		}
	}
	if got := prov.attempts["user-parked"]; got != 0 {
		t.Fatalf("stopped row respawn attempts = %d, want 0", got)
	}
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM agents WHERE id='user-parked'`).Scan(&status); err != nil {
		t.Fatalf("read stopped row: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("stopped row status = %q, want stopped", status)
	}
}

func TestReconcileRespawnBreakerTripsAtFive(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	parkMAQ463Coordinator(t, pool)
	seedMAQ463Agent(t, pool, "broken-boot", "running")
	prov := &maq463FakeProvider{fail: true, attempts: map[string]int{}}

	for tick := 0; tick < 6; tick++ {
		if _, err := reconcileAgentPanes(context.Background(), maq463Config(t), pool, nil, t.TempDir(), prov); err != nil {
			t.Fatalf("reconcile tick %d: %v", tick, err)
		}
	}
	if got := prov.attempts["broken-boot"]; got != 5 {
		t.Fatalf("respawn attempts = %d, want exactly 5 (attempt 6 must not happen)", got)
	}
	var status string
	var failures int
	if err := pool.QueryRow(context.Background(), `
		SELECT status, respawn_failures FROM agents WHERE id='broken-boot'
	`).Scan(&status, &failures); err != nil {
		t.Fatalf("read broken row: %v", err)
	}
	if status != "dead" || failures != 5 {
		t.Fatalf("breaker state = (%s, %d), want (dead, 5)", status, failures)
	}
	var alerts int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM agent_outbox
		WHERE agent_id='pipeline'
		  AND content->>'text' LIKE '%Agent respawn breaker tripped%'
		  AND content->>'text' LIKE '%broken-boot%'
	`).Scan(&alerts); err != nil {
		t.Fatalf("count alerts: %v", err)
	}
	if alerts != 1 {
		t.Fatalf("breaker alerts = %d, want exactly 1", alerts)
	}
}
