// migration_071_respawn_guard_test.go — MAQ-463 upgrade path. Migration 064
// used to seed the coordinator stopped; 071 claims that non-user-stopped row
// back into the explicit `provisioning` boot state while leaving a
// deliberately stopped coordinator (stop_requested=TRUE) parked.
package db

import (
	"context"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration071HealsSeededCoordinatorOnly(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()
	sql, err := migrationsFS.ReadFile("migrations/071_agent_respawn_guard.sql")
	if err != nil {
		t.Fatalf("read migration 071: %v", err)
	}

	// An upgraded deployment can carry the old 064 seed: stopped with no
	// operator stop request. Re-running 071 must hand it to reconcile.
	if _, err := pool.Exec(ctx, `
		UPDATE agents SET status='stopped', stop_requested=FALSE WHERE id='coordinator'
	`); err != nil {
		t.Fatalf("seed old stopped coordinator: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("re-apply migration 071: %v", err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='coordinator'`).Scan(&status); err != nil {
		t.Fatalf("read coordinator: %v", err)
	}
	if status != "provisioning" {
		t.Fatalf("coordinator status = %q, want provisioning", status)
	}

	// A genuine operator stop is user intent and must stay parked.
	if _, err := pool.Exec(ctx, `
		UPDATE agents SET status='stopped', stop_requested=TRUE WHERE id='coordinator'
	`); err != nil {
		t.Fatalf("seed user-stopped coordinator: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("re-apply migration 071 after user stop: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='coordinator'`).Scan(&status); err != nil {
		t.Fatalf("read stopped coordinator: %v", err)
	}
	if status != "stopped" {
		t.Fatalf("user-stopped coordinator status = %q, want stopped", status)
	}
}
