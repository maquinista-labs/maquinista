// MAQ-466: a failed implementor infra stop must not strand its card. The
// recovery pass re-arms the task once and checkpoints the infra retry ledger.

package pipeline

import (
	"context"
	"testing"
	"time"
)

func TestRecoverInfraFailedPass_ReopensImplementorOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "ir", "uuid-ir", "/tmp/wt-ir")
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    attempt = 0,
		    spawn_failures = 2,
		    metadata = '{"stop_reason":"infra","infra_cause":"egress_loss"}'
		WHERE id = 'ir'
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('ir', 'observation',
		        'watchdog: implementor — egress loss: prior retired leg',
		        $1)
	`, CauseEgressLoss)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('ir', 'verdict',
		        'watchdog: implementor — egress loss: repeated connection errors; 5 infra re-drive(s) already spent (cap 5), stopping as infrastructure failure — no VERDICT landed',
		        $1)
	`, CauseEgressLoss)

	if err := recoverInfraFailedPass(ctx, pool); err != nil {
		t.Fatalf("recoverInfraFailedPass: %v", err)
	}
	if got := taskCol(t, pool, "ir", "status"); got != "ready" {
		t.Fatalf("status after recovery = %q, want ready", got)
	}
	var stopReason, marker *string
	if err := pool.QueryRow(ctx, `
		SELECT metadata->>'stop_reason', metadata->>'`+infraRecoveredMarker+`'
		FROM tasks WHERE id = 'ir'
	`).Scan(&stopReason, &marker); err != nil {
		t.Fatal(err)
	}
	if stopReason != nil {
		t.Fatalf("metadata stop_reason after recovery = %q, want removed", *stopReason)
	}
	if marker == nil {
		t.Fatal("infra recovery marker missing")
	}
	if n := count(t, pool, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id = 'ir' AND kind = 'observation' AND cause = $1
	`, CauseInfraRecovery); n != 1 {
		t.Fatalf("infra recovery checkpoints = %d, want 1", n)
	}

	// The old episode's retries no longer count against the fresh life.
	spent, err := CountInfraErrorRetries(ctx, pool, "ir", "watchdog: implementor")
	if err != nil {
		t.Fatal(err)
	}
	if spent != 0 {
		t.Fatalf("infra retries after recovery = %d, want 0 (checkpoint)", spent)
	}

	// One-shot: a later failed state is not reopened again by this belt.
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    metadata = metadata || '{"stop_reason":"infra"}'::jsonb
		WHERE id = 'ir'
	`)
	if err := recoverInfraFailedPass(ctx, pool); err != nil {
		t.Fatalf("recoverInfraFailedPass second: %v", err)
	}
	if got := taskCol(t, pool, "ir", "status"); got != "failed" {
		t.Fatalf("status after second recovery pass = %q, want failed (one-shot)", got)
	}
}

func TestRecoverInfraFailedPass_LeavesReviewerStopAlone(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "irr", "uuid-irr", "/tmp/wt-irr")
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    metadata = '{"stop_reason":"infra","infra_cause":"first_token_stall"}'
		WHERE id = 'irr'
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('irr', 'verdict',
		        'watchdog: reviewer frozen (round 1) — stopped as an infrastructure failure — no VERDICT landed',
		        $1)
	`, CauseFirstTokenStall)

	if err := recoverInfraFailedPass(ctx, pool); err != nil {
		t.Fatalf("recoverInfraFailedPass: %v", err)
	}
	if got := taskCol(t, pool, "irr", "status"); got != "failed" {
		t.Fatalf("reviewer infra stop status = %q, want failed (handled by its own arm)", got)
	}
}

// TestRecoverInfraFailedPass_StallBudgetFresh (MAQ-466 review): a failed
// implementor FIRST-TOKEN-STALL stop is also an infra stop the recovery
// re-arms, so the fresh leg must get a fresh stall (and respawn) budget.
// The checkpoint has to reset CountStallRetries/CountFreezeRetires too, not
// just the egress counters.
func TestRecoverInfraFailedPass_StallBudgetFresh(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "irs", "uuid-irs", "/tmp/wt-irs")
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    metadata = '{"stop_reason":"infra","infra_cause":"first_token_stall"}'
		WHERE id = 'irs'
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause, created_at)
		SELECT 'irs', 'observation',
		       'watchdog: implementor prior stall retry', $1,
		       NOW() - interval '3 minutes'
		FROM generate_series(1, 3)
	`, CauseFirstTokenStall)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause, created_at)
		VALUES ('irs', 'observation',
		        'watchdog: implementor prior true-freeze retry', $1,
		        NOW() - interval '3 minutes')
	`, CauseTrueFreeze)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause, created_at)
		VALUES ('irs', 'verdict',
		        'watchdog: implementor — first_token_stall retries already spent (cap 3), stopping as infrastructure failure — no VERDICT landed',
		        $1, NOW() - interval '2 minutes')
	`, CauseFirstTokenStall)

	if n, err := CountStallRetries(ctx, pool, "irs", "watchdog: implementor"); err != nil || n != 3 {
		t.Fatalf("pre-recovery stall retries = %d (err %v), want 3", n, err)
	}
	if err := recoverInfraFailedPass(ctx, pool); err != nil {
		t.Fatalf("recoverInfraFailedPass: %v", err)
	}
	if got := taskCol(t, pool, "irs", "status"); got != "ready" {
		t.Fatalf("status after stall recovery = %q, want ready", got)
	}
	if n, err := CountStallRetries(ctx, pool, "irs", "watchdog: implementor"); err != nil || n != 0 {
		t.Fatalf("stall retries after recovery = %d (err %v), want 0 (checkpoint)", n, err)
	}
	if n, err := CountFreezeRetires(ctx, pool, "irs", "watchdog: implementor"); err != nil || n != 0 {
		t.Fatalf("true-freeze retries after recovery = %d (err %v), want 0 (checkpoint)", n, err)
	}
}

