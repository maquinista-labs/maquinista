// MAQ-427 egress-loss disposition tests: the monitor's connection-error
// signal is a first-class leg failure. One loss re-drives the same episode;
// a second loss in that episode stops the task as infrastructure failure with
// an explicit cause, never a round-cap request_changes park.

package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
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
		        'connection-error: reviewer accumulated 3 consecutive assistant "Connection error" entries with zero tokens; guest egress upstream unreachable',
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
		        'connection-error: reviewer accumulated 4 consecutive assistant "Connection error" entries with zero tokens; guest egress upstream unreachable',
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
		        'connection-error: implementor accumulated 3 consecutive assistant "Connection error" entries with zero tokens',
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
	var failures int
	var backoff *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT spawn_failures, spawn_backoff_until FROM tasks WHERE id = 'ei'
	`).Scan(&failures, &backoff); err != nil {
		t.Fatal(err)
	}
	if failures != 1 {
		t.Fatalf("spawn_failures after egress requeue = %d, want 1 (backoff ladder must tick)", failures)
	}
	if backoff == nil || !backoff.After(time.Now()) {
		t.Fatalf("spawn_backoff_until after egress requeue = %v, want a future instant", backoff)
	}

	// A fresh leg loses egress again: implementor infra retries keep using the
	// backoff ladder instead of stopping the task on the second leg.
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-ei-r2', claimed_at = NOW() WHERE id = 'ei'`)
	seedImplementor(t, pool, "implementor-ei-r2", "ei", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('ei', 'implementor-ei-r2', 'observation',
		        'connection-error: implementor accumulated 5 consecutive assistant "Connection error" entries with zero tokens',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 2: %v", err)
	}
	if got := taskCol(t, pool, "ei", "status"); got != "ready" {
		t.Fatalf("task after second egress loss = %q, want ready (implementor retry ladder)", got)
	}

	// Exhaust the implementor budget: the retire rows above are two; three
	// more make the next loss terminal.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		SELECT 'ei', 'seed', 'observation', 'watchdog: implementor — prior infra retry', $1, NOW()
		FROM generate_series(1, 3)
	`, CauseEgressLoss)
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-ei-r3', claimed_at = NOW() WHERE id = 'ei'`)
	seedImplementor(t, pool, "implementor-ei-r3", "ei", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('ei', 'implementor-ei-r3', 'observation',
		        'connection-error: implementor accumulated 6 consecutive assistant "Connection error" entries with zero tokens',
		        $1, NOW())
	`, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 3: %v", err)
	}
	if got := taskCol(t, pool, "ei", "status"); got != "failed" {
		t.Fatalf("task after exhausted implementor egress budget = %q, want failed (infra stop)", got)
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
		        'connection-error: fixer accumulated 3 consecutive assistant "Connection error" entries with zero tokens',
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

// A merger egress loss re-drives the SAME merge episode immediately: the dead
// leg's task lock is released in the retire tx (so mergerSpawnPass does not
// wait out MergerLockStaleAfter), and the retry budget is scoped to the merge
// marker's entry/attempt rather than the whole task. A second loss in that
// episode stops the task as infra and consumes the episode (failed queue row +
// merge_verdict marker) instead of leaving a pending entry to churn.
func TestEgressPass_MergerReDrivesEpisodeThenCleansUpOnStop(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := "em"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ($1, 'merger egress', 'ready_to_merge', '/tmp/wt-em')
	`, taskID)
	marker := mergeConflictMarker{
		EntryID: 70, Attempt: 1, Base: "main", Branch: "t-em/feature",
		Files: []string{"a.go"},
	}
	seedMergeConflictMarker(t, pool, taskID, marker, "0 seconds")
	execOK(t, pool, `
		INSERT INTO merge_queue (id, task_id, agent_id, branch, worktree_dir, base_branch, status)
		VALUES (70, $1, 'merger', 't-em/feature', '/tmp/wt-em', 'main', 'pending')
	`, taskID)

	// A previous episode's egress loss must not consume this episode's one
	// re-drive. The task-wide prefix this test replaces would have counted it.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, 'merger', 'observation',
		        'watchdog: merger (entry 69 attempt 1) — egress loss: prior episode', $2)
	`, taskID, CauseEgressLoss)

	seedMerger(t, pool, "merger-em-old", taskID, "")
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = 'merger-em-old'`)
	execOK(t, pool, `INSERT INTO merger_locks (task_id, agent_id) VALUES ($1, 'merger-em-old')`, taskID)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ($1, 'merger-em-old', 'observation',
		        'connection-error: merger accumulated 3 consecutive assistant "Connection error" entries with zero tokens',
		        $2, NOW())
	`, taskID, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 1: %v", err)
	}
	if got := agentStatus(t, pool, "merger-em-old"); got != "dead" {
		t.Fatalf("merger after first egress loss = %q, want dead", got)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
		t.Fatalf("task after first egress loss = %q, want ready_to_merge (same episode re-drive)", got)
	}
	if n := count(t, pool, `SELECT COUNT(*) FROM merger_locks WHERE task_id = $1`, taskID); n != 0 {
		t.Fatalf("merger locks after re-drive retire = %d, want 0 (fresh leg must acquire immediately)", n)
	}
	if got := entryStatus(t, pool, 70); got != "pending" {
		t.Fatalf("merge entry after re-drive = %q, want pending (same episode)", got)
	}
	if hasMergeVerdictRow(t, pool, taskID, "entry 70 attempt 1") {
		t.Fatal("re-drive must not consume the episode marker")
	}
	if n, err := CountEgressRetries(ctx, pool, taskID, "watchdog: merger (entry 70 attempt 1)"); err != nil || n != 1 {
		t.Fatalf("episode egress retries = %d (err %v), want 1", n, err)
	}

	// The lock release is what lets the dispatch pass spawn the fresh merger
	// on this tick, not after the 15m stale sweep.
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := mergerPass(ctx, pool, sp, parkFanout{}); err != nil {
		t.Fatalf("mergerPass after egress re-drive: %v", err)
	}
	if len(sp.spawns) != 1 || sp.spawns[0].AgentID != "merger-"+taskID {
		t.Fatalf("spawns after egress re-drive = %+v, want one fresh merger", sp.spawns)
	}
	if n := count(t, pool, `SELECT COUNT(*) FROM merger_locks WHERE task_id = $1 AND agent_id = $2`, taskID, "merger-"+taskID); n != 1 {
		t.Fatalf("fresh merger lock rows = %d, want 1", n)
	}

	// Second loss in the same episode: terminal infra stop must consume the
	// marker and fail the pending queue entry alongside retiring the leg.
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = 'merger-em'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ($1, 'merger-em', 'observation',
		        'connection-error: merger accumulated 4 consecutive assistant "Connection error" entries with zero tokens',
		        $2, NOW())
	`, taskID, CauseEgressLoss)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 2: %v", err)
	}
	if got := agentStatus(t, pool, "merger-em"); got != "dead" {
		t.Fatalf("merger after second egress loss = %q, want dead", got)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "failed" {
		t.Fatalf("task after second egress loss = %q, want failed (infra stop)", got)
	}
	if n := count(t, pool, `SELECT COUNT(*) FROM merger_locks WHERE task_id = $1`, taskID); n != 0 {
		t.Fatalf("merger locks after infra stop = %d, want 0", n)
	}
	if got := entryStatus(t, pool, 70); got != "failed" {
		t.Fatalf("merge entry after infra stop = %q, want failed (episode closed)", got)
	}
	if !hasMergeVerdictRow(t, pool, taskID, "entry 70 attempt 1") {
		t.Fatal("infra stop must consume the episode marker")
	}
	var infraCause string
	if err := pool.QueryRow(ctx, `SELECT metadata->>'infra_cause' FROM tasks WHERE id = $1`, taskID).Scan(&infraCause); err != nil {
		t.Fatal(err)
	}
	if infraCause != CauseEgressLoss {
		t.Fatalf("metadata infra_cause = %q, want %q", infraCause, CauseEgressLoss)
	}
}

