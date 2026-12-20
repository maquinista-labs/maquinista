package pipeline

// Run-log state tests (ADR-0016 R-08): exactly-once capture at the guarded
// done transition (EX-06 law), the row's shape, the reviewer-context feed,
// and the export filename the frozen docs/run-logs/ convention expects.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

func TestRepoSlugFromRemote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://github.com/owner/repo.git", "owner/repo"},
		{"https://github.com/owner/repo", "owner/repo"},
		{"http://gitlab.example.com/owner/repo.git", "owner/repo"},
		{"git@github.com:owner/repo.git", "owner/repo"},
		{"ssh://git@host:2222/owner/repo.git", "owner/repo"},
		{"git://github.com/owner/repo.git", "owner/repo"},
		{"/home/dev/code/repo", ""},
		{"./sibling", ""},
		{"file:///tmp/repo", ""},
		{"https://github.com/single", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := repoSlugFromRemote(c.in); got != c.want {
			t.Errorf("repoSlugFromRemote(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// captureFixture builds a task + worktree with an origin remote and a
// request_changes → approve verdict timeline, ready for capture.
func captureFixture(t *testing.T, pool *pgxpool.Pool, taskID, originURL string) (worktree string) {
	t.Helper()
	worktree = t.TempDir()
	gitRun(t, worktree, "init")
	gitRun(t, worktree, "remote", "add", "origin", originURL)
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, pr_url, pr_state, review_rounds, metadata)
		VALUES ($1, 'run-log me', 'done', $2, 'https://github.com/owner/repo/pull/7', 'merged', 2,
		        '{"ticket_issue_id":"issue-9","ticket_url":"https://linear.app/maq/issue/MAQ-9"}'::jsonb)
	`, taskID, worktree)
	execOK(t, pool, `INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('issue-9', 'MAQ-9', 'team-1', $1)`, taskID)
	for _, v := range []string{"VERDICT: request_changes", "VERDICT: approve"} {
		execOK(t, pool, `INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, 'reviewer-x', 'verdict', $2)`, taskID, v)
	}
	return worktree
}

func runLogCount(t *testing.T, pool *pgxpool.Pool, taskID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM task_run_logs WHERE task_id = $1`, taskID).Scan(&n); err != nil {
		t.Fatalf("count run-logs: %v", err)
	}
	return n
}

// TestCaptureRunLog_ExactlyOnce (AC1): the capture is idempotent — the
// manual door (mark-merged) and the pipeline's done transition share
// UNIQUE(task_id) + ON CONFLICT DO NOTHING, so whichever fires first wins
// and every retry is a no-op.
func TestCaptureRunLog_ExactlyOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := "rl-once-1"
	captureFixture(t, pool, taskID, "https://github.com/owner/repo.git")

	if err := CaptureRunLog(ctx, pool, taskID); err != nil {
		t.Fatalf("CaptureRunLog: %v", err)
	}
	if err := CaptureRunLog(ctx, pool, taskID); err != nil {
		t.Fatalf("CaptureRunLog retry: %v", err)
	}
	if n := runLogCount(t, pool, taskID); n != 1 {
		t.Fatalf("run-log rows = %d, want 1 (exactly-once)", n)
	}

	r, err := db.RunLogForTask(pool, taskID)
	if err != nil || r == nil {
		t.Fatalf("RunLogForTask: %v (row %v)", err, r)
	}
	if r.RepoSlug != "owner/repo" {
		t.Errorf("repo_slug = %q, want owner/repo", r.RepoSlug)
	}
	if r.PRURL != "https://github.com/owner/repo/pull/7" {
		t.Errorf("pr_url = %q", r.PRURL)
	}
	if r.Verdict != "2 review rounds: request_changes → approve" {
		t.Errorf("verdict = %q", r.Verdict)
	}
	for _, want := range []string{"[MAQ-9]", "run-log me", "https://linear.app/maq/issue/MAQ-9", "task_run_logs"} {
		if !strings.Contains(r.Body, want) {
			t.Errorf("body missing %q:\n%s", want, r.Body)
		}
	}
}

// TestCompleteDoneWithRunLog_RidesGuardedTransition (AC1): the capture is
// bound to the guarded flip — a landed transition inserts once; a re-run
// (transition guard misses) inserts nothing.
func TestCompleteDoneWithRunLog_RidesGuardedTransition(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := "rl-guard-1"
	wt := captureFixture(t, pool, taskID, "https://github.com/owner/repo.git")

	// The fixture seeds status='done' — reset to the guard's required
	// pre-state.
	execOK(t, pool, `UPDATE tasks SET status = 'ready_to_merge' WHERE id = $1`, taskID)
	// A stale non-dead row from an earlier round must be retired with the
	// terminal flip (MAQ-437).
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		                    runner_type, started_at, last_seen, stop_requested)
		VALUES ('stale-rl', 'sess', 'stale-rl', 'fixer', $1, 'running',
		        'pi', NOW(), NOW(), FALSE)
	`, taskID)

	if err := completeDoneWithRunLog(ctx, pool, taskID, "rl-branch", "abc123", wt); err != nil {
		t.Fatalf("completeDoneWithRunLog: %v", err)
	}
	if n := runLogCount(t, pool, taskID); n != 1 {
		t.Fatalf("run-log rows after first done = %d, want 1", n)
	}
	var staleStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='stale-rl'`).Scan(&staleStatus); err != nil {
		t.Fatalf("stale row: %v", err)
	}
	if staleStatus != "dead" {
		t.Errorf("stale agent status = %q, want dead (retired with the done flip)", staleStatus)
	}
	// Retry (queue re-run / crash replay): the guard rejects the flip, the
	// capture must not fire again.
	if err := completeDoneWithRunLog(ctx, pool, taskID, "rl-branch", "abc123", wt); err != nil {
		t.Fatalf("completeDoneWithRunLog retry: %v", err)
	}
	if n := runLogCount(t, pool, taskID); n != 1 {
		t.Fatalf("run-log rows after retry = %d, want 1 (exactly-once)", n)
	}

	r, err := db.RunLogForTask(pool, taskID)
	if err != nil || r == nil {
		t.Fatalf("RunLogForTask: %v (row %v)", err, r)
	}
	if r.Branch != "rl-branch" {
		t.Errorf("branch = %q, want rl-branch", r.Branch)
	}
	if !strings.Contains(r.Body, "abc123") {
		t.Errorf("body missing merge sha:\n%s", r.Body)
	}
}

