package pipeline

// MAQ-445: the shared operator-action executor re-reads state, collapses
// bursts, journals actor/task/verb/result, and refuses stale button cards.

import (
	"context"
	"errors"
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

func TestOperatorActionStaleExpectedStatusIsRejected(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-stale", "pending_approval")
	ctx := context.Background()

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-stale", Verb: OperatorActionSnooze, Actor: "bob",
		Source: "telegram", ExpectedStatus: "failed",
	})
	if !errors.Is(err, ErrOperatorActionStale) {
		t.Fatalf("stale action error = %v, want ErrOperatorActionStale", err)
	}
	if res.Result != "stale" || res.Changed {
		t.Fatalf("stale result=%+v, want stale/un-changed", res)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM task_operator_actions WHERE task_id='oa-stale'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("stale action wrote %d decision rows, want 0", n)
	}

	// A status-only card with no episode identity is stale by construction:
	// it could be an old callback from an earlier episode with this status.
	res, err = ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-stale", Verb: OperatorActionSnooze, Actor: "bob",
		Source: "telegram", ExpectedStatus: "pending_approval",
	})
	if !errors.Is(err, ErrOperatorActionStale) {
		t.Fatalf("episode-less action error = %v, want ErrOperatorActionStale", err)
	}
	if res.Result != "stale" || res.Changed {
		t.Fatalf("episode-less result=%+v, want stale/un-changed", res)
	}
}

// TestOperatorActionSameStatusNewEpisodeIsStale is the round-4 regression:
// an old pending_approval card must not execute when the task cycles through
// another state and comes back to pending_approval.
func TestOperatorActionSameStatusNewEpisodeIsStale(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-episode", "pending_approval")
	ctx := context.Background()

	var s1 time.Time
	if err := pool.QueryRow(ctx, `SELECT status_since FROM tasks WHERE id='oa-episode'`).Scan(&s1); err != nil {
		t.Fatal(err)
	}
	req := OperatorActionRequest{
		TaskID: "oa-episode", Verb: OperatorActionSnooze, Actor: "frank", Source: "telegram",
		ExpectedStatus: "pending_approval", ExpectedStatusSince: &s1,
	}
	if res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, req); err != nil || !res.Changed {
		t.Fatalf("first episode snooze = (%+v, %v), want executed", res, err)
	}

	// pending_approval(S1) -> failed -> pending_approval(S2).
	execOK(t, pool, `UPDATE tasks SET status='failed' WHERE id='oa-episode'`)
	execOK(t, pool, `UPDATE tasks SET status='pending_approval' WHERE id='oa-episode'`)
	var s2 time.Time
	if err := pool.QueryRow(ctx, `SELECT status_since FROM tasks WHERE id='oa-episode'`).Scan(&s2); err != nil {
		t.Fatal(err)
	}
	if s2.Equal(s1) {
		t.Fatalf("status cycle did not create a new episode: %s", s2)
	}

	// Replaying the S1 card (by timestamp and by Telegram episode token) is an
	// explicit stale error, not a silent no-op and never a transition.
	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, req)
	if !errors.Is(err, ErrOperatorActionStale) || res.Result != "stale" || res.Changed {
		t.Fatalf("S1 timestamp replay = (%+v, %v), want stale refusal", res, err)
	}
	req.ExpectedStatusSince = nil
	req.ExpectedEpisode = operatorActionEpisodeToken(s1)
	res, err = ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, req)
	if !errors.Is(err, ErrOperatorActionStale) || res.Result != "stale" || res.Changed {
		t.Fatalf("S1 token replay = (%+v, %v), want stale refusal", res, err)
	}

	// The current episode's card still executes.
	req.ExpectedEpisode = operatorActionEpisodeToken(s2)
	res, err = ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, req)
	if err != nil || !res.Changed || res.Result != "executed" {
		t.Fatalf("S2 action = (%+v, %v), want executed", res, err)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*)::int FROM task_operator_actions WHERE task_id='oa-episode'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("decision rows=%d, want 2 (one per episode, stale replays wrote none)", n)
	}
}

func TestOperatorActionBurstProbeRunsWithExpectedEpisode(t *testing.T) {
	pool := seedOperatorActionTask(t, "oa-probe", "pending_approval")
	ctx := context.Background()
	var since time.Time
	if err := pool.QueryRow(ctx, `SELECT status_since FROM tasks WHERE id='oa-probe'`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	// A recent decision for this verb with a different key proves the probe
	// runs even when the caller names status + episode.
	execOK(t, pool, `
		INSERT INTO task_operator_actions (task_id, verb, actor, source, result, idempotency_key)
		VALUES ('oa-probe', 'snooze', 'prior', 'dashboard', 'executed', 'prior-key')
	`)

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-probe", Verb: OperatorActionSnooze, Actor: "gina", Source: "dashboard",
		ExpectedStatus: "pending_approval", ExpectedStatusSince: &since,
	})
	if err != nil {
		t.Fatalf("burst probe action: %v", err)
	}
	if res.Result != "duplicate" || res.Changed {
		t.Fatalf("burst probe result=%+v, want duplicate/no-op", res)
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
	var since time.Time
	if err := pool.QueryRow(ctx, `SELECT status_since FROM tasks WHERE id='oa-force'`).Scan(&since); err != nil {
		t.Fatal(err)
	}

	res, err := ExecuteOperatorAction(ctx, pool, OperatorActionDeps{}, OperatorActionRequest{
		TaskID: "oa-force", Verb: OperatorActionForceMerge, Actor: "erin",
		Source: "dashboard", Confirm: true, ExpectedStatus: "changes_requested", ExpectedStatusSince: &since,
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
