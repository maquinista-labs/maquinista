// MAQ-466: a failed implementor infra stop must not strand its card. The
// recovery pass re-arms the task once and checkpoints the infra retry ledger.

package pipeline

import (
	"context"
	"testing"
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
