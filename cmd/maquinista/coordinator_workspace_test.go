package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// TestEnsureCoordinatorWorkspace covers MAQ-448's seed leg: migration 064
// leaves the coordinator's root empty, and the daemon fills it from its
// default cwd on reconcile. The fill is idempotent and never overwrites a
// root an operator already chose.
func TestEnsureCoordinatorWorkspace(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	var root, cwd string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(workspace_repo_root,''), COALESCE(cwd,'')
		FROM agents WHERE id='coordinator'
	`).Scan(&root, &cwd); err != nil {
		t.Fatalf("coordinator lookup: %v", err)
	}
	if root != "" || cwd != "" {
		t.Fatalf("seeded coordinator root/cwd = %q/%q, want empty", root, cwd)
	}

	first := t.TempDir()
	if err := ensureCoordinatorWorkspace(ctx, pool, first); err != nil {
		t.Fatalf("ensureCoordinatorWorkspace: %v", err)
	}
	want, _ := filepath.Abs(first)
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(workspace_repo_root,''), COALESCE(cwd,'')
		FROM agents WHERE id='coordinator'
	`).Scan(&root, &cwd); err != nil {
		t.Fatalf("coordinator lookup after seed: %v", err)
	}
	if root != want || cwd != want {
		t.Fatalf("coordinator root/cwd = %q/%q, want %q/%q", root, cwd, want, want)
	}

	var wsRoot string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(repo_root,'') FROM agent_workspaces WHERE id='coordinator@default'
	`).Scan(&wsRoot); err != nil {
		t.Fatalf("workspace row lookup: %v", err)
	}
	if wsRoot != want {
		t.Fatalf("workspace repo_root = %q, want %q", wsRoot, want)
	}

	// A later pass with a different cwd must not rewrite the chosen root.
	if err := ensureCoordinatorWorkspace(ctx, pool, t.TempDir()); err != nil {
		t.Fatalf("second ensureCoordinatorWorkspace: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(workspace_repo_root,'') FROM agents WHERE id='coordinator'
	`).Scan(&root); err != nil {
		t.Fatalf("coordinator lookup after second seed: %v", err)
	}
	if root != want {
		t.Fatalf("second pass overwrote root: got %q, want %q", root, want)
	}
}
