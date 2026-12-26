package db

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// seedClaimedTask inserts a claimed task (with optional pipeline metadata)
// and its claiming agent — the precondition MarkDone's WHERE guards on.
func seedClaimedTask(t *testing.T, pool *pgxpool.Pool, taskID, agentID, metadataJSON string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, claimed_by, metadata)
		VALUES ($1, $4, 'claimed', $2, $3::jsonb)
	`, taskID, agentID, metadataJSON, "task "+taskID); err != nil {
		t.Fatalf("seed task %s: %v", taskID, err)
	}
	// A real claim sets the agent's task_id (ClaimTask). MarkDone's release
	// clears it, so seed the same precondition here — otherwise the
	// last_task_id snapshot trigger has nothing to copy.
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, task_id, runner_type)
		VALUES ($1, 'sess', $1, 'working', 'implementor', $2, 'pi')
	`, agentID, taskID); err != nil {
		t.Fatalf("seed agent %s: %v", agentID, err)
	}
}

func taskStatus(t *testing.T, pool *pgxpool.Pool, taskID string) (status string, doneAt any, claimedBy any) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT status, done_at, claimed_by FROM tasks WHERE id = $1
	`, taskID).Scan(&status, &doneAt, &claimedBy)
	if err != nil {
		t.Fatalf("task row %s: %v", taskID, err)
	}
	return status, doneAt, claimedBy
}

// TestMarkDone_PipelineTaskGoesToReview pins the EX-03 done-path branch
// (ADR-0005): a pipeline task (metadata ticket_issue_id) completes into
// 'review', not 'done' — the review-dispatch loop takes over from there.
func TestMarkDone_PipelineTaskGoesToReview(t *testing.T) {
	pool := migratedPool(t)
	seedClaimedTask(t, pool, "pipe-1", "agent-1", `{"ticket_issue_id":"uuid-77"}`)

	if err := MarkDone(pool, "pipe-1", "agent-1", "did the thing"); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}

	status, doneAt, claimedBy := taskStatus(t, pool, "pipe-1")
	if status != "review" {
		t.Fatalf("pipeline task status = %q, want review", status)
	}
	if doneAt == nil {
		t.Fatal("done_at not stamped")
	}
	if claimedBy != nil {
		t.Fatalf("claimed_by = %v, want NULL", claimedBy)
	}

	// The result context row (dispatch's zero-author input) is present.
	var agentID string
	if err := pool.QueryRow(context.Background(), `
		SELECT agent_id FROM task_context
		WHERE task_id = 'pipe-1' AND kind = 'result'
		ORDER BY created_at DESC LIMIT 1
	`).Scan(&agentID); err != nil {
		t.Fatalf("result row: %v", err)
	}
	if agentID != "agent-1" {
		t.Fatalf("result author = %q, want agent-1", agentID)
	}

	// The release preserves the leg's task association for transcript
	// capture even though task_id itself is cleared.
	var lastTaskID string
	if err := pool.QueryRow(context.Background(), `
		SELECT COALESCE(last_task_id, '') FROM agents WHERE id = 'agent-1'
	`).Scan(&lastTaskID); err != nil {
		t.Fatalf("caller task association: %v", err)
	}
	if lastTaskID != "pipe-1" {
		t.Fatalf("last_task_id = %q, want pipe-1", lastTaskID)
	}
}

// TestMarkDone_RetiresStaleTaskAgents (MAQ-437): done is a terminal resolve
// door. The caller's own (unbound) row is released as before, and a stale
// non-dead row still bound to the task is retired so it cannot read as a live
// claim for the next round.
func TestMarkDone_RetiresStaleTaskAgents(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	seedClaimedTask(t, pool, "pipe-2", "agent-3", `{"ticket_issue_id":"uuid-78"}`)
	// The caller represents a row whose task association was already released;
	// uq_agents_task_live permits only one non-dead row bound to the task, so
	// unbind it before seeding the stale row that occupies that live slot.
	if _, err := pool.Exec(ctx, `
		UPDATE agents SET task_id = NULL WHERE id = 'agent-3'
	`); err != nil {
		t.Fatalf("unbind caller agent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, task_id, runner_type)
		VALUES ('stale-3', 'sess', 'stale-3', 'running', 'fixer', 'pipe-2', 'pi')
	`); err != nil {
		t.Fatalf("seed stale agent: %v", err)
	}

	if err := MarkDone(pool, "pipe-2", "agent-3", "did the thing"); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}

	var callerStatus, staleStatus string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM agents WHERE id='agent-3'`).Scan(&callerStatus); err != nil {
		t.Fatalf("caller row: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT status FROM agents WHERE id='stale-3'`).Scan(&staleStatus); err != nil {
		t.Fatalf("stale row: %v", err)
	}
	if callerStatus != "idle" {
		t.Errorf("caller status = %q, want idle", callerStatus)
	}
	if staleStatus != "dead" {
		t.Errorf("stale status = %q, want dead", staleStatus)
	}
	var live int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agents WHERE task_id='pipe-2' AND status <> 'dead'
	`).Scan(&live); err != nil {
		t.Fatalf("count live rows: %v", err)
	}
	if live != 0 {
		t.Errorf("%d non-dead row(s) left for the resolved task, want 0", live)
	}
}

// TestMarkDone_PlainTaskStillDone proves the branch is metadata-gated:
// non-pipeline tasks complete exactly as before (EX-03 regression guard).
func TestMarkDone_PlainTaskStillDone(t *testing.T) {
	pool := migratedPool(t)
	seedClaimedTask(t, pool, "plain-1", "agent-2", `{"other":"stuff"}`)

	if err := MarkDone(pool, "plain-1", "agent-2", "did the thing"); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}

	status, _, _ := taskStatus(t, pool, "plain-1")
	if status != "done" {
		t.Fatalf("plain task status = %q, want done", status)
	}
}
