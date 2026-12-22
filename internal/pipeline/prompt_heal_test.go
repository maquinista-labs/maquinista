package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestPromptHeal_ExhaustsAndAlerts is the MAQ-462 repro: the prompt insert is
// suppressed, so every pass sees the same gap. The heal attempts exactly three
// times, then stops and leaves an explicit stuck alert — never a fourth heal.
func TestPromptHeal_ExhaustsAndAlerts(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "th", "uuid-h", "/tmp/wt-th")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 1 WHERE id = 'th'`)
	seedReviewer(t, pool, "reviewer-th", "th")
	execOK(t, pool, `UPDATE agents SET spawned_round = 1 WHERE id = 'reviewer-th'`)
	installReviewPromptFailure(t, pool)

	for i := 0; i < 3; i++ {
		if err := promptPass(ctx, pool, nil); err != nil {
			t.Fatalf("promptPass %d: %v", i+1, err)
		}
	}

	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='th' AND agent_id='reviewer-th' AND kind='prompt_heal'`); n != 3 {
		t.Fatalf("heal attempts = %d, want 3", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE agent_id='reviewer-th' AND external_msg_id='review:th:1'`); n != 0 {
		t.Fatalf("prompt rows = %d, want 0 (insert is suppressed)", n)
	}
	alert := promptHealAlert(t, pool, "th")
	if alert["stuck"] != true {
		t.Errorf("alert.stuck = %v, want true", alert["stuck"])
	}
	if alert["reason"] != "heal_exhausted" {
		t.Errorf("alert.reason = %v, want heal_exhausted", alert["reason"])
	}
	if alert["external_msg_id"] != "review:th:1" {
		t.Errorf("alert.external_msg_id = %v, want review:th:1", alert["external_msg_id"])
	}
	if alert["heals"] != float64(3) {
		t.Errorf("alert.heals = %v, want 3", alert["heals"])
	}
	if _, ok := alert["inbox_ids"].([]any); !ok {
		t.Errorf("alert.inbox_ids = %T, want an array", alert["inbox_ids"])
	}
	if _, ok := alert["key_rows"].([]any); !ok {
		t.Errorf("alert.key_rows = %T, want an array", alert["key_rows"])
	}

	// One more pass must not enqueue a fourth heal; the alert stays put.
	if err := promptPass(ctx, pool, nil); err != nil {
		t.Fatalf("promptPass 4: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='th' AND agent_id='reviewer-th' AND kind='prompt_heal'`); n != 3 {
		t.Fatalf("heal attempts after 4th pass = %d, want 3 (no 4th heal)", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE agent_id='reviewer-th' AND external_msg_id='review:th:1'`); n != 0 {
		t.Fatalf("prompt rows after 4th pass = %d, want 0", n)
	}
	if alert := promptHealAlert(t, pool, "th"); alert["reason"] != "heal_exhausted" {
		t.Fatalf("alert disappeared after parked pass: %v", alert)
	}
}

// TestPromptHeal_NamesConflictingInboxRow: the classic id mismatch — the
// global (origin_channel, external_msg_id) key belongs to an older reviewer,
// so EnqueueInbox collapses to a no-op for the live one. The alert must name
// the expected id and the row that actually holds it.
func TestPromptHeal_NamesConflictingInboxRow(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "tc", "uuid-c", "/tmp/wt-tc")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 1 WHERE id = 'tc'`)
	seedReviewer(t, pool, "reviewer-tc", "tc")
	execOK(t, pool, `UPDATE agents SET spawned_round = 1 WHERE id = 'reviewer-tc'`)
	execOK(t, pool, `INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		runner_type, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ('reviewer-old', 'sess', 'reviewer-old', 'reviewer', 'tc', 'dead',
		        'pi', '/tmp/wt', 'reviewer-old', NOW(), NOW(), FALSE)
		ON CONFLICT (id) DO NOTHING`)
	execOK(t, pool, `INSERT INTO agent_inbox (agent_id, from_kind, from_id, origin_channel, external_msg_id, content)
		VALUES ('reviewer-old', 'system', 'pipeline', 'task', 'review:tc:1', '{"type":"review"}'::jsonb)`)

	for i := 0; i < 3; i++ {
		if err := promptPass(ctx, pool, nil); err != nil {
			t.Fatalf("promptPass %d: %v", i+1, err)
		}
	}
	alert := promptHealAlert(t, pool, "tc")
	if alert["reason"] != "heal_exhausted" {
		t.Errorf("alert.reason = %v, want heal_exhausted", alert["reason"])
	}
	rows, _ := json.Marshal(alert["key_rows"])
	if !strings.Contains(string(rows), "reviewer-old:review:tc:1") {
		t.Errorf("alert.key_rows = %s, want the conflicting reviewer-old row", rows)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE agent_id='reviewer-tc' AND external_msg_id='review:tc:1'`); n != 0 {
		t.Fatalf("live reviewer prompt rows = %d, want 0 (key still owned by reviewer-old)", n)
	}
}

// TestPromptHeal_RoundSkewAlertsImmediately: a reviewer spawned against an
// older round can never be healed by the current round's prompt. It alerts on
// the first pass instead of looping three times.
func TestPromptHeal_RoundSkewAlertsImmediately(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "tk", "uuid-k", "/tmp/wt-tk")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 2 WHERE id = 'tk'`)
	seedReviewer(t, pool, "reviewer-tk", "tk")
	execOK(t, pool, `UPDATE agents SET spawned_round = 1 WHERE id = 'reviewer-tk'`)

	if err := promptPass(ctx, pool, nil); err != nil {
		t.Fatalf("promptPass: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='tk' AND kind='prompt_heal'`); n != 0 {
		t.Fatalf("heal attempts = %d, want 0 for a round-skewed reviewer", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE agent_id='reviewer-tk'`); n != 0 {
		t.Fatalf("prompt rows = %d, want 0 for a round-skewed reviewer", n)
	}
	alert := promptHealAlert(t, pool, "tk")
	if alert["reason"] != "round_skew" {
		t.Errorf("alert.reason = %v, want round_skew", alert["reason"])
	}
	if alert["external_msg_id"] != "review:tk:1" {
		t.Errorf("alert.external_msg_id = %v, want the leg's spawned round review:tk:1", alert["external_msg_id"])
	}
	if alert["task_round"] != float64(2) || alert["spawned_round"] != float64(1) {
		t.Errorf("alert rounds = task %v spawned %v, want 2/1", alert["task_round"], alert["spawned_round"])
	}
}

// TestPromptHeal_FreshSpawnResetsBudget: after a parked alert, a fresh
// reviewer row starts with no heal count and no inherited stuck flag.
func TestPromptHeal_FreshSpawnResetsBudget(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "tr", "uuid-r", "/tmp/wt-tr")
	execOK(t, pool, `UPDATE tasks SET review_rounds = 1 WHERE id = 'tr'`)
	seedReviewer(t, pool, "reviewer-tr", "tr")
	execOK(t, pool, `UPDATE agents SET spawned_round = 1 WHERE id = 'reviewer-tr'`)
	installReviewPromptFailure(t, pool)
	for i := 0; i < 3; i++ {
		if err := promptPass(ctx, pool, nil); err != nil {
			t.Fatalf("promptPass %d: %v", i+1, err)
		}
	}
	if alert := promptHealAlert(t, pool, "tr"); alert["reason"] != "heal_exhausted" {
		t.Fatalf("old reviewer did not park: %v", alert)
	}

	execOK(t, pool, `UPDATE agents SET status='dead' WHERE id='reviewer-tr'`)
	seedReviewer(t, pool, "reviewer-tr-r2", "tr")
	execOK(t, pool, `UPDATE agents SET spawned_round = 1 WHERE id = 'reviewer-tr-r2'`)
	if err := promptPass(ctx, pool, nil); err != nil {
		t.Fatalf("promptPass fresh: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='tr' AND agent_id='reviewer-tr-r2' AND kind='prompt_heal'`); n != 1 {
		t.Fatalf("fresh reviewer heal attempts = %d, want 1 (fresh budget)", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM tasks WHERE id='tr' AND metadata ? 'prompt_heal_stuck'`); n != 0 {
		t.Fatal("fresh reviewer inherited the previous leg's stuck alert")
	}
}

// TestEnqueueReviewPrompt_RepointsStaleKey: the spawn path must not leave a
// fresh reviewer starved because an old retired leg still owns the global
// prompt key.
func TestEnqueueReviewPrompt_RepointsStaleKey(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "tp", "uuid-p", "/tmp/wt-tp")
	seedReviewer(t, pool, "reviewer-tp", "tp")
	execOK(t, pool, `INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		runner_type, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ('reviewer-old', 'sess', 'reviewer-old', 'reviewer', 'tp', 'dead',
		        'pi', '/tmp/wt', 'reviewer-old', NOW(), NOW(), FALSE)`)
	execOK(t, pool, `INSERT INTO agent_inbox (agent_id, from_kind, from_id, origin_channel, external_msg_id, content)
		VALUES ('reviewer-old', 'system', 'pipeline', 'task', 'review:tp:1', '{"type":"review"}'::jsonb)`)

	if err := enqueueReviewPrompt(ctx, pool, nil, "reviewer-tp", "tp", 1); err != nil {
		t.Fatalf("enqueueReviewPrompt: %v", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE agent_id='reviewer-tp' AND external_msg_id='review:tp:1'`); n != 1 {
		t.Fatalf("fresh reviewer prompt rows = %d, want 1 (stale key repointed)", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE external_msg_id='review:tp:1'`); n != 1 {
		t.Fatalf("prompt key rows = %d, want 1", n)
	}
}

// installReviewPromptFailure makes every review-prompt insert fail. The heal
// records its attempt first (a separate row), so the gap is stable across
// passes exactly like the live suppression/conflict case.
func installReviewPromptFailure(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	execOK(t, pool, `
		CREATE OR REPLACE FUNCTION test_fail_review_prompt() RETURNS trigger AS $$
		BEGIN
		  IF NEW.external_msg_id LIKE 'review:%' THEN
		    RAISE EXCEPTION 'review prompt insert suppressed by test';
		  END IF;
		  RETURN NEW;
		END;
		$$ LANGUAGE plpgsql`)
	execOK(t, pool, `
		CREATE TRIGGER test_fail_review_prompt_ins
		BEFORE INSERT ON agent_inbox
		FOR EACH ROW EXECUTE FUNCTION test_fail_review_prompt()`)
}

func promptHealAlert(t *testing.T, pool *pgxpool.Pool, taskID string) map[string]any {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), `
		SELECT metadata->'prompt_heal_stuck' FROM tasks WHERE id = $1
	`, taskID).Scan(&raw); err != nil {
		t.Fatalf("stuck alert for %s: %v", taskID, err)
	}
	var alert map[string]any
	if err := json.Unmarshal(raw, &alert); err != nil {
		t.Fatalf("decode stuck alert: %v (raw %s)", err, raw)
	}
	return alert
}
