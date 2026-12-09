// MAQ-324 tests: the first-token stall class at the pipeline boundary.
//
// AC 1 (retry without consuming a round) is the sidecar watch's job
// (internal/sidecar/firsttoken_test.go); these pin the pipeline half of the
// contract — the watchdog classifies never-streamed freezes
// cause=first_token_stall, the respawn budget counts them (the circuit
// breaker stays armed), and the reviewer respawn RE-ISSUES the round instead
// of burning one (review_rounds moves only on genuine dispatches — AC 2).

package pipeline

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// seedFrozenReviewer seeds a review task + a reviewer frozen past the
// documented bounds. neverStreamed controls the produced-output split: true
// leaves both channels empty (the MAQ-318/324 victim shape), false gives the
// agent one outbox row and stale transcript growth (the mid-turn hang shape).
func seedFrozenReviewer(t *testing.T, pool *pgxpool.Pool, taskID, agentID string, neverStreamed bool) {
	t.Helper()
	seedReviewTask(t, pool, taskID, "uuid-"+taskID, "/tmp/wt-"+taskID)
	seedReviewer(t, pool, agentID, taskID)
	execOK(t, pool, `UPDATE tasks SET review_rounds = 1 WHERE id = $1`, taskID)
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '31 minutes' WHERE id = $1`, agentID)
	if !neverStreamed {
		seedOutboxRow(t, pool, agentID, "31 minutes")
		execOK(t, pool, `UPDATE agents SET last_transcript_at = NOW() - interval '31 minutes' WHERE id = $1`, agentID)
	}
}

// TestAgentProducedOutput pins the stall classifier: "produced output" =
// at least one outbox row, or transcript growth DURING the row's life
// (growth older than the row belongs to a previous pane on a reused window).
func TestAgentProducedOutput(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, cwd,
		                    window_name, started_at, last_seen, stop_requested)
		VALUES ('ao-plain', 'sess', 'ao-plain', 'reviewer', NULL, 'running', 'pi', '/tmp',
		        'ao-plain', NOW() - interval '1 hour', NOW(), FALSE)
	`)
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, cwd,
		                    window_name, started_at, last_seen, last_transcript_at, stop_requested)
		VALUES ('ao-streamed', 'sess', 'ao-streamed', 'reviewer', NULL, 'running', 'pi', '/tmp',
		        'ao-streamed', NOW() - interval '1 hour', NOW(), NOW() - interval '30 minutes', FALSE)
	`)
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, cwd,
		                    window_name, started_at, last_seen, last_transcript_at, stop_requested)
		VALUES ('ao-prepane', 'sess', 'ao-prepane', 'reviewer', NULL, 'running', 'pi', '/tmp',
		        'ao-prepane', NOW() - interval '1 hour', NOW(), NOW() - interval '2 hours', FALSE)
	`)

	cases := []struct {
		agent string
		want  bool
	}{
		{"ao-plain", false},   // never streamed
		{"ao-streamed", true}, // transcript growth during life
		{"ao-prepane", false}, // growth predates the row (window reuse)
		{"ao-missing", false}, // vanished row: harmless no-output
	}
	for _, c := range cases {
		got, err := AgentProducedOutput(ctx, pool, c.agent)
		if err != nil {
			t.Fatalf("%s: AgentProducedOutput: %v", c.agent, err)
		}
		if got != c.want {
			t.Fatalf("%s: produced output = %v, want %v", c.agent, got, c.want)
		}
	}
}

