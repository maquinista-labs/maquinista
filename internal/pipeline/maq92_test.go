// MAQ-92 regression tests: the fixer churn loop. A fixer that pushed real
// commits but ended its turn without maquinista-done must be re-reviewed,
// not re-armed onto findings it already resolved; a fixer that pushed
// nothing must burn the churn budget so the loop terminates.
package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// seedAdvancedFixerEpisode builds a changes_requested episode whose branch
// really moved after the fixer baseline was recorded.
func seedAdvancedFixerEpisode(t *testing.T, pool *pgxpool.Pool, taskID string) string {
	t.Helper()
	wt := seedOutboxWorktree(t)
	seedFixEpisode(t, pool, taskID, "uuid-"+taskID, wt, 2)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'fixer-'||$1, 'fix', 'round 2')
	`, taskID)
	recordFixBase(context.Background(), pool, taskID, 2, wt)
	gitCommitFile(t, wt, "fix.txt", "fixed\n")
	return wt
}

// TestFixerTurnEnd_WithPushGoesToReview pins the fast path: the turn-end
// marker plus new commits transitions the task to review within one tick
// (no freeze wait, no extra fixer round).
func TestFixerTurnEnd_WithPushGoesToReview(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID, fixerID = "m92a", "fixer-m92a"
	seedAdvancedFixerEpisode(t, pool, taskID)
	seedFixer(t, pool, fixerID, taskID)
	execOK(t, pool, `
		UPDATE agents
		SET started_at = NOW() - interval '3 minutes',
		    last_turn_end_at = NOW() - interval '1 minute',
		    last_transcript_at = NOW() - interval '2 minutes'
		WHERE id = $1
	`, fixerID)

	if err := fixerTurnEndReReviewPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("fixerTurnEndReReviewPass: %v", err)
	}
	if got := agentStatus(t, pool, fixerID); got != "dead" {
		t.Fatalf("fixer status = %q, want dead (retired)", got)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "review" {
		t.Fatalf("task status = %q, want review (pushed work re-reviewed)", got)
	}
	if got := taskCol(t, pool, taskID, "COALESCE(claimed_by, '')"); got != "" {
		t.Fatalf("claimed_by = %q, want empty", got)
	}
	if got := taskCol(t, pool, taskID, "review_rounds::text"); got != "2" {
		t.Fatalf("review_rounds = %q, want 2 (the next reviewer spawn bumps it)", got)
	}
	if got := latestObservationCause(t, pool, taskID); got != CauseSilentSuccess {
		t.Fatalf("observation cause = %q, want %s", got, CauseSilentSuccess)
	}
	var fixRows, verdictRows int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM task_context WHERE task_id=$1 AND kind='fix'`, taskID).Scan(&fixRows); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id=$1 AND kind='verdict' AND content LIKE 'silent_success:%new commits%'
	`, taskID).Scan(&verdictRows); err != nil {
		t.Fatal(err)
	}
	if fixRows != 0 || verdictRows != 1 {
		t.Fatalf("fix rows=%d re-review verdict rows=%d, want 0 and 1", fixRows, verdictRows)
	}
}

// TestWatchdog_WithPushGoesToReview is the same disposition through the
// freeze arm (a fixer that ended its turn and sat past the freeze bound).
func TestWatchdog_WithPushGoesToReview(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID, fixerID = "m92b", "fixer-m92b"
	seedAdvancedFixerEpisode(t, taskID)
	seedFixer(t, pool, fixerID, taskID)
	execOK(t, pool, `
		UPDATE agents
		SET started_at = NOW() - interval '40 minutes',
		    last_turn_end_at = NOW() - interval '40 minutes',
		    last_transcript_at = NOW() - interval '45 minutes'
		WHERE id = $1
	`, fixerID)

	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "review" {
		t.Fatalf("task status = %q, want review", got)
	}
	if got := latestObservationCause(t, pool, taskID); got != CauseSilentSuccess {
		t.Fatalf("observation cause = %q, want %s", got, CauseSilentSuccess)
	}
}
