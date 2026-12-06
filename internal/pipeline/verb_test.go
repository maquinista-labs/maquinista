// MAQ-94 regression tests: the completion verb must be reachable from an
// agent's first shell. Two legs, both pinned here on the prompt side (the
// spawn side — pane PATH/MAQUINISTA_DONE — is pinned in
// internal/agentspawn):
//
//   - every prompt that names the done verb (fix briefing, comment-reround
//     briefing, completion nudge) names the ABSOLUTE worktree path when the
//     task worktree carries scripts/maquinista-done;
//   - the bare command name remains the fallback when it does not (foreign
//     repos, missing worktree) — the verb protocol itself is untouched
//     (ADR-0008).
package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// realWorktree materializes a maquinista-shaped worktree: scripts/ with a
// runnable maquinista-done.
func realWorktree(t *testing.T) string {
	t.Helper()
	wt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wt, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "scripts", "maquinista-done"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return wt
}

func TestTaskDoneScript(t *testing.T) {
	wt := realWorktree(t)
	if got := TaskDoneScript(wt); got != filepath.Join(wt, "scripts", "maquinista-done") {
		t.Errorf("TaskDoneScript = %q, want the absolute script path", got)
	}
	// Honesty guard: an empty worktree or an absent script must NOT render
	// an absolute path pointing at nothing.
	if got := TaskDoneScript(""); got != "" {
		t.Errorf("TaskDoneScript(\"\") = %q, want empty", got)
	}
	if got := TaskDoneScript(t.TempDir()); got != "" {
		t.Errorf("TaskDoneScript(worktree without script) = %q, want empty", got)
	}
}

// The fix briefing names the absolute verb when the worktree carries it —
// end-to-end through fixerPass (the spawn + prompt-enqueue path).
func TestFixerPromptNamesAbsoluteDoneVerb(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	wt := realWorktree(t)
	seedFixEpisode(t, pool, "v1", "uuid-v1", wt, 1)

	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	var prompt string
	if err := pool.QueryRow(ctx, `SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id='fixer-v1' AND external_msg_id='fix:v1:1'`).Scan(&prompt); err != nil {
		t.Fatalf("fix prompt row: %v", err)
	}
	want := filepath.Join(wt, "scripts", "maquinista-done") + " v1"
	if !strings.Contains(prompt, want) {
		t.Fatalf("fix prompt = %q, want the absolute done verb %q", prompt, want)
	}
}

// The bare verb stays the fallback when the worktree has no script — the
// prompt must never name a path that does not exist.
func TestFixerPromptBareVerbFallback(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedFixEpisode(t, pool, "v2", "uuid-v2", "/tmp/wt-v2-does-not-exist", 1)

	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	var prompt string
	if err := pool.QueryRow(ctx, `SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id='fixer-v2' AND external_msg_id='fix:v2:1'`).Scan(&prompt); err != nil {
		t.Fatalf("fix prompt row: %v", err)
	}
	if !strings.Contains(prompt, "maquinista-done v2") {
		t.Fatalf("fix prompt = %q, want the bare done verb fallback", prompt)
	}
	if strings.Contains(prompt, "/tmp/wt-v2-does-not-exist/scripts") {
		t.Fatalf("fix prompt = %q, must not name a nonexistent script path", prompt)
	}
}

// The completion nudge names the absolute verb for implementor/fixer rounds
// (the implementor phase's leg shares FireNudge with the review legs).
func TestNudgeNamesAbsoluteDoneVerb(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	wt := realWorktree(t)
	seedFixEpisode(t, pool, "v3", "uuid-v3", wt, 1)
	seedFixer(t, pool, "fixer-v3", "v3")
	execOK(t, pool, `
		UPDATE agents
		SET started_at = NOW() - interval '40 minutes',
		    last_turn_end_at = NOW() - interval '2 minutes',
		    last_transcript_at = NOW() - interval '7 minutes'
		WHERE id = 'fixer-v3'
	`)

	if err := nudgePass(ctx, pool, 30*time.Minute, 10*time.Minute); err != nil {
		t.Fatalf("nudgePass: %v", err)
	}
	var prompt string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'prompt' FROM agent_inbox WHERE agent_id='fixer-v3'
	`).Scan(&prompt); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(wt, "scripts", "maquinista-done") + " v3"
	if !strings.Contains(prompt, want) {
		t.Fatalf("nudge prompt = %q, want the absolute done verb %q", prompt, want)
	}
}

// Reviewer nudges keep the VERDICT-line contract — the verdict is not a
// script, no path belongs there.
func TestNudgeReviewerKeepsVerdictContract(t *testing.T) {
	body := NudgePrompt("reviewer", "t1", "/some/scripts/maquinista-done")
	if !strings.Contains(body, "VERDICT:") || strings.Contains(body, "/some/scripts") {
		t.Fatalf("reviewer nudge = %q, want the VERDICT contract without a script path", body)
	}
}

// The comment-triggered reround briefing carries the same absolute verb.
func TestCommentRoundFixPromptAbsoluteVerb(t *testing.T) {
	wt := realWorktree(t)
	verb := filepath.Join(wt, "scripts", "maquinista-done")
	body := commentRoundFixPromptBody("v4", 2, "human", "please fix X", "1) finding", verb)
	if !strings.Contains(body, verb+" v4") {
		t.Fatalf("reround prompt = %q, want the absolute done verb", body)
	}
	// And the bare fallback when unresolved.
	body = commentRoundFixPromptBody("v4", 2, "human", "please fix X", "", "maquinista-done")
	if !strings.Contains(body, "maquinista-done v4") {
		t.Fatalf("reround prompt = %q, want the bare verb fallback", body)
	}
}