// TestCountFreezeRetires_CountsStallRows: the respawn budget counts
// true_freeze AND first_token_stall rows (a poisoned endpoint must still
// reach the cap and park); silent_success and NULL stay free.
func TestCountFreezeRetires_CountsStallRows(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "cr", "uuid-cr", "/tmp/wt")
	for _, cause := range []string{CauseTrueFreeze, CauseFirstTokenStall, CauseFirstTokenStall, CauseSilentSuccess, ""} {
		execOK(t, pool, `
			INSERT INTO task_context (task_id, agent_id, kind, content, cause)
			VALUES ('cr', 'reviewer-cr', 'observation',
			        'watchdog: reviewer frozen (round 1) — x', NULLIF($1, ''))
		`, cause)
	}
	// A round-2 row must NOT count toward round 1's budget.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ('cr', 'reviewer-cr', 'observation',
		        'watchdog: reviewer frozen (round 2) — x', 'true_freeze')
	`)
	n, err := CountFreezeRetires(ctx, pool, "cr", "watchdog: reviewer frozen (round 1)")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("budget = %d, want 3 (true_freeze + 2 stalls; silent_success/NULL/round-2 excluded)", n)
	}
}

// TestReviewerStallReuseRound pins the reuse decision table.
func TestReviewerStallReuseRound(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "ru", "uuid-ru", "/tmp/wt")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 2 WHERE id = 'ru'`)

	if _, reuse, err := reviewerStallReuseRound(ctx, pool, "ru"); err != nil || reuse {
		t.Fatalf("clean task: reuse = %v (err %v), want false", reuse, err)
	}

	// Newest freeze = true_freeze: real progress lost, the next round is
	// genuine — no reuse.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ('ru', 'reviewer-ru', 'observation', 'watchdog: reviewer frozen (round 2) — x', 'true_freeze')
	`)
	if _, reuse, err := reviewerStallReuseRound(ctx, pool, "ru"); err != nil || reuse {
		t.Fatalf("true_freeze: reuse = %v (err %v), want false", reuse, err)
	}

	// Newest freeze = first_token_stall, no verdict after it: reuse round 2.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ('ru', 'reviewer-ru-r2', 'observation', 'watchdog: reviewer frozen (round 2) — x', 'first_token_stall')
	`)
	round, reuse, err := reviewerStallReuseRound(ctx, pool, "ru")
	if err != nil || !reuse || round != 2 {
		t.Fatalf("stall: reuse = %v round = %d (err %v), want reuse round 2", reuse, round, err)
	}

	// A verdict AFTER the stall retire means the round completed since — the
	// task re-entered review genuinely: no reuse.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('ru', 'reviewer-ru-r3', 'verdict', 'VERDICT: request_changes')
	`)
	if _, reuse, err := reviewerStallReuseRound(ctx, pool, "ru"); err != nil || reuse {
		t.Fatalf("stall+verdict: reuse = %v (err %v), want false", reuse, err)
	}
}

// TestWatchdog_StallClassifiedAndReissued is the AC 1 + AC 2 core: a frozen
// never-streamed reviewer retires with cause=first_token_stall, the respawn
// re-issues the SAME round (review_rounds untouched, prompt re-enqueued on
// the same dedup key), repeated stalls accumulate in ONE round budget, and
// the cap parks instead of churning — with the round never having moved.
func TestWatchdog_StallClassifiedAndReissued(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedFrozenReviewer(t, pool, "sr", "reviewer-sr", true)

	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass: %v", err)
	}
	var cause, note string
	if err := pool.QueryRow(ctx, `
		SELECT cause, content FROM task_context WHERE task_id='sr' AND kind='observation'
	`).Scan(&cause, &note); err != nil {
		t.Fatalf("observation row: %v", err)
	}
	if cause != CauseFirstTokenStall {
		t.Fatalf("retire cause = %q, want first_token_stall", cause)
	}
	if !strings.Contains(note, NeverStreamedSuffix) {
		t.Fatalf("retire note = %q, want the never-streamed clause", note)
	}

	// Respawn 1: re-issues round 1.
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("dispatchPass 1: %v", err)
	}
	if got := taskCol(t, pool, "sr", "review_rounds"); got != "1" {
		t.Fatalf("review_rounds after stall respawn = %q, want 1 (no burn)", got)
	}
	var prompts int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE agent_id = 'reviewer-sr-r2' AND external_msg_id = 'review:sr:1'
	`).Scan(&prompts); err != nil {
		t.Fatal(err)
	}
	if prompts != 1 {
		t.Fatalf("re-issued prompt rows = %d, want 1 on the same round key", prompts)
	}
	if n := count(t, pool, `SELECT COUNT(*) FROM agent_outbox WHERE agent_id='pipeline' AND content->>'text' LIKE '%re-dispatched%'`); n != 1 {
		t.Fatalf("re-dispatch notes = %d, want 1", n)
	}

	// Respawns 2 and 3: same round, budget accruing on the round-1 prefix.
	for i := 2; i <= 3; i++ {
		// The respawned reviewer freezes the same way (never streamed).
		execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '31 minutes' WHERE id = $1`, "reviewer-sr-r"+strconv.Itoa(i))
		if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
			t.Fatalf("watchdogPass %d: %v", i, err)
		}
		if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
			t.Fatalf("dispatchPass %d: %v", i, err)
		}
		if got := taskCol(t, pool, "sr", "review_rounds"); got != "1" {
			t.Fatalf("review_rounds after respawn %d = %q, want 1", i, got)
		}
	}
	// All three stalls sit in ONE round budget.
	n, err := CountFreezeRetires(ctx, pool, "sr", "watchdog: reviewer frozen (round 1)")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("round-1 budget = %d, want 3 (all stalls on one prefix)", n)
	}

	// Stall 4: budget spent — the circuit breaker parks needs-human, with
	// review_rounds STILL at 1 (MAQ-318 could not burn rounds anymore).
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '31 minutes' WHERE id = 'reviewer-sr-r4'`)
	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass 4: %v", err)
	}
	if got := taskCol(t, pool, "sr", "status"); got != "pending_approval" {
		t.Fatalf("status after cap = %q, want pending_approval", got)
	}
	if got := taskCol(t, pool, "sr", "review_rounds"); got != "1" {
		t.Fatalf("review_rounds after park = %q, want 1 (rounds were never infra currency)", got)
	}
}

