package db

import (
	"context"
	"testing"
)

// TestReopenFailedTask_ResetsAttemptBudget: reopening a failed task gives it
// another full life. A task failed by the pane-completion route sits at
// attempt >= max_attempts; resetting only the spawn ladder would leave the
// next test failure to mark it failed again immediately (MAQ-445).
func TestReopenFailedTask_ResetsAttemptBudget(t *testing.T) {
	pool := migratedPool(t)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, worktree_path, attempt, max_attempts,
		                   spawn_failures, spawn_backoff_until)
		VALUES ('reopen1', 'task reopen1', 'failed', '/tmp/wt-reopen1', 3, 3, 2, NOW())
	`); err != nil {
		t.Fatalf("seed failed task: %v", err)
	}

	changed, err := ReopenFailedTask(pool, "reopen1", "otavio", "operator resolve")
	if err != nil {
		t.Fatalf("ReopenFailedTask: %v", err)
	}
	if !changed {
		t.Fatal("ReopenFailedTask reported no change, want reopened")
	}

	var status, worktree string
	var attempt, spawnFailures int
	var spawnBackoff *string
	if err := pool.QueryRow(context.Background(), `
		SELECT status, worktree_path, attempt, spawn_failures,
		       spawn_backoff_until::text
		FROM tasks WHERE id='reopen1'
	`).Scan(&status, &worktree, &attempt, &spawnFailures, &spawnBackoff); err != nil {
		t.Fatal(err)
	}
	if status != "ready" {
		t.Errorf("status = %q, want ready", status)
	}
	if attempt != 0 {
		t.Errorf("attempt = %d, want 0 (fresh dispatch budget)", attempt)
	}
	if spawnFailures != 0 {
		t.Errorf("spawn_failures = %d, want 0", spawnFailures)
	}
	if spawnBackoff != nil {
		t.Errorf("spawn_backoff_until = %v, want NULL", *spawnBackoff)
	}
	if worktree != "/tmp/wt-reopen1" {
		t.Errorf("worktree_path = %q, want the artifact preserved", worktree)
	}

	// The reopened task is claimable again despite having previously hit the cap.
	var claimed bool
	if err := pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM tasks WHERE id='reopen1' AND attempt < max_attempts
		)
	`).Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if !claimed {
		t.Error("reopened task still has no dispatch budget (attempt >= max_attempts)")
	}
}

// TestReopenFailedTask_OnlyFailed: the guard keeps stale quick actions from
// moving a task that already advanced past failed.
func TestReopenFailedTask_OnlyFailed(t *testing.T) {
	pool := migratedPool(t)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, attempt)
		VALUES ('reopen2', 'task reopen2', 'ready', 2)
	`); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	changed, err := ReopenFailedTask(pool, "reopen2", "otavio", "operator resolve")
	if err != nil {
		t.Fatalf("ReopenFailedTask: %v", err)
	}
	if changed {
		t.Fatal("ReopenFailedTask changed a non-failed task")
	}
	var attempt int
	if err := pool.QueryRow(context.Background(),
		`SELECT attempt FROM tasks WHERE id='reopen2'`).Scan(&attempt); err != nil {
		t.Fatal(err)
	}
	if attempt != 2 {
		t.Errorf("attempt = %d, want 2 (no-op must not reset anything)", attempt)
	}
}

// TestReopenFailedTask_ClearsInfraClassification (MAQ-466 review r3): a
// reopen starts an ordinary life. Keeping stop_reason=infra would make a
// later ordinary failure look like an infrastructure stop to the Backlog
// derivation and the one-shot infra recovery.
func TestReopenFailedTask_ClearsInfraClassification(t *testing.T) {
	pool := migratedPool(t)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, metadata)
		VALUES ('reopen3', 'task reopen3', 'failed',
		        '{"stop_reason":"infra","infra_cause":"egress_loss","keep":"yes"}')
	`); err != nil {
		t.Fatalf("seed failed task: %v", err)
	}

	changed, err := ReopenFailedTask(pool, "reopen3", "otavio", "operator resolve")
	if err != nil {
		t.Fatalf("ReopenFailedTask: %v", err)
	}
	if !changed {
		t.Fatal("ReopenFailedTask reported no change, want reopened")
	}
	var stopReason, infraCause, keep *string
	if err := pool.QueryRow(context.Background(), `
		SELECT metadata->>'stop_reason', metadata->>'infra_cause', metadata->>'keep'
		FROM tasks WHERE id='reopen3'
	`).Scan(&stopReason, &infraCause, &keep); err != nil {
		t.Fatal(err)
	}
	if stopReason != nil || infraCause != nil {
		t.Errorf("infra classification survived reopen: stop_reason=%v infra_cause=%v", stopReason, infraCause)
	}
	if keep == nil || *keep != "yes" {
		t.Errorf("unrelated metadata was dropped: keep=%v", keep)
	}
}