// TestRecoverInfraFailedPass_SkipsReclaimedCard (MAQ-466 review): a fresh
// intake row re-points ticket_issue_map.task_id at a new task. The old
// failed task must not be re-armed: both tasks share the same issue worktree,
// so resurrecting it would duplicate work or fight over the checkout.
func TestRecoverInfraFailedPass_SkipsReclaimedCard(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "iro", "uuid-iro", "/tmp/wt-iro")
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    metadata = metadata || '{"stop_reason":"infra","infra_cause":"egress_loss"}'::jsonb
		WHERE id = 'iro'
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('iro', 'verdict',
		        'watchdog: implementor — egress loss: infra re-drive cap exhausted',
		        $1)
	`, CauseEgressLoss)
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('irn', 'fresh intake', 'ready')`)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('uuid-iro', 'MAQ-901', 'team-maq', 'irn')
	`)

	if err := recoverInfraFailedPass(ctx, pool); err != nil {
		t.Fatalf("recoverInfraFailedPass: %v", err)
	}
	if got := taskCol(t, pool, "iro", "status"); got != "failed" {
		t.Fatalf("reclaimed old task status = %q, want failed (map points at 'irn')", got)
	}
	if got := taskCol(t, pool, "irn", "status"); got != "ready" {
		t.Fatalf("fresh intake task status = %q, want ready (untouched)", got)
	}
}

// TestRecoverInfraFailedTask_RechecksMappingUnderLock (MAQ-466 review round 2):
// candidate selection and the recovery UPDATE are separate statements, so a
// concurrent claimIssue repoint between them must not resurrect the old task.
// The bridge holds `FOR UPDATE` on the mapping row while it repoints; the
// recovery locks the same row and re-checks it, so it must wait for that
// transaction (and then skip) rather than racing past a stale prefilter.
func TestRecoverInfraFailedTask_RechecksMappingUnderLock(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "irc", "uuid-irc", "/tmp/wt-irc")
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    metadata = metadata || '{"stop_reason":"infra","infra_cause":"egress_loss"}'::jsonb
		WHERE id = 'irc'
	`)
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('ircn', 'fresh intake', 'ready')`)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('uuid-irc', 'MAQ-903', 'team-maq', 'irc')
	`)

	// Simulate the bridge's reclaim transaction: lock the mapping row, insert
	// the fresh task (already done above), and repoint the map — all before
	// committing so the recovery cannot see the new mapping yet.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var mappedTask string
	if err := tx.QueryRow(ctx, `
		SELECT task_id FROM ticket_issue_map WHERE issue_id = 'uuid-irc' FOR UPDATE
	`).Scan(&mappedTask); err != nil {
		t.Fatal(err)
	}
	if mappedTask != "irc" {
		t.Fatalf("locked mapping task = %q, want irc", mappedTask)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE ticket_issue_map SET task_id = 'ircn' WHERE issue_id = 'uuid-irc'
	`); err != nil {
		t.Fatal(err)
	}

	type result struct {
		recovered bool
		err       error
	}
	done := make(chan result, 1)
	go func() {
		recovered, err := recoverInfraFailedTask(ctx, pool, "irc")
		done <- result{recovered: recovered, err: err}
	}()

	// The recovery must block on the bridge's mapping-row lock instead of
	// re-arming the old task from its stale candidate snapshot.
	select {
	case got := <-done:
		t.Fatalf("recovery finished before the concurrent reclaim committed: %+v", got)
	case <-time.After(250 * time.Millisecond):
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("recoverInfraFailedTask: %v", got.err)
		}
		if got.recovered {
			t.Fatal("recovery re-armed a task whose mapping was repointed to a fresh intake task")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not finish after the reclaim committed")
	}
	if got := taskCol(t, pool, "irc", "status"); got != "failed" {
		t.Fatalf("reclaimed old task status = %q, want failed", got)
	}
}

// TestRecoverInfraFailedPass_SkipsDoneCard (MAQ-466 review): a card already
// mirrored to Done is finished; the recovery must not reopen its old task.
func TestRecoverInfraFailedPass_SkipsDoneCard(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "ird", "uuid-ird", "/tmp/wt-ird")
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed',
		    metadata = '{"stop_reason":"infra","infra_cause":"egress_loss"}'
		WHERE id = 'ird'
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('ird', 'verdict',
		        'watchdog: implementor — egress loss: infra re-drive cap exhausted',
		        $1)
	`, CauseEgressLoss)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id, last_synced_state)
		VALUES ('uuid-ird', 'MAQ-902', 'team-maq', 'ird', 'Done')
	`)

	if err := recoverInfraFailedPass(ctx, pool); err != nil {
		t.Fatalf("recoverInfraFailedPass: %v", err)
	}
	if got := taskCol(t, pool, "ird", "status"); got != "failed" {
		t.Fatalf("Done card task status = %q, want failed (finished card)", got)
	}
}
