package db

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// seedParkedTask inserts a pending_approval task carrying the residue of its
// failed episode: a stale claim and the worktree/branch a requeue must
// preserve.
func seedParkedTask(t *testing.T, pool *pgxpool.Pool, taskID, claimedBy, worktree string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, claimed_by, worktree_path)
		VALUES ($1, 'task ' || $1::text, 'pending_approval', NULLIF($2, ''), NULLIF($3, ''))
	`, taskID, claimedBy, worktree); err != nil {
		t.Fatalf("seed task %s: %v", taskID, err)
	}
}

// TestRequeueTask_FromPendingApproval: the sanctioned park escape flips
// pending_approval → ready, preserves worktree/branch so the next round
// updates the same PR, releases the stale claim, and stamps the journal
// (MAQ-40).
func TestRequeueTask_FromPendingApproval(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	seedParkedTask(t, pool, "rq1", "reviewer-rq1-r2", "/tmp/wt-rq1")

	if err := RequeueTask(pool, "rq1", "otavio"); err != nil {
		t.Fatalf("RequeueTask: %v", err)
	}

	var status, worktree, claimedBy *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, worktree_path, claimed_by FROM tasks WHERE id='rq1'`).
		Scan(&status, &worktree, &claimedBy); err != nil {
		t.Fatal(err)
	}
	if status == nil || *status != "ready" {
		t.Errorf("status = %v, want ready", status)
	}
	if worktree == nil || *worktree != "/tmp/wt-rq1" {
		t.Errorf("worktree_path = %v, want preserved (/tmp/wt-rq1)", worktree)
	}
	if claimedBy != nil {
		t.Errorf("claimed_by = %v, want NULL (claim released)", *claimedBy)
	}

	var agentID, content string
	if err := pool.QueryRow(context.Background(), `
		SELECT agent_id, content FROM task_context
		WHERE task_id='rq1' AND kind='observation'
		ORDER BY id DESC LIMIT 1
	`).Scan(&agentID, &content); err != nil {
		t.Fatalf("requeue journal row: %v", err)
	}
	if agentID != "otavio" {
		t.Errorf("journal agent_id = %q, want otavio (who)", agentID)
	}
	if !strings.Contains(content, "requeued to ready by otavio") {
		t.Errorf("journal content = %q, want it to name the requeue", content)
	}
}

// TestRequeueTask_RejectsOtherStatuses: requeue only undoes the park —
// every other status is an error, exactly like ApproveTask/RejectTask.
func TestRequeueTask_RejectsOtherStatuses(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	for _, status := range []string{"ready", "claimed", "review", "ready_to_merge", "done", "failed"} {
		taskID := "rq-" + status
		seedParkedTask(t, pool, taskID, "", "")
		if _, err := pool.Exec(context.Background(),
			`UPDATE tasks SET status=$1 WHERE id=$2`, status, taskID); err != nil {
			t.Fatalf("seed status %s: %v", status, err)
		}
		if err := RequeueTask(pool, taskID, "cli"); err == nil {
			t.Errorf("status %s: RequeueTask succeeded, want error", status)
		}
	}
}

// TestRequeueTaskProvisioned: the recovery transition records the worktree in
// the SAME update that flips the task, so no observer can see ready + a NULL
// worktree (the state the old "requeue after fixing the registry" advice
// produced, which the scheduler parked again).
func TestRequeueTaskProvisioned(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	seedParkedTask(t, pool, "rqp1", "refused-claim", "")

	if err := RequeueTaskProvisioned(pool, "rqp1", "otavio", "/tmp/wt-rqp1", "requeued with worktree"); err != nil {
		t.Fatalf("RequeueTaskProvisioned: %v", err)
	}
	var status, worktree, claimedBy *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, worktree_path, claimed_by FROM tasks WHERE id='rqp1'`,
	).Scan(&status, &worktree, &claimedBy); err != nil {
		t.Fatal(err)
	}
	if status == nil || *status != "ready" {
		t.Errorf("status = %v, want ready", status)
	}
	if worktree == nil || *worktree != "/tmp/wt-rqp1" {
		t.Errorf("worktree = %v, want /tmp/wt-rqp1", worktree)
	}
	if claimedBy != nil {
		t.Errorf("claimed_by = %q, want NULL", *claimedBy)
	}
	var note string
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(content,' '),'') FROM task_context WHERE task_id='rqp1'`,
	).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "requeued with worktree") {
		t.Errorf("journal = %q, want the recovery note", note)
	}
}

// The guard: a park that already owns a worktree must not be overwritten by
// this verb (the plain requeue is the right door), and a terminal task must
// not move at all.
func TestRequeueTaskProvisioned_Guards(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	seedParkedTask(t, pool, "rqp2", "", "/tmp/wt-existing")

	err := RequeueTaskProvisioned(pool, "rqp2", "otavio", "/tmp/wt-new", "note")
	if err == nil {
		t.Fatal("expected refusal for a task that already has a worktree")
	}
	var status, worktree *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, worktree_path FROM tasks WHERE id='rqp2'`).Scan(&status, &worktree); err != nil {
		t.Fatal(err)
	}
	if status == nil || *status != "pending_approval" {
		t.Errorf("status = %v, want it still parked", status)
	}
	if worktree == nil || *worktree != "/tmp/wt-existing" {
		t.Errorf("worktree = %v, want the existing one untouched", worktree)
	}
	if err := RequeueTaskProvisioned(pool, "rqp2", "otavio", "", "note"); err == nil {
		t.Error("expected refusal for an empty worktree path")
	}
}

// An empty worktree_path is as unspawnable as NULL (the scheduler checks
// both), so the recovery transition must accept and repair it too.
func TestRequeueTaskProvisioned_EmptyWorktreeIsRecoverable(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('rqp3', 'task rqp3', 'pending_approval', '')
	`); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	if err := RequeueTaskProvisioned(pool, "rqp3", "otavio", "/tmp/wt-rqp3", "requeued with worktree"); err != nil {
		t.Fatalf("RequeueTaskProvisioned: %v", err)
	}
	var status, worktree *string
	if err := pool.QueryRow(context.Background(),
		`SELECT status, worktree_path FROM tasks WHERE id='rqp3'`,
	).Scan(&status, &worktree); err != nil {
		t.Fatal(err)
	}
	if status == nil || *status != "ready" {
		t.Errorf("status = %v, want ready", status)
	}
	if worktree == nil || *worktree != "/tmp/wt-rqp3" {
		t.Errorf("worktree = %v, want /tmp/wt-rqp3", worktree)
	}
}

// TestRequeueTask_ApproveFieldsUntouched: requeue is not an approval — it
// must not stamp approved_by (that would misreport who the human release
// authority was; only the approve verb does that).
func TestRequeueTask_ApproveFieldsUntouched(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	seedParkedTask(t, pool, "rq2", "", "")

	if err := RequeueTask(pool, "rq2", "cli"); err != nil {
		t.Fatalf("RequeueTask: %v", err)
	}
	var approvedBy *string
	if err := pool.QueryRow(context.Background(),
		`SELECT approved_by FROM tasks WHERE id='rq2'`).Scan(&approvedBy); err != nil {
		t.Fatal(err)
	}
	if approvedBy != nil {
		t.Errorf("approved_by = %q, want NULL (requeue is not an approval)", *approvedBy)
	}
}
