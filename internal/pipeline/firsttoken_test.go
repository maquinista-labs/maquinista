// MAQ-324/MAQ-343 tests: the first-token stall class at the pipeline boundary.
//
// AC 1 (retry without consuming a round) is the sidecar watch's job
// (internal/sidecar/firsttoken_test.go); these pin the pipeline half of the
// contract — the watchdog classifies never-streamed freezes
// cause=first_token_stall, the respawn budget does NOT count them (MAQ-343:
// infrastructure retries must requeue, never park), and the reviewer respawn
// RE-ISSUES the round instead of burning one (review_rounds moves only on
// genuine dispatches — AC 2).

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

// TestAgentStalledBeforeFirstToken_TrustsSidecarObservation (MAQ-361): a
// pre-drive transcript touch (boot banner/prompt echo) makes the lifetime
// output classifier say "produced output", but the sidecar's explicit
// first_token_stall observation with no later growth is authoritative — the
// leg never reached a first token and must not be misclassified as a true
// freeze that parks Needs Human.
func TestAgentStalledBeforeFirstToken_TrustsSidecarObservation(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "fo", "uuid-fo", "/tmp/wt-fo")
	seedReviewer(t, pool, "reviewer-fo", "fo")
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '35 minutes',
	                                  last_transcript_at = NOW() - interval '32 minutes'
	                WHERE id = 'reviewer-fo'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ('fo', 'reviewer-fo', 'observation', 'first-token stall: driver cannot interrupt', 'first_token_stall')
	`)
	stalled, err := AgentStalledBeforeFirstToken(ctx, pool, "reviewer-fo")
	if err != nil {
		t.Fatal(err)
	}
	if !stalled {
		t.Fatal("pre-drive transcript growth + explicit stall observation must classify as first_token_stall")
	}
	// A transcript advance AFTER the stall observation means the token
	// finally landed: no longer a pre-first-token stall.
	execOK(t, pool, `UPDATE agents SET last_transcript_at = NOW() WHERE id = 'reviewer-fo'`)
	stalled, err = AgentStalledBeforeFirstToken(ctx, pool, "reviewer-fo")
	if err != nil {
		t.Fatal(err)
	}
	if stalled {
		t.Fatal("post-stall transcript growth must clear the stall classification")
	}
}

// TestCountFreezeRetires_OnlyTrueFreezeBurnsBudget: only true_freeze rows
// spend the respawn budget. first_token_stall (infrastructure retry),
// silent_success and NULL stay free, so three never-streamed retries cannot
// park a task needs-human with zero work (MAQ-343).
func TestCountFreezeRetires_OnlyTrueFreezeBurnsBudget(t *testing.T) {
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
	if n != 1 {
		t.Fatalf("budget = %d, want 1 (only true_freeze; stalls/silent_success/NULL/round-2 excluded)", n)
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

// TestWatchdog_StallClassifiedAndReissued is the MAQ-361 core: a frozen
// never-streamed reviewer retires with cause=first_token_stall and the
// respawn re-issues the SAME round (review_rounds untouched, prompt
// re-enqueued on the same dedup key). Infrastructure retries are bounded per
// round: after respawnCap first_token_stall retries the task stops as an
// explicit infra failure (status failed, NOT pending_approval / Needs Human)
// and the ledger says no VERDICT landed.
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

	// Below the infra cap more stalls keep re-issuing the same round.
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
		if got := taskCol(t, pool, "sr", "status"); got != "review" {
			t.Fatalf("status after respawn %d = %q, want review (never parked)", i, got)
		}
	}
	// The next stall exhausts the per-round infra retry budget: the task
	// stops explicitly as infrastructure failure, never as Needs Human.
	execOK(t, pool, `UPDATE agents SET started_at = NOW() - interval '31 minutes' WHERE id = 'reviewer-sr-r4'`)
	if err := watchdogPass(ctx, pool, 30*time.Minute, 10*time.Minute, 3, "sess", nil, parkFanout{}); err != nil {
		t.Fatalf("watchdogPass cap: %v", err)
	}
	if got := taskCol(t, pool, "sr", "status"); got != "failed" {
		t.Fatalf("status after infra cap = %q, want failed (distinct from Needs Human)", got)
	}
	// The retire card names the infra stop (MAQ-428) — never a re-arm.
	if n := count(t, pool, `SELECT COUNT(*) FROM agent_outbox
		WHERE agent_id='pipeline' AND content->>'text' LIKE '🆘 Reviewer silent — retired; stopped as an infrastructure failure — %'`); n != 1 {
		t.Fatalf("infra-stop retire notes with the right action = %d, want 1", n)
	}
	if got := taskCol(t, pool, "sr", "review_rounds"); got != "1" {
		t.Fatalf("review_rounds after repeated stalls = %q, want 1 (rounds were never infra currency)", got)
	}
	var stopNote string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context WHERE task_id='sr' AND kind='verdict' ORDER BY id DESC LIMIT 1
	`).Scan(&stopNote); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stopNote, "infrastructure") || !strings.Contains(stopNote, "no VERDICT") {
		t.Fatalf("infra stop note = %q, want explicit infra reason + no VERDICT", stopNote)
	}
	// All stalls sit on the round-1 prefix but none spend the true-freeze budget.
	n, err := CountFreezeRetires(ctx, pool, "sr", "watchdog: reviewer frozen (round 1)")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("round-1 budget = %d, want 0 (first_token_stall never spends it)", n)
	}
	if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("dispatchPass after infra stop: %v", err)
	}
	if got := taskCol(t, pool, "sr", "status"); got != "failed" {
		t.Fatalf("status after post-stop dispatch = %q, want failed (no respawn)", got)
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

// TestReviewerStallReuseRound_SilentSuccessClearsStall: a turn-ended (silent
// success) reviewer after a stall is a completed reviewer leg, not another
// infra retry — the next spawn starts a genuine new round.
func TestReviewerStallReuseRound_SilentSuccessAfterStall(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "rs", "uuid-rs", "/tmp/wt")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 1 WHERE id = 'rs'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ('rs', 'reviewer-rs-r1', 'observation', 'watchdog: reviewer frozen (round 1) — x', 'first_token_stall')
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ('rs', 'reviewer-rs-r2', 'observation', 'watchdog: reviewer turn-ended without a verdict (round 1) — x', 'silent_success')
	`)
	if _, reuse, err := reviewerStallReuseRound(ctx, pool, "rs"); err != nil || reuse {
		t.Fatalf("stall then silent success: reuse = %v (err %v), want false", reuse, err)
	}
}

// TestParkVerdictDiagnosis_NewestParkNoteWins: an old VERDICT from a prior
// episode cannot explain a later no-verdict park/stop note.
func TestParkVerdictDiagnosis_NewestParkNoteWins(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "pv", "uuid-pv", "/tmp/wt")
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('pv', 'reviewer-pv-r1', 'verdict', 'VERDICT: request_changes')
	`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content)
		VALUES ('pv', 'verdict', 'watchdog: reviewer frozen (round 2) — infrastructure stop — no VERDICT landed')
	`)
	if got := ParkVerdictDiagnosis(ctx, pool, "pv"); !strings.Contains(got, "no VERDICT") {
		t.Fatalf("diagnosis = %q, want no VERDICT (newer park note)", got)
	}
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('pv', 'reviewer-pv-r3', 'verdict', 'VERDICT: approve')
	`)
	if got := ParkVerdictDiagnosis(ctx, pool, "pv"); got != "VERDICT: approve" {
		t.Fatalf("diagnosis = %q, want VERDICT: approve", got)
	}
}