// TestWatchdog_StreamedFreezeStillBurnsRound: a freeze AFTER output (the
// agent streamed, then hung mid-turn) stays cause=true_freeze and its
// respawn IS a genuine new round — rounds measure lost work, and there was
// work.
func TestWatchdog_StreamedFreezeStillBurnsRound(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedFrozenReviewer(t, pool, "sf", "reviewer-sf", false)

	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass: %v", err)
	}
	var cause string
	if err := pool.QueryRow(ctx, `
		SELECT cause FROM task_context WHERE task_id='sf' AND kind='observation'
	`).Scan(&cause); err != nil {
		t.Fatal(err)
	}
	if cause != CauseTrueFreeze {
		t.Fatalf("retire cause = %q, want true_freeze (the leg streamed)", cause)
	}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if got := taskCol(t, pool, "sf", "review_rounds"); got != "2" {
		t.Fatalf("review_rounds after streamed-freeze respawn = %q, want 2 (genuine dispatch)", got)
	}
}

// TestWatchdog_VerdictAfterStallRestoresBump: a stall respawn whose round
// then DELIVERS a verdict un-pins the reuse — the next review entry is a
// genuine new round (the verdict-boundary condition).
func TestWatchdog_VerdictAfterStallRestoresBump(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedFrozenReviewer(t, pool, "vb", "reviewer-vb", true)

	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass: %v", err)
	}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("dispatchPass (reuse): %v", err)
	}
	if got := taskCol(t, pool, "vb", "review_rounds"); got != "1" {
		t.Fatalf("review_rounds = %q, want 1 (reuse)", got)
	}
	// The re-issued round completes: request_changes parks the episode, the
	// task returns to review (the done-path shape), and the next spawn must
	// bump — the stalled round ENDED, so this one is real.
	if _, _, err := applyVerdict(ctx, pool, "reviewer-vb-r2", "vb", VerdictRequestChanges, "changes_requested", 5); err != nil {
		t.Fatalf("applyVerdict: %v", err)
	}
	execOK(t, pool, `UPDATE tasks SET status = 'review' WHERE id = 'vb'`)
	if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("dispatchPass (after verdict): %v", err)
	}
	if got := taskCol(t, pool, "vb", "review_rounds"); got != "2" {
		t.Fatalf("review_rounds after verdict cycle = %q, want 2 (genuine dispatch)", got)
	}
}