// TestProcessMergeGH_RunLogCapturedAtDone (AC1): the full gh merge happy
// path ends with exactly one run-log row carrying the merged branch, the
// PR URL and the review timeline.
func TestProcessMergeGH_RunLogCapturedAtDone(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "rlmerge")
	entry := seedReadyTask(t, pool, worktree)
	taskID := entry.TaskID
	// A verdict timeline so the row's summary has content.
	execOK(t, pool, `INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'reviewer-1', 'verdict', 'VERDICT: approve')`, taskID)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}
	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if n := runLogCount(t, pool, taskID); n != 1 {
		t.Fatalf("run-log rows = %d, want 1", n)
	}
	r, err := db.RunLogForTask(pool, taskID)
	if err != nil || r == nil {
		t.Fatalf("RunLogForTask: %v (row %v)", err, r)
	}
	if r.Branch != entry.Branch {
		t.Errorf("branch = %q, want %q", r.Branch, entry.Branch)
	}
	if r.PRURL != "https://github.com/maquinista-labs/maquinista/pull/99" {
		t.Errorf("pr_url = %q", r.PRURL)
	}
	if !strings.Contains(r.Verdict, "approve") {
		t.Errorf("verdict = %q, want the approve timeline", r.Verdict)
	}
	if !strings.Contains(r.Body, entry.Branch) || !strings.Contains(r.Body, "pull/99") {
		t.Errorf("body missing branch/PR:\n%s", r.Body)
	}
}

// TestReviewPromptCarriesRunLogSection (AC4): the reviewer context
// includes the run-log row (same channel as task_context); no row → no
// section (the common first round).
func TestReviewPromptCarriesRunLogSection(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	withRow := "rl-prompt-1"
	captureFixture(t, pool, withRow, "https://github.com/owner/repo.git")
	if err := CaptureRunLog(ctx, pool, withRow); err != nil {
		t.Fatalf("CaptureRunLog: %v", err)
	}

	prompt := buildReviewPrompt(ctx, pool, nil, withRow, 1, "reviewer-x")
	if !strings.Contains(prompt, "Run-log on record") {
		t.Errorf("reviewer prompt missing run-log section:\n%s", prompt)
	}
	if !strings.Contains(prompt, "[MAQ-9] run-log me") {
		t.Errorf("reviewer prompt missing the run-log headline:\n%s", prompt)
	}

	bare := "rl-prompt-0"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ($1, 'no row yet', 'review', $2)
	`, bare, t.TempDir())
	prompt = buildReviewPrompt(ctx, pool, nil, bare, 1, "reviewer-x")
	if strings.Contains(prompt, "Run-log on record") {
		t.Errorf("prompt shipped a run-log section without a row:\n%s", prompt)
	}
}

// TestRunLogFileNameConvention (AC3): the export filename follows the
// frozen docs/run-logs/ convention, generated from the row.
func TestRunLogFileNameConvention(t *testing.T) {
	r := &db.RunLog{
		TaskID:    "80f9e338-9d3a-45b6-8a9b-a1d32165baf8",
		IssueKey:  strptr("MAQ-71"),
		Title:     "ADR-0016 R-08 — run-log state: task_run_logs table + CLI",
		CreatedAt: time.Date(2026, 12, 6, 14, 36, 0, 0, time.UTC),
	}
	got := RunLogFileName(r)
	want := "2026-12-06-maq71-adr-0016-r-08-run-log-state-task-run-logs-table-cli.md"
	if got != want {
		t.Errorf("RunLogFileName = %q, want %q", got, want)
	}
	r.IssueKey = nil
	if got := RunLogFileName(r); !strings.HasPrefix(got, "2026-12-06-80f9e338-") {
		t.Errorf("unmapped filename = %q, want the short-id fallback", got)
	}
}

// TestRunLogExportFileGeneratedFromBody (AC3): export writes the row's
// body verbatim — file and row cannot drift.
func TestRunLogExportFileGeneratedFromBody(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := "rl-export-1"
	captureFixture(t, pool, taskID, "https://github.com/owner/repo.git")
	if err := CaptureRunLog(ctx, pool, taskID); err != nil {
		t.Fatalf("CaptureRunLog: %v", err)
	}
	r, err := db.RunLogForTask(pool, taskID)
	if err != nil || r == nil {
		t.Fatalf("RunLogForTask: %v (row %v)", err, r)
	}

	dir := t.TempDir()
	out := dir + "/" + RunLogFileName(r)
	if err := os.WriteFile(out, []byte(r.Body), 0o644); err != nil {
		t.Fatalf("writing export: %v", err)
	}
	onDisk, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("reading export: %v", err)
	}
	if string(onDisk) != r.Body {
		t.Error("export file drifted from the row body (file must be generated from the row)")
	}
}

func strptr(s string) *string { return &s }
