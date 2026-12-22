package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// ensureCoordinatorWorkspace seeds the persistent coordinator's workspace
// root from the daemon's default working directory (MAQ-448). Migration 064
// creates the coordinator with empty cwd/workspace_repo_root; the repo policy
// fails closed on an unresolvable root, which hard-blocked even the owner in
// the Coordinator topic.
//
// Idempotent and non-destructive: it only fills an empty root, never
// overwrites an operator-chosen one. The daemon calls it on every reconcile
// pass, so an existing deployment is repaired at startup without a manual
// UPDATE on the live row.
func ensureCoordinatorWorkspace(ctx context.Context, pool *pgxpool.Pool, defaultCWD string) error {
	if pool == nil || strings.TrimSpace(defaultCWD) == "" {
		return nil
	}

	var role, root string
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(role,''), COALESCE(workspace_repo_root,'')
		FROM agents WHERE id = 'coordinator'
	`).Scan(&role, &root)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("coordinator workspace lookup: %w", err)
	}
	if role != "user" || strings.TrimSpace(root) != "" {
		return nil
	}

	repoRoot := filepath.Clean(strings.TrimSpace(defaultCWD))
	if abs, aerr := filepath.Abs(repoRoot); aerr == nil {
		repoRoot = abs
	}
	// Prefer the git top-level: a daemon started from a subdirectory should
	// still root the coordinator at the project, not that subdirectory.
	if r, rerr := git.RepoRoot(repoRoot); rerr == nil {
		repoRoot = filepath.Clean(r)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("coordinator workspace seed: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// Keep the child workspace row and the denormalized agents columns in
	// lockstep. Only empty roots are touched.
	if _, err := tx.Exec(ctx, `
		UPDATE agent_workspaces
		SET repo_root = $1
		WHERE agent_id = 'coordinator'
		  AND COALESCE(repo_root,'') = ''
	`, repoRoot); err != nil {
		return fmt.Errorf("coordinator workspace seed: workspace row: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE agents
		SET workspace_repo_root = $1,
		    cwd = CASE WHEN COALESCE(cwd,'') = '' THEN $1 ELSE cwd END
		WHERE id = 'coordinator'
		  AND COALESCE(workspace_repo_root,'') = ''
	`, repoRoot); err != nil {
		return fmt.Errorf("coordinator workspace seed: agent row: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("coordinator workspace seed: commit: %w", err)
	}

	log.Printf("reconcile: seeded coordinator workspace root %s", repoRoot)
	return nil
}
