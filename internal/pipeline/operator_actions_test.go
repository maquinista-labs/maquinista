package pipeline

// MAQ-445: the shared operator-action executor re-reads state, collapses
// bursts, journals actor/task/verb/result, and refuses stale button cards.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func seedOperatorActionTask(t *testing.T, taskID, status string) *pgxpool.Pool {
	t.Helper()
	pool := testPool(t)
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status)
		VALUES ($1, $2, $3)
	`, taskID, "task "+taskID, status)
	return pool
}

func TestOperatorActionApproveAndBurstCollapse(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-approve", "pending_approval")
	ctx := context.Background()
	req := OperatorActionRequest{TaskID: "oa-approve", Verb: OperatorActionApprove, Actor: "alice", Source: "telegram"}

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, req)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if !res.Changed || res.Result != "executed" || taskCol(t, pool, "oa-approve", "status") != "ready_to_merge" {
		t.Fatalf("approve result=%+v status=%s", res, taskCol(t, pool, "oa-approve", "status"))
	}

	// A second tap immediately after is the same burst: it must not act on
	// the new ready_to_merge state.
	res, err = ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, req)
	if err != nil {
		t.Fatalf("burst: %v", err)
	}
	if res.Result != "duplicate" || res.Changed {
		t.Fatalf("burst result=%+v, want duplicate/no-op", res)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM task_operator_actions WHERE task_id='oa-approve' AND verb='approve'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("decision rows=%d, want 1", n)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*)::int FROM task_context
		WHERE task_id='oa-approve' AND kind='observation' AND content LIKE 'operator action approve%'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("observation rows=%d, want 1", n)
	}
}

func TestOperatorActionStaleExpectedStatusIsNoOp(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-stale", "pending_approval")
	ctx := context.Background()

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-stale", Verb: OperatorActionSnooze, Actor: "bob",
		Source: "telegram", ExpectedStatus: "failed",
	})
	if err != nil {
		t.Fatalf("stale action: %v", err)
	}
	if res.Result != "noop" || res.Changed {
		t.Fatalf("stale result=%+v, want noop", res)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM task_operator_actions WHERE task_id='oa-stale'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("stale action wrote %d decision rows, want 0", n)
	}
}

func TestOperatorActionSnoozeFixed24h(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-snooze", "changes_requested")
	ctx := context.Background()

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-snooze", Verb: OperatorActionSnooze, Actor: "carol", Source: "dashboard",
	})
	if err != nil {
		t.Fatalf("snooze: %v", err)
	}
	if !res.Changed || res.Result != "executed" {
		t.Fatalf("snooze result=%+v", res)
	}
	var until time.Time
	if err := pool.QueryRow(ctx, `SELECT operator_snoozed_until FROM tasks WHERE id='oa-snooze'`).Scan(&until); err != nil {
		t.Fatal(err)
	}
	d := time.Until(until)
	if d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("snooze remaining=%s, want ~24h", d)
	}

	// The deferral belongs to this parked episode, not the task. A status
	// change must clear it so the next decision is not silently hidden.
	execOK(t, pool, `UPDATE tasks SET status='pending_approval' WHERE id='oa-snooze'`)
	var cleared *time.Time
	if err := pool.QueryRow(ctx, `SELECT operator_snoozed_until FROM tasks WHERE id='oa-snooze'`).Scan(&cleared); err != nil {
		t.Fatal(err)
	}
	if cleared != nil {
		t.Fatalf("operator_snoozed_until = %v after transition, want NULL", cleared)
	}
}

func TestOperatorActionInvestigateAsksOwner(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-investigate", "failed")
	ctx := context.Background()
	execOK(t, pool, `INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('owner-1','s','w')`)
	execOK(t, pool, `UPDATE tasks SET owner_agent_id='owner-1' WHERE id='oa-investigate'`)

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-investigate", Verb: OperatorActionInvestigate, Actor: "dave", Source: "dashboard",
	})
	if err != nil {
		t.Fatalf("investigate: %v", err)
	}
	if res.Result != "executed" {
		t.Fatalf("investigate result=%+v", res)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)::int FROM agent_inbox
		WHERE agent_id='owner-1' AND origin_channel='task'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("owner inbox rows=%d, want 1", n)
	}
}

func TestOperatorActionForceMergeReportsPostTransitionStatus(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-force", "changes_requested")
	ctx := context.Background()

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-force", Verb: OperatorActionForceMerge, Actor: "erin",
		Source: "dashboard", Confirm: true, ExpectedStatus: "changes_requested",
	})
	if err != nil {
		t.Fatalf("force merge: %v", err)
	}
	if !res.Changed || res.Result != "executed" {
		t.Fatalf("force merge result=%+v, want executed/changed", res)
	}
	if got := taskCol(t, pool, "oa-force", "status"); got != "ready_to_merge" {
		t.Fatalf("task status=%q, want ready_to_merge", got)
	}
	if !strings.Contains(res.Message, "task is now ready_to_merge") {
		t.Fatalf("message=%q, want post-transition ready_to_merge", res.Message)
	}
}
