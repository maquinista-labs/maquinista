package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestAdmissionInflight_EngineStatuses pins G8/MAQ-483: inflight is a DB fact
// over the engine's active statuses. pending_approval is parked (no leg) and
// done/failed are terminal, so none of those inflate admission.
func TestAdmissionInflight_EngineStatuses(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	for _, row := range []struct {
		id, status string
		mapped     bool
	}{
		{"inf-ready", "ready", true},
		{"inf-claimed", "claimed", true},
		{"inf-review", "review", true},
		{"inf-changes", "changes_requested", true},
		{"inf-merge", "ready_to_merge", true},
		{"inf-parked", "pending_approval", false},
		{"inf-done", "done", false},
		{"inf-failed", "failed", false},
	} {
		execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ($1, $2, $3)`, row.id, row.id, row.status)
		if row.mapped {
			execOK(t, pool, `
				INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
				VALUES ($1, $2, 'team-maq', $3)`, row.id, row.id, row.id)
		}
	}

	got, err := admissionInflight(ctx, pool)
	if err != nil {
		t.Fatalf("admissionInflight: %v", err)
	}
	if got != 5 {
		t.Fatalf("admissionInflight = %d, want 5 (ready/claimed/review/changes_requested/ready_to_merge)", got)
	}
	// The board comparison covers the same ticket-mapped population as the
	// board snapshot, including ready (which derives to In Progress).
	got, err = boardInflightDB(ctx, pool, "team-maq")
	if err != nil {
		t.Fatalf("boardInflightDB: %v", err)
	}
	if got != 5 {
		t.Fatalf("boardInflightDB = %d, want 5 (ready/claimed/review/changes_requested/ready_to_merge)", got)
	}

	// An unmapped engine task has no board card and must not be counted as
	// divergence against the board snapshot.
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('inf-untracked', 'untracked', 'claimed')`)
	got, err = boardInflightDB(ctx, pool, "team-maq")
	if err != nil {
		t.Fatalf("boardInflightDB with untracked task: %v", err)
	}
	if got != 5 {
		t.Fatalf("boardInflightDB = %d after untracked claimed task, want 5", got)
	}
}

