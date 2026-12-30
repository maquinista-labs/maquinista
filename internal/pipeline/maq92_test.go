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
	"github.com/maquinista-labs/maquinista/internal/db"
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
	seedAdvancedFixerEpisode(t, pool, taskID)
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

// TestForceApprove_GateFailureReDerivesFixer is the MAQ-92 force-transition
// regression the review called out: --force leaves changes_requested, so it
// must also leave behind the round's consumed fix episode and retire any live
// fixer. Otherwise a gate failure after the forced merge returns to
// changes_requested with a fresh request_changes verdict that fixerCandidatesSQL
// cannot claim (fix row still there), while the old fixer keeps the unique
// live slot.
func TestForceApprove_GateFailureReDerivesFixer(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID, fixerID = "m92force", "fixer-m92force"
	seedFixEpisode(t, pool, taskID, "uuid-"+taskID, "/tmp/wt-"+taskID, 2)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'fixer-'||$1, 'fix', 'round 2')
	`, taskID)
	seedFixer(t, pool, fixerID, taskID)
	execOK(t, pool, `UPDATE agents SET tmux_window = 'win-old', instance_ref = 'tmux:win-old' WHERE id = $1`, fixerID)
	execOK(t, pool, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, external_msg_id, content)
		VALUES ($1, 'system', 'task', 'fix:'||$2||':2', '{}'::jsonb)
	`, fixerID, taskID)

	var killed []string
	cfg := MergeConfig{
		Mode: MergeModeLocal, SessionName: "sess",
		KillWindow: func(session, window string) error {
			killed = append(killed, session+":"+window)
			return nil
		},
	}
	out, err := ApproveRefForce(ctx, pool, cfg, &fakeProvider{}, "team-1", taskID,
		"force-approved by operator")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Forced || out.Ran {
		t.Fatalf("outcome = %+v, want forced=true ran=false in local mode", out)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
		t.Fatalf("status after force = %q, want ready_to_merge", got)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='`+taskID+`' AND kind='fix' AND content='round 2'`); n != 0 {
		t.Fatalf("force left %d fix rows for round 2, want 0 (episode released)", n)
	}
	if got := agentStatus(t, pool, fixerID); got != "dead" {
		t.Fatalf("live fixer status = %q, want dead (retired with the transition)", got)
	}
	var window string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(tmux_window, '') FROM agents WHERE id=$1`, fixerID).Scan(&window); err != nil {
		t.Fatal(err)
	}
	if window != "" {
		t.Fatalf("retired fixer tmux_window = %q, want empty", window)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox WHERE agent_id='`+fixerID+`'`); n != 0 {
		t.Fatalf("retired fixer inbox rows = %d, want 0", n)
	}
	if len(killed) != 1 || killed[0] != "sess:tmux:win-old" {
		t.Fatalf("killed panes = %v, want [sess:tmux:win-old]", killed)
	}

	// The forced merge hits a red gate: the task re-opens to
	// changes_requested for the SAME review round. With the episode released
	// above, fixerPass must derive and spawn a fresh fixer.
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'm92-force-branch', '/tmp/wt-m92force', 'main', '')
	`, taskID)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, testGateStep,
		"go test ./...", "--- FAIL: TestForceGate\n"); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "changes_requested" {
		t.Fatalf("status after gate failure = %q, want changes_requested", got)
	}
	sp := &fakeSpawner{t: t, pool: pool}
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 1 || sp.spawns[0].TaskID != taskID || sp.spawns[0].Role != fixerRole {
		t.Fatalf("spawns = %+v, want exactly one re-derived fixer for %s", sp.spawns, taskID)
	}
}

// TestForceApprove_GateFailure_NoOpFixerBurnsBudget pins the baseline reset
// on the force transition: the round whose episode was released must not
// leave its fix_base row behind. Otherwise the re-derived fixer inherits the
// pre-force tip, a silent no-op on the already-pushed branch reads as
// "advanced", and the same failed tip goes straight back to review without
// spending the churn budget.
func TestForceApprove_GateFailure_NoOpFixerBurnsBudget(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID, fixerID = "m92forcenoop", "fixer-m92forcenoop"
	wt := seedOutboxWorktree(t)
	seedFixEpisode(t, pool, taskID, "uuid-"+taskID, wt, 2)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'fixer-'||$1, 'fix', 'round 2')
	`, taskID)
	// The round's baseline predates the previous fixer's push: this is the
	// stale tip a force release must not hand to the next fixer.
	recordFixBase(ctx, pool, taskID, 2, wt)
	gitCommitFile(t, wt, "previous-fix.txt", "previous fix\n")
	seedFixer(t, pool, fixerID, taskID)

	cfg := MergeConfig{Mode: MergeModeLocal, SessionName: "sess", KillWindow: func(string, string) error { return nil }}
	out, err := ApproveRefForce(ctx, pool, cfg, &fakeProvider{}, "team-1", taskID, "force-approved")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Forced {
		t.Fatalf("outcome = %+v, want forced", out)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='`+taskID+`' AND kind='fix_base'`); n != 0 {
		t.Fatalf("force left %d fix_base rows, want 0 (baseline released with the episode)", n)
	}

	// The forced merge fails its gate and re-opens the same round.
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'm92-forcenoop-branch', $2, 'main', '')
	`, taskID, wt)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, testGateStep,
		"go test ./...", "--- FAIL: TestForceNoOpGate\n"); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}

	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %+v, want one re-derived fixer", sp.spawns)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='`+taskID+`' AND kind='fix_base'`); n != 1 {
		t.Fatalf("fresh episode fix_base rows = %d, want 1 (new baseline at the current tip)", n)
	}

	// The fresh fixer ends its turn without pushing anything. With the
	// baseline reset it must be classified as commit-less churn, not as a
	// pushed fix waiting for review.
	newFixerID := sp.spawns[0].AgentID
	execOK(t, pool, `
		UPDATE agents
		SET started_at = NOW() - interval '40 minutes',
		    last_turn_end_at = NOW() - interval '40 minutes',
		    last_transcript_at = NOW() - interval '45 minutes'
		WHERE id = $1
	`, newFixerID)
	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "changes_requested" {
		t.Fatalf("task status = %q, want changes_requested (no-op fixer re-armed, not re-reviewed)", got)
	}
	if got := latestObservationCause(t, pool, taskID); got != CauseSilentSuccessNoWork {
		t.Fatalf("observation cause = %q, want %s (no-op fixer burns the churn budget)", got, CauseSilentSuccessNoWork)
	}
	if got := agentStatus(t, pool, newFixerID); got != "dead" {
		t.Fatalf("no-op fixer status = %q, want dead (retired)", got)
	}
}