// TestEgressPass_LLMErrorReDrivesThenStops pins the MAQ-447 hand-off: a
// non-connection terminal error run (429/provider failure) is an infra-error
// victim too. Implementor losses use the retry ladder; once its budget is
// exhausted the task stops as infrastructure failure with
// infra_cause=llm_error, never a nudge/silent-success respawn loop.
func TestEgressPass_LLMErrorReDrivesThenStops(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "el", "uuid-el", "/tmp/wt-el")
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-el', claimed_at = NOW() WHERE id = 'el'`)
	seedImplementor(t, pool, "implementor-el", "el", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('el', 'implementor-el', 'observation',
		        'agent-error: implementor accumulated 3 consecutive assistant entries with stopReason=error and zero tokens; the runner stopped without the completion verb (last entry e3); last error: 429 Rate limit exceeded',
		        $1, NOW())
	`, CauseLLMError)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 1: %v", err)
	}
	if got := agentStatus(t, pool, "implementor-el"); got != "dead" {
		t.Fatalf("agent after first llm error = %q, want dead", got)
	}
	if got := taskCol(t, pool, "el", "status"); got != "ready" {
		t.Fatalf("task after first llm error = %q, want ready (claim requeued)", got)
	}

	// A fresh leg loses on another terminal error: still re-drivable.
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-el-r2', claimed_at = NOW() WHERE id = 'el'`)
	seedImplementor(t, pool, "implementor-el-r2", "el", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('el', 'implementor-el-r2', 'observation',
		        'agent-error: implementor accumulated 4 consecutive assistant entries with stopReason=error and zero tokens; last error: Provider returned an empty response',
		        $1, NOW())
	`, CauseLLMError)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 2: %v", err)
	}
	if got := taskCol(t, pool, "el", "status"); got != "ready" {
		t.Fatalf("task after second llm error = %q, want ready (implementor retry ladder)", got)
	}

	// Exhaust the implementor infra budget, then lose once more.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		SELECT 'el', 'seed', 'observation', 'watchdog: implementor — prior infra retry', $1, NOW()
		FROM generate_series(1, 3)
	`, CauseLLMError)
	execOK(t, pool, `UPDATE tasks SET status = 'claimed', claimed_by = 'implementor-el-r3', claimed_at = NOW() WHERE id = 'el'`)
	seedImplementor(t, pool, "implementor-el-r3", "el", "NOW() - interval '2 minutes'")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('el', 'implementor-el-r3', 'observation',
		        'agent-error: implementor accumulated 5 consecutive assistant entries with stopReason=error and zero tokens; last error: Provider returned an empty response',
		        $1, NOW())
	`, CauseLLMError)

	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 3: %v", err)
	}
	if got := taskCol(t, pool, "el", "status"); got != "failed" {
		t.Fatalf("task after exhausted implementor llm budget = %q, want failed (infra stop)", got)
	}
	var infraCause string
	if err := pool.QueryRow(ctx, `SELECT metadata->>'infra_cause' FROM tasks WHERE id = 'el'`).Scan(&infraCause); err != nil {
		t.Fatal(err)
	}
	if infraCause != CauseLLMError {
		t.Fatalf("metadata infra_cause = %q, want %q", infraCause, CauseLLMError)
	}
	var stopNote string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = 'el' AND kind = 'verdict'
		ORDER BY id DESC LIMIT 1
	`).Scan(&stopNote); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stopNote, "LLM error") || !strings.Contains(stopNote, "infrastructure") || !strings.Contains(stopNote, "no VERDICT") {
		t.Fatalf("infra stop note = %q, want LLM error + infrastructure + no VERDICT", stopNote)
	}
}