// TestAdmissionInflight_LiveLegsNotDoubleSubtracted: a task whose leg is
// already live is included in engineFreeSlots' live count. Counting it again
// as inflight would under-admit by one slot per active task.
func TestAdmissionInflight_LiveLegsNotDoubleSubtracted(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	for _, row := range []struct{ id, status string }{
		{"inf-live-claimed", "claimed"},
		{"inf-live-review", "review"},
		{"inf-queued-claimed", "claimed"},
		{"inf-queued-review", "review"},
	} {
		execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ($1, $2, $3)`, row.id, row.id, row.status)
	}
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status)
		VALUES ('agent-live-claimed', 's', 'w1', 'inf-live-claimed', 'working')`)
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status)
		VALUES ('agent-live-review', 's', 'w2', 'inf-live-review', 'running')`)

	got, err := admissionInflight(ctx, pool)
	if err != nil {
		t.Fatalf("admissionInflight: %v", err)
	}
	if got != 2 {
		t.Fatalf("admissionInflight = %d, want 2 (claimed/review queued without a live leg)", got)
	}
}

// TestBoardReconciler_MovesGhostAndMergedCards: a ghost In Progress card with
// no task row is parked in Backlog; a done task whose card is still open is
// moved to Done. Every move is state-only.
func TestBoardReconciler_MovesGhostAndMergedCards(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	ghost := OperatorIssue{Issue: seedIssue(90), State: ColInProgress.String()}
	merged := OperatorIssue{Issue: seedIssue(91), State: ColReadyToMerge.String()}
	healthy := OperatorIssue{Issue: seedIssue(92), State: ColInProgress.String()}

	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('merge-tsk', 'merged', 'done')`)
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('live-tsk', 'live', 'claimed')`)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ($1, $2, 'team-maq', 'merge-tsk')`, merged.ID, merged.Key)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ($1, $2, 'team-maq', 'live-tsk')`, healthy.ID, healthy.Key)

	fake := &fakeTickets{
		cols:  fullCols(),
		board: []OperatorIssue{ghost, merged, healthy},
	}
	res, err := ReconcileBoardOnce(ctx, pool, fake, "team-maq", time.Now())
	if err != nil {
		t.Fatalf("ReconcileBoardOnce: %v", err)
	}
	if res.GhostInProgress != 1 || res.MergedStuckOpen != 1 {
		t.Fatalf("findings = ghosts:%d merged:%d, want 1/1", res.GhostInProgress, res.MergedStuckOpen)
	}
	if res.GhostsMoved != 1 || res.MergedMoved != 1 || res.MoveFailures != 0 {
		t.Fatalf("moves = ghosts:%d merged:%d failures:%d, want 1/1/0", res.GhostsMoved, res.MergedMoved, res.MoveFailures)
	}

	got := map[string]string{}
	for _, u := range fake.updates {
		got[u.issueID] = u.columnID
	}
	if got[ghost.ID] != "s-b" {
		t.Errorf("ghost %s moved to %q, want Backlog (s-b)", ghost.ID, got[ghost.ID])
	}
	if got[merged.ID] != "s-d" {
		t.Errorf("merged %s moved to %q, want Done (s-d)", merged.ID, got[merged.ID])
	}
	if _, touched := got[healthy.ID]; touched {
		t.Error("healthy In Progress card was moved; the reconciler must leave live tasks alone")
	}

	// The pass is announced (never silent) and the evidence lands on the
	// heartbeat + the 24h metric table.
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "Board reconciler") {
		t.Fatalf("notes = %v, want one board reconciler announcement", notes)
	}
	var ghostCount int
	var ghost24h int64
	if err := pool.QueryRow(ctx, `
		SELECT board_ghost_count, board_ghost_24h FROM bridge_heartbeat WHERE id = 1`).
		Scan(&ghostCount, &ghost24h); err != nil {
		t.Fatalf("heartbeat metric: %v", err)
	}
	if ghostCount != 1 || ghost24h != 1 {
		t.Fatalf("heartbeat ghosts = (%d,%d), want (1,1)", ghostCount, ghost24h)
	}
	g24, m24, err := BoardGhostCount24h(ctx, pool, time.Now())
	if err != nil || g24 != 1 || m24 != 1 {
		t.Fatalf("BoardGhostCount24h = (%d,%d) err=%v, want (1,1)", g24, m24, err)
	}
}

// TestBoardReconciler_DivergenceEpisode: a persistent DB-vs-board mismatch
// keeps its original episode anchor across passes; a clean pass clears it.
func TestBoardReconciler_DivergenceEpisode(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// A mapped ready task whose card is In Progress is the normal shape:
	// DerivedStateFor maps ready to In Progress, so both sides count it and
	// there is no false divergence.
	iss := OperatorIssue{Issue: seedIssue(93), State: ColInProgress.String()}
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('ready-tsk', 'queued', 'ready')`)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ($1, $2, 'team-maq', 'ready-tsk')`, iss.ID, iss.Key)

	fake := &fakeTickets{cols: fullCols(), board: []OperatorIssue{iss}}
	now := time.Now()
	res, err := ReconcileBoardOnce(ctx, pool, fake, "team-maq", now)
	if err != nil {
		t.Fatalf("ready pass: %v", err)
	}
	if res.Divergence != 0 || res.DivergenceSince != nil {
		t.Fatalf("ready pass = divergence:%d since:%v, want 0/nil", res.Divergence, res.DivergenceSince)
	}

	// A parked task whose card stayed In Progress is a genuine contradiction:
	// the board reports an active card but the mapped DB task is not board
	// inflight. It is not a ghost, so the pass records it without moving it.
	execOK(t, pool, `UPDATE tasks SET status = 'pending_approval' WHERE id = 'ready-tsk'`)
	res, err = ReconcileBoardOnce(ctx, pool, fake, "team-maq", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("divergent pass: %v", err)
	}
	if res.Divergence != 1 || res.DivergenceSince == nil {
		t.Fatalf("divergence = %d since=%v, want 1/now", res.Divergence, res.DivergenceSince)
	}
	anchored := *res.DivergenceSince

	// Age the anchor, then run again: the episode is preserved, not reset.
	execOK(t, pool, `UPDATE bridge_heartbeat SET inflight_divergence_since = NOW() - INTERVAL '10 minutes' WHERE id = 1`)
	res, err = ReconcileBoardOnce(ctx, pool, fake, "team-maq", now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("second divergent pass: %v", err)
	}
	if res.DivergenceSince == nil || !res.DivergenceSince.Before(anchored) {
		t.Fatalf("divergence anchor reset: got %v, want older than %v", res.DivergenceSince, anchored)
	}

	// A clean board (task status matches the card lane) clears the anchor.
	execOK(t, pool, `UPDATE tasks SET status = 'claimed' WHERE id = 'ready-tsk'`)
	res, err = ReconcileBoardOnce(ctx, pool, fake, "team-maq", now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("clean pass: %v", err)
	}
	if res.Divergence != 0 || res.DivergenceSince != nil {
		t.Fatalf("clean pass = divergence:%d since:%v, want 0/nil", res.Divergence, res.DivergenceSince)
	}
}

// TestDeployInflightFallback_WindowOnly: MAX(db, board) is available only in
// the short deploy-transition window after process start.
func TestDeployInflightFallback_WindowOnly(t *testing.T) {
	ctx := context.Background()

	fake := &fakeTickets{board: []OperatorIssue{
		{Issue: seedIssue(94), State: ColInProgress.String()},
		{Issue: seedIssue(95), State: ColInReview.String()},
	}}
	now := time.Now()
	got, used := deployInflightFallback(ctx, fake, "team-maq", 0, 10*time.Minute, now.Add(-time.Minute), now)
	if !used || got != 2 {
		t.Fatalf("fallback = (%d,%v), want MAX(0,2)=2 used", got, used)
	}

	got, used = deployInflightFallback(ctx, fake, "team-maq", 0, 10*time.Minute, now.Add(-time.Hour), now)
	if used || got != 0 {
		t.Fatalf("fallback after window = (%d,%v), want db 0 untouched", got, used)
	}
}