// TestVerdictPass_DiscardsLateVerdictAfterFirstTokenGiveUp is the MAQ-374
// regression: a reviewer whose sidecar declared the first-token stall FINAL
// may still emit a late verdict from the abandoned request. That verdict must
// neither count as a review round nor park the task at the round cap. The
// leg retires as the same infra class the watchdog uses, and dispatch
// re-issues the SAME round.
func TestVerdictPass_DiscardsLateVerdictAfterFirstTokenGiveUp(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "fg", "uuid-fg", "/tmp/wt-fg")
	seedReviewer(t, pool, "reviewer-fg", "fg")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 3 WHERE id = 'fg'`)

	// The sidecar's give-up observation, then the model finally answers (the
	// reported 19:16 stall → 19:18 request_changes pair). The transcript
	// growth AFTER the observation is exactly the late-token shape.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause, created_at)
		VALUES ('fg', 'reviewer-fg', 'observation', $1, $2, NOW() - interval '1 minute')
	`, "first-token stall: no transcript activity within 2m after drive — the model never emitted a first token; driver cannot interrupt an in-flight request — no in-place retry possible; "+FirstTokenStallGiveUpClause, CauseFirstTokenStall)
	execOK(t, pool, `UPDATE agents SET last_transcript_at = NOW() WHERE id = 'reviewer-fg'`)
	execOK(t, pool, `
		INSERT INTO agent_outbox (agent_id, content)
		VALUES ('reviewer-fg', '{"text":"1) tests missing\nVERDICT: request_changes\n"}'::jsonb)
	`)

	// The give-up stays authoritative despite the late outbox/transcript.
	if stalled, err := AgentStalledBeforeFirstToken(ctx, pool, "reviewer-fg"); err != nil || !stalled {
		t.Fatalf("late output after give-up: stalled = %v (err %v), want true", stalled, err)
	}

	if err := verdictPass(ctx, pool, nil, parkFanout{}, 3, "sess", nil); err != nil {
		t.Fatalf("verdictPass: %v", err)
	}
	if got := taskCol(t, pool, "fg", "status"); got != "review" {
		t.Fatalf("status after late verdict = %q, want review (never parked on the round cap)", got)
	}
	if got := taskCol(t, pool, "fg", "review_rounds"); got != "3" {
		t.Fatalf("review_rounds after late verdict = %q, want 3 (no round burned)", got)
	}
	if n := count(t, pool, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='fg' AND kind='verdict' AND content LIKE 'VERDICT: request_changes%'
	`); n != 0 {
		t.Fatalf("request_changes verdict rows = %d, want 0 (late abandoned output discarded)", n)
	}
	if got := agentStatus(t, pool, "reviewer-fg"); got != "dead" {
		t.Fatalf("stalled reviewer status = %q, want dead (retired as infra, not left to emit verdicts)", got)
	}

	// Dispatch re-issues round 3: the stall retire is the same ledger shape
	// the watchdog writes, so reviewerStallReuseRound pins the round.
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := dispatchPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if got := taskCol(t, pool, "fg", "review_rounds"); got != "3" {
		t.Fatalf("review_rounds after re-dispatch = %q, want 3 (same round re-issued)", got)
	}
	if n := count(t, pool, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE agent_id = 'reviewer-fg-r2' AND external_msg_id = 'review:fg:3'
	`); n != 1 {
		t.Fatalf("re-issued review prompt rows = %d, want 1 on round 3", n)
	}
}