// TestInfraRedriveCapFromEnv pins the MAQ-489 knob: a valid env value
// overrides both role defaults, while absent/malformed/below-floor values
// preserve the documented behavior.
func TestInfraRedriveCapFromEnv(t *testing.T) {
	t.Setenv(InfraRedriveCapEnv, "") // hermetic: caller env must not decide defaults
	if got := InfraRedriveCapFromEnv(); got != EgressRetryCap {
		t.Fatalf("default review cap = %d, want %d", got, EgressRetryCap)
	}
	if got := ImplementorInfraRedriveCapFromEnv(); got != ImplementorEgressRetryCap {
		t.Fatalf("default implementor cap = %d, want %d", got, ImplementorEgressRetryCap)
	}
	t.Setenv(InfraRedriveCapEnv, "4")
	if got := InfraRedriveCapFromEnv(); got != 4 {
		t.Fatalf("env review cap = %d, want 4", got)
	}
	if got := ImplementorInfraRedriveCapFromEnv(); got != 4 {
		t.Fatalf("env implementor cap = %d, want 4", got)
	}
	t.Setenv(InfraRedriveCapEnv, "0")
	if got := InfraRedriveCapFromEnv(); got != EgressRetryCap {
		t.Fatalf("below-floor review cap = %d, want default %d", got, EgressRetryCap)
	}
	t.Setenv(InfraRedriveCapEnv, "not-a-number")
	if got := ImplementorInfraRedriveCapFromEnv(); got != ImplementorEgressRetryCap {
		t.Fatalf("malformed implementor cap = %d, want default %d", got, ImplementorEgressRetryCap)
	}
}

// TestEgressPass_EnvCapRidesOutFlap is the behavioral half: with the cap
// raised to 2, a reviewer survives two infra losses and only the third is
// terminal. Before MAQ-489 the second loss already stopped the task.
func TestEgressPass_EnvCapRidesOutFlap(t *testing.T) {
	t.Setenv(InfraRedriveCapEnv, "2")
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "egc", "uuid-egc", "/tmp/wt-egc")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 1 WHERE id = 'egc'`)

	for i := 1; i <= 2; i++ {
		agentID := fmt.Sprintf("reviewer-egc-r%d", i)
		seedReviewer(t, pool, agentID, "egc")
		execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = $1`, agentID)
		execOK(t, pool, `
			INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
			VALUES ('egc', $1, 'observation',
			        'connection-error: reviewer accumulated 3 consecutive assistant "Connection error" entries with zero tokens',
			        $2, NOW())
		`, agentID, CauseEgressLoss)
		if err := egressPass(ctx, pool, "sess", nil); err != nil {
			t.Fatalf("egressPass %d: %v", i, err)
		}
		if got := taskCol(t, pool, "egc", "status"); got != "review" {
			t.Fatalf("task after loss %d = %q, want review (cap 2 rides out the flap)", i, got)
		}
	}

	seedReviewer(t, pool, "reviewer-egc-r3", "egc")
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '2 minutes' WHERE id = 'reviewer-egc-r3'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('egc', 'reviewer-egc-r3', 'observation',
		        'connection-error: reviewer accumulated 3 consecutive assistant "Connection error" entries with zero tokens',
		        $1, NOW())
	`, CauseEgressLoss)
	if err := egressPass(ctx, pool, "sess", nil); err != nil {
		t.Fatalf("egressPass 3: %v", err)
	}
	if got := taskCol(t, pool, "egc", "status"); got != "failed" {
		t.Fatalf("task after third egress loss = %q, want failed (cap 2 exhausted)", got)
	}
}
