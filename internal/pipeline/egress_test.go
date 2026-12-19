// MAQ-427 egress-loss disposition tests: the monitor's connection-error
// signal is a first-class leg failure. One loss re-drives the same episode;
// a second loss in that episode stops the task as infrastructure failure with
// an explicit cause, never a round-cap request_changes park.

package pipeline

import (
	"context"
	"strings"
	"testing"
)

func TestEgressPass_RedrivesOnceThenStopsInfra(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "eg", "uuid-eg", "/tmp/wt-eg")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 2 WHERE id = 'eg'`)
	seedReviewer(t, pool, "reviewer-eg", "eg")
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = 'reviewer-eg'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('eg', 'reviewer-eg', 'observation',
		        'connection-error: reviewer accumulated 3 consecutive assistant `Connection error` entries with zero tokens; guest egress upstream unreachable',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 1: %v", err)
	}
	if got := agentStatus(t, pool, "reviewer-eg"); got != "dead" {
		t.Fatalf("agent after first egress loss = %q, want dead", got)
	}
	if got := taskCol(t, pool, "eg", "status"); got != "review" {
		t.Fatalf("task after first egress loss = %q, want review (re-drive, not park)", got)
	}
	if got := taskCol(t, pool, "eg", "review_rounds"); got != "2" {
		t.Fatalf("review_rounds after first egress loss = %q, want 2 (same round)", got)
	}
	n, err := CountEgressRetries(ctx, pool, "eg", "watchdog: reviewer frozen (round 2)")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("egress retries = %d, want 1", n)
	}
	if n, err := CountFreezeRetires(ctx, pool, "eg", "watchdog: reviewer frozen (round 2)"); err != nil || n != 0 {
		t.Fatalf("true-freeze budget = %d (err %v), want 0 (egress never spends it)", n, err)
	}
	if round, reuse, err := reviewerStallReuseRound(ctx, pool, "eg"); err != nil || !reuse || round != 2 {
		t.Fatalf("reviewer dispatch after egress retire = (round %d, reuse %v, err %v), want round 2 reuse", round, reuse, err)
	}

	// The re-driven leg loses egress again: stop as an explicit infra failure
	// rather than parking at the round cap.
	seedReviewer(t, pool, "reviewer-eg-r2", "eg")
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = 'reviewer-eg-r2'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('eg', 'reviewer-eg-r2', 'observation',
		        'connection-error: reviewer accumulated 4 consecutive assistant `Connection error` entries with zero tokens; guest egress upstream unreachable',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 2: %v", err)
	}
	if got := agentStatus(t, pool, "reviewer-eg-r2"); got != "dead" {
		t.Fatalf("agent after second egress loss = %q, want dead", got)
	}
	if got := taskCol(t, pool, "eg", "status"); got != "failed" {
		t.Fatalf("task after second egress loss = %q, want failed (infra, never pending_approval)", got)
	}
	if got := taskCol(t, pool, "eg", "review_rounds"); got != "2" {
		t.Fatalf("review_rounds after second egress loss = %q, want 2 (egress is not review currency)", got)
	}
	var infraCause string
	if err := pool.QueryRow(ctx, `
		SELECT metadata->>'infra_cause' FROM tasks WHERE id = 'eg'
	`).Scan(&infraCause); err != nil {
		t.Fatal(err)
	}
	if infraCause != CauseEgressLoss {
		t.Fatalf("metadata infra_cause = %q, want %q", infraCause, CauseEgressLoss)
	}
	var stopNote string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = 'eg' AND kind = 'verdict'
		ORDER BY id DESC LIMIT 1
	`).Scan(&stopNote); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stopNote, "egress loss") || !strings.Contains(stopNote, "infrastructure") || !strings.Contains(stopNote, "no VERDICT") {
		t.Fatalf("infra stop note = %q, want egress loss + infrastructure + no VERDICT", stopNote)
	}
	if got := ParkVerdictDiagnosis(ctx, pool, "eg"); !strings.Contains(got, "no VERDICT") {
		t.Fatalf("park diagnosis = %q, want explicit no VERDICT", got)
	}
	if n := count(t, pool, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id = 'eg' AND kind = 'verdict' AND content LIKE 'VERDICT: request_changes%'
	`); n != 0 {
		t.Fatalf("request_changes verdict rows = %d, want 0 (no reviewer read the diff)", n)
	}
}

func TestEgressPass_ImplementorRequeuesThenStops(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "ei", "uuid-ei", "/tmp/wt-ei")
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-ei', claimed_at = NOW() WHERE id = 'ei'`)
	seedImplementor(t, pool, "implementor-ei", "ei", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('ei', 'implementor-ei', 'observation',
		        'connection-error: implementor accumulated 3 consecutive assistant `Connection error` entries with zero tokens',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 1: %v", err)
	}
	if got := agentStatus(t, pool, "implementor-ei"); got != "dead" {
		t.Fatalf("agent after first egress loss = %q, want dead", got)
	}
	if got := taskCol(t, pool, "ei", "status"); got != "ready" {
		t.Fatalf("task after first egress loss = %q, want ready (claim requeued)", got)
	}
	var claimedBy *string
	if err := pool.QueryRow(ctx, `SELECT claimed_by FROM tasks WHERE id = 'ei'`).Scan(&claimedBy); err != nil {
		t.Fatal(err)
	}
	if claimedBy != nil {
		t.Fatalf("claimed_by after requeue = %q, want NULL", *claimedBy)
	}

	// Fresh claim, same leg class loses egress again: stop as infra failure.
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-ei-r2', claimed_at = NOW() WHERE id = 'ei'`)
	seedImplementor(t, pool, "implementor-ei-r2", "ei", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('ei', 'implementor-ei-r2', 'observation',
		        'connection-error: implementor accumulated 5 consecutive assistant `Connection error` entries with zero tokens',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 2: %v", err)
	}
	if got := taskCol(t, pool, "ei", "status"); got != "failed" {
		t.Fatalf("task after second egress loss = %q, want failed (infra stop, not a respawn loop)", got)
	}
	var infraCause string
	if err := pool.QueryRow(ctx, `SELECT metadata->>'infra_cause' FROM tasks WHERE id = 'ei'`).Scan(&infraCause); err != nil {
		t.Fatal(err)
	}
	if infraCause != CauseEgressLoss {
		t.Fatalf("metadata infra_cause = %q, want %q", infraCause, CauseEgressLoss)
	}
}

func TestEgressPass_SupersededFixerRequeuesReady(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedFixEpisode(t, pool, "ef", "uuid-ef", "/tmp/wt-ef", 2)
	// A comment reround superseded the request_changes episode: the fixer leg
	// has no verdict it can re-derive, so releasing the fix row alone would
	// wedge the task. The egress re-drive must requeue to ready instead.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, created_at)
		VALUES ('ef', 'reviewer-ef', 'verdict', 'VERDICT: approve', NOW() + interval '1 second')
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('ef', 'fixer-ef', 'fix', 'round 2')
	`)
	seedFixer(t, pool, "fixer-ef", "ef")
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = 'fixer-ef'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('ef', 'fixer-ef', 'observation',
		        'connection-error: fixer accumulated 3 consecutive assistant `Connection error` entries with zero tokens',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass: %v", err)
	}
	if got := agentStatus(t, pool, "fixer-ef"); got != "dead" {
		t.Fatalf("fixer after egress loss = %q, want dead", got)
	}
	if got := taskCol(t, pool, "ef", "status"); got != "ready" {
		t.Fatalf("task after superseded fixer egress loss = %q, want ready", got)
	}
	if n := count(t, pool, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id = 'ef' AND kind = 'fix' AND content = 'round 2'
	`); n != 0 {
		t.Fatalf("fix rows after egress re-drive = %d, want 0 (episode released)", n)
	}
}
