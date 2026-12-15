package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func fixerGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// fixerRepo creates a clone whose task branch is either exactly at
// origin/main (the MAQ-365 shape: changes_requested with nothing delivered)
// or one real commit ahead (a reviewable/fixable artifact).
func fixerRepo(t *testing.T, withCommit bool) string {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	src := filepath.Join(root, "src")
	work := filepath.Join(root, "work")

	fixerGit(t, root, "init", "--bare", remote)
	fixerGit(t, root, "init", "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixerGit(t, src, "add", "base.txt")
	fixerGit(t, src, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "base")
	fixerGit(t, src, "remote", "add", "origin", remote)
	fixerGit(t, src, "push", "-u", "origin", "main")
	fixerGit(t, src, "symbolic-ref", "HEAD", "refs/heads/main")
	fixerGit(t, root, "clone", remote, work)
	fixerGit(t, work, "checkout", "-b", "task/fix", "origin/main")
	if withCommit {
		if err := os.WriteFile(filepath.Join(work, "work.txt"), []byte("work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		fixerGit(t, work, "add", "work.txt")
		fixerGit(t, work, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "work")
	}
	return work
}

// seedFixerTask creates the changes_requested + request_changes verdict shape
// the fixer pass reads, including the verdict author's findings text.
func seedFixerTask(t *testing.T, pool *pgxpool.Pool, taskID, worktree string) {
	t.Helper()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, review_rounds, metadata)
		VALUES ($1, $2, 'changes_requested', $3, 1, $4::jsonb)
	`, taskID, "task "+taskID, worktree, `{"ticket_issue_id":"uuid-`+taskID+`"}`)
	reviewer := "reviewer-" + taskID
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		                    runner_type, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ($1, 'sess', $1, 'reviewer', $2, 'dead',
		        'pi', $3, $1, NOW(), NOW(), FALSE)
	`, reviewer, taskID, worktree)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'verdict', 'VERDICT: request_changes')
	`, taskID, reviewer)
	execOK(t, pool, `
		INSERT INTO agent_outbox (agent_id, content)
		VALUES ($1, '{"text":"1) the implementation is missing\nVERDICT: request_changes\n"}'::jsonb)
	`, reviewer)
}

// An empty fix branch is re-queued before a fixer is minted: implementation
// gets a fresh attempt and no fixer/review round is spent on a zero diff.
func TestFixerDelivery_EmptyBranchRedispatches(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	work := fixerRepo(t, false)
	seedFixerTask(t, pool, "fd-empty", work)

	sp := &fakeSpawner{t: t, pool: pool}
	if err := fixerPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0 on an empty fix branch", len(sp.spawns))
	}
	if got := taskCol(t, pool, "fd-empty", "status"); got != "ready" {
		t.Fatalf("task status = %q, want ready", got)
	}
	if n := count(t, pool, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'fd-empty' AND kind = 'observation'
		  AND content LIKE 'pipeline: no delivered artifact%'
	`); n != 1 {
		t.Fatalf("delivery observations = %d, want 1", n)
	}
	if n := count(t, pool, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'fd-empty' AND kind = 'fix'
	`); n != 0 {
		t.Fatalf("fix rows = %d, want 0 (no fixer episode)", n)
	}
}

// Repeated empty fix branches park needs-human instead of re-dispatching
// forever, using the shared no-artifact budget.
func TestFixerDelivery_EmptyBranchParksAtCap(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	work := fixerRepo(t, false)
	seedFixerTask(t, pool, "fd-cap", work)
	for i := 0; i < noArtifactRedispatchCap; i++ {
		execOK(t, pool, `
			INSERT INTO task_context (task_id, kind, content)
			VALUES ('fd-cap', 'observation', $1)
		`, noArtifactLedgerPrefix+" (prior re-dispatch)")
	}

	sp := &fakeSpawner{t: t, pool: pool}
	if err := fixerPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0 at the empty-delivery cap", len(sp.spawns))
	}
	if got := taskCol(t, pool, "fd-cap", "status"); got != "pending_approval" {
		t.Fatalf("task status = %q, want pending_approval", got)
	}
	if n := count(t, pool, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'fd-cap' AND kind = 'verdict'
		  AND content LIKE 'VERDICT: request_changes — pipeline: no delivered artifact%'
	`); n != 1 {
		t.Fatalf("park verdict rows = %d, want 1", n)
	}
}

// A branch with a real delivered artifact keeps the normal fixer path.
func TestFixerDelivery_DeliveredBranchSpawns(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	work := fixerRepo(t, true)
	seedFixerTask(t, pool, "fd-delivered", work)

	sp := &fakeSpawner{t: t, pool: pool}
	if err := fixerPass(ctx, pool, nil, sp, 10*time.Minute); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 for a delivered branch", len(sp.spawns))
	}
	if sp.spawns[0].Role != fixerRole {
		t.Fatalf("spawned role = %q, want %q", sp.spawns[0].Role, fixerRole)
	}
	if got := taskCol(t, pool, "fd-delivered", "status"); got != "changes_requested" {
		t.Fatalf("task status = %q, want changes_requested (episode armed)", got)
	}
	if n := count(t, pool, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'fd-delivered' AND kind = 'fix'
	`); n != 1 {
		t.Fatalf("fix rows = %d, want 1", n)
	}
}
