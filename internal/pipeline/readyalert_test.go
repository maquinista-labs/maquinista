package pipeline

// Ready-to-merge silence belt tests (MAQ-318). Each scenario seeds real
// rows in a disposable Postgres (testPool) and drives readyNoPRAlertPass,
// asserting the Pipeline-topic note via agent_outbox rows of the synthetic
// pipeline agent and the dedup markers via task_context.

import (
	"context"
	"strings"
	"testing"
)

// TestReadyNoPRAlert_FiresPastBound: a task stuck ready_to_merge with no
// pr_url past the bound gets exactly one ⏳ note, task-stamped in the
// outbox content (reply-commentable, MAQ-24).
func TestReadyNoPRAlert_FiresPastBound(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// A stuck task: ready_to_merge, no PR, intent created 16 minutes ago.
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('rna-1', '[MAQ-293] stuck ready task', 'ready_to_merge')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, created_at)
		VALUES ('rna-1', 'open_pr', NOW() - interval '16 minutes')`)

	// A healthy control: same state but the intent is 2 minutes old.
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('rna-2', '[MAQ-293] fresh ready task', 'ready_to_merge')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, created_at)
		VALUES ('rna-2', 'open_pr', NOW() - interval '2 minutes')`)

	// A PR-carrying control: past the bound but pr_url recorded — never
	// alerts (that task is visible to the merge queue).
	execOK(t, pool, `INSERT INTO tasks (id, title, status, pr_url, pr_state)
		VALUES ('rna-3', '[MAQ-293] linked task', 'ready_to_merge',
			'https://github.com/o/r/pull/105', 'open')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, created_at)
		VALUES ('rna-3', 'open_pr', NOW() - interval '30 minutes')`)

	if err := readyNoPRAlertPass(ctx, pool); err != nil {
		t.Fatalf("readyNoPRAlertPass: %v", err)
	}

	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_outbox
		WHERE agent_id = $1 AND content->>'text' LIKE '⏳%'`, NotifyAgentID).
		Scan(&n); err != nil {
		t.Fatalf("count notes: %v", err)
	}
	if n != 1 {
		t.Fatalf("⏳ notes = %d, want exactly 1 (the stuck task only)", n)
	}
	var text, taskID string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'text', content->>'task_id' FROM agent_outbox
		WHERE agent_id = $1 AND content->>'text' LIKE '⏳%'`, NotifyAgentID).
		Scan(&text, &taskID); err != nil {
		t.Fatalf("note: %v", err)
	}
	if taskID != "rna-1" {
		t.Fatalf("note task_id = %q, want rna-1", taskID)
	}
	if !strings.Contains(text, "set-pr") || !strings.Contains(text, "rna-1") {
		t.Fatalf("note text lacks the actionable path: %q", text)
	}

	// The claim marker exists for the stint's anchor.
	var markers int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'rna-1' AND kind = 'readynopr'`).Scan(&markers); err != nil {
		t.Fatalf("markers: %v", err)
	}
	if markers != 1 {
		t.Fatalf("readynopr markers = %d, want 1", markers)
	}
}

// TestReadyNoPRAlert_ExactlyOncePerStint: a second pass over the same stint
// stays silent; a new stint (fresh intent → fresh anchor) re-arms.
func TestReadyNoPRAlert_ExactlyOncePerStint(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('rna-4', '[MAQ-318] re-arm task', 'ready_to_merge')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, created_at)
		VALUES ('rna-4', 'open_pr', NOW() - interval '20 minutes')`)

	for i := 0; i < 3; i++ {
		if err := readyNoPRAlertPass(ctx, pool); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'rna-4'`, NotifyAgentID).
		Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("notes for rna-4 = %d, want 1 across three passes", n)
	}

	// New stint: the task re-enters ready_to_merge with a FRESH intent.
	execOK(t, pool, `UPDATE task_outbox SET status='done', done_at=NOW()
		WHERE task_id='rna-4'`)
	execOK(t, pool, `UPDATE tasks SET status='review' WHERE id='rna-4'`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, created_at)
		VALUES ('rna-4', 'open_pr', NOW() - interval '16 minutes')`)
	execOK(t, pool, `UPDATE tasks SET status='ready_to_merge', pr_url=NULL, pr_state=NULL
		WHERE id='rna-4'`)

	if err := readyNoPRAlertPass(ctx, pool); err != nil {
		t.Fatalf("re-arm pass: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'rna-4'`, NotifyAgentID).
		Scan(&n); err != nil {
		t.Fatalf("count after re-arm: %v", err)
	}
	if n != 2 {
		t.Fatalf("notes for rna-4 = %d, want 2 (re-armed on the new stint)", n)
	}
}

// TestReadyNoPRAlert_FallbackAnchors: no intent (a foreign flip / pre-051
// row) — the anchor falls back to the newest non-marker context row, and to
// task creation when there is no context at all.
func TestReadyNoPRAlert_FallbackAnchors(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// (a) Context-anchored: flipped foreign, but a verdict row 20 min old.
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('rna-5', '[MAQ-280] foreign flip', 'ready_to_merge')`)
	execOK(t, pool, `INSERT INTO task_context (task_id, kind, content, created_at)
		VALUES ('rna-5', 'verdict', 'VERDICT: approve', NOW() - interval '20 minutes')`)
	// A readynopr marker for a DIFFERENT anchor must not block it.
	execOK(t, pool, `INSERT INTO task_context (task_id, kind, content, created_at)
		VALUES ('rna-5', 'readynopr', '2026-01-01 00:00:00+00', NOW() - interval '25 minutes')`)

	// (b) Creation-anchored: no context rows at all; created 30 min ago.
	execOK(t, pool, `INSERT INTO tasks (id, title, status, created_at)
		VALUES ('rna-6', '[MAQ-321] no context task', 'ready_to_merge',
			NOW() - interval '30 minutes')`)

	if err := readyNoPRAlertPass(ctx, pool); err != nil {
		t.Fatalf("pass: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_outbox
		WHERE agent_id = $1 AND content->>'text' LIKE '⏳%'
		      AND content->>'task_id' IN ('rna-5','rna-6')`, NotifyAgentID).
		Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("fallback notes = %d, want 2 (both fallback anchors alert)", n)
	}
}
