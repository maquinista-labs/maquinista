package pipeline

// Recovery transitions for a claim refused before any worktree existed
// (ADR-0016 R-03). The park note promises "fix the registry and requeue";
// these tests pin that the promise is kept: the requeue re-reads the
// registry, resolves the ticket's slug, provisions the worktree, and only
// then flips pending_approval → ready — atomically, so no ready+NUL-worktree
// state ever exists. Every failure must leave the task parked and name the
// remaining problem instead of looping.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// initRequeueRepo builds <tmp>/repo with a main branch and an origin/main
// ref, so SiblingDir lands inside the test's temp dir and the worktree the
// requeue provisions is cleaned up with it.
func initRequeueRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	run("config", "user.email", "test@maquinista")
	run("config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	sha := run("rev-parse", "HEAD")
	run("update-ref", "refs/remotes/origin/main", sha)
	return repo
}

// seedRefusedClaim parks a task the way a refused claim parks it: no
// worktree, plus whatever repo evidence the claim recorded.
func seedRefusedClaim(t *testing.T, pool *pgxpool.Pool, taskID, title string, meta map[string]any) {
	t.Helper()
	raw := "{}"
	if meta != nil {
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(b)
	}
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ($1, $2, 'pending_approval', NULL, $3::jsonb)
	`, taskID, title, raw)
}

func taskState(t *testing.T, pool *pgxpool.Pool, taskID string) (status string, worktree *string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT status, worktree_path FROM tasks WHERE id = $1`, taskID).Scan(&status, &worktree); err != nil {
		t.Fatalf("read task %s: %v", taskID, err)
	}
	return status, worktree
}

func observations(t *testing.T, pool *pgxpool.Pool, taskID string) string {
	t.Helper()
	var joined string
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(content, ' | '), '') FROM task_context WHERE task_id = $1`, taskID).Scan(&joined); err != nil {
		t.Fatalf("read observations %s: %v", taskID, err)
	}
	return joined
}

func TestIssueKeyFromTaskTitle(t *testing.T) {
	cases := map[string]string{
		"[MAQ-66] Per-task worktree provisioning": "MAQ-66",
		"[BRISA-101] thing":                       "BRISA-101",
		"no prefix":                               "",
		"[]":                                      "",
		"[":                                       "",
	}
	for in, want := range cases {
		if got := IssueKeyFromTaskTitle(in); got != want {
			t.Errorf("IssueKeyFromTaskTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

// RequeueParkedClaim's recovery paths share ONE Postgres container for the
// whole group (subtests, not separate top-level tests): the gate runs this
// package under -p 1 on a co-tenanted box, and a container per scenario
// churns dockerd/memory for no extra coverage. IDs are distinct per subtest
// so the shared pool cannot leak state between them.
func TestRequeueParkedClaim_Recovery(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// The whole point: a refused claim whose registry entry now exists must be
	// able to re-enter — provisioned, ready, with the path recorded in the same
	// transition and the recovery journaled.
	t.Run("provisions worktree", func(t *testing.T) {
		repo := initRequeueRepo(t)
		t.Setenv(ReposEnv, fmt.Sprintf(`{"fixture":{"path":%q}}`, repo))
		seedRefusedClaim(t, pool, "rq-prov", "[MAQ-901] thing", map[string]any{
			"ticket_issue_id": "issue-901", "issue_key": "MAQ-901", "repo_slug": "fixture",
		})

		out, err := RequeueParkedClaim(ctx, pool, "rq-prov", "otavio")
		if err != nil {
			t.Fatalf("RequeueParkedClaim: %v", err)
		}
		if !out.Provisioned || out.RepoSlug != "fixture" {
			t.Fatalf("outcome = %+v, want provisioned from fixture", out)
		}
		wantDir := SiblingDir(repo, "maq901")
		if out.WorktreePath != wantDir {
			t.Errorf("worktree = %q, want %q", out.WorktreePath, wantDir)
		}
		if _, err := os.Stat(filepath.Join(wantDir, ".git")); err != nil {
			t.Errorf("worktree not provisioned on disk: %v", err)
		}
		status, worktree := taskState(t, pool, "rq-prov")
		if status != "ready" {
			t.Errorf("status = %q, want ready", status)
		}
		if worktree == nil || *worktree != wantDir {
			t.Errorf("stored worktree = %v, want %q", worktree, wantDir)
		}
		if note := observations(t, pool, "rq-prov"); !strings.Contains(note, "repo:fixture") ||
			!strings.Contains(note, "R-03 recovery") {
			t.Errorf("recovery not journaled: %q", note)
		}
	})

	// The claim records the issue key it wrote in metadata. That value wins
	// over the title (the title is display text; metadata is the claim's own
	// record), so a later title edit cannot provision the wrong branch.
	t.Run("metadata issue key wins", func(t *testing.T) {
		repo := initRequeueRepo(t)
		t.Setenv(ReposEnv, fmt.Sprintf(`{"fixture":{"path":%q}}`, repo))
		seedRefusedClaim(t, pool, "rq-key", "[MAQ-999] retitled later", map[string]any{
			"issue_key": "MAQ-910", "repo_slug": "fixture",
		})

		out, err := RequeueParkedClaim(ctx, pool, "rq-key", "otavio")
		if err != nil {
			t.Fatalf("RequeueParkedClaim: %v", err)
		}
		wantDir := SiblingDir(repo, "maq910")
		if out.WorktreePath != wantDir {
			t.Errorf("worktree = %q, want metadata key's %q", out.WorktreePath, wantDir)
		}
	})

	// Rows predating the metadata field still recover from the [KEY] title
	// prefix claimIssue wrote at claim time.
	t.Run("title key fallback", func(t *testing.T) {
		repo := initRequeueRepo(t)
		t.Setenv(ReposEnv, fmt.Sprintf(`{"fixture":{"path":%q}}`, repo))
		seedRefusedClaim(t, pool, "rq-title-key", "[MAQ-911] old row", map[string]any{
			"repo_slug": "fixture",
		})

		out, err := RequeueParkedClaim(ctx, pool, "rq-title-key", "otavio")
		if err != nil {
			t.Fatalf("RequeueParkedClaim: %v", err)
		}
		wantDir := SiblingDir(repo, "maq911")
		if out.WorktreePath != wantDir {
			t.Errorf("worktree = %q, want title key's %q", out.WorktreePath, wantDir)
		}
	})

	// A registry that still does not resolve must not move the task: fail
	// loudly, stay parked, and keep the worktree slot empty for the real fix.
	t.Run("unknown slug stays parked", func(t *testing.T) {
		repo := initRequeueRepo(t)
		t.Setenv(ReposEnv, fmt.Sprintf(`{"other":{"path":%q}}`, repo))
		seedRefusedClaim(t, pool, "rq-unknown", "[MAQ-902] thing", map[string]any{
			"issue_key": "MAQ-902", "repo_slug": "fixture",
		})

		_, err := RequeueParkedClaim(ctx, pool, "rq-unknown", "otavio")
		if err == nil {
			t.Fatal("expected an error for an unresolved slug")
		}
		if !strings.Contains(err.Error(), "fixture") {
			t.Errorf("error must name the slug: %v", err)
		}
		status, worktree := taskState(t, pool, "rq-unknown")
		if status != "pending_approval" || worktree != nil {
			t.Errorf("task moved on a failed recovery: status=%q worktree=%v", status, worktree)
		}
	})

	// A malformed registry is the other half of the same park; it must fail
	// the same way rather than silently provisioning from the deployment repo.
	t.Run("invalid registry stays parked", func(t *testing.T) {
		t.Setenv(ReposEnv, `{"fixture":{"gate":"none"}}`) // no path
		seedRefusedClaim(t, pool, "rq-invalid", "[MAQ-903] thing", map[string]any{
			"issue_key": "MAQ-903", "repo_slug": "fixture",
		})

		_, err := RequeueParkedClaim(ctx, pool, "rq-invalid", "otavio")
		if err == nil {
			t.Fatal("expected an error for an invalid registry")
		}
		if status, _ := taskState(t, pool, "rq-invalid"); status != "pending_approval" {
			t.Errorf("status = %q, want it still parked", status)
		}
	})

	// A park with no repo evidence cannot be resolved into a repo: refuse with
	// the remedy instead of guessing the deployment repo.
	t.Run("no repo evidence", func(t *testing.T) {
		seedRefusedClaim(t, pool, "rq-bare", "[MAQ-904] thing", map[string]any{"ticket_issue_id": "issue-904"})

		_, err := RequeueParkedClaim(ctx, pool, "rq-bare", "otavio")
		if err == nil {
			t.Fatal("expected an error for a park without repo:<slug>")
		}
		if !strings.Contains(err.Error(), "repo:<slug>") {
			t.Errorf("error must name the missing label: %v", err)
		}
		if status, _ := taskState(t, pool, "rq-bare"); status != "pending_approval" {
			t.Errorf("status = %q, want it still parked", status)
		}
	})

	// Review/fixer parks already own a worktree: the ordinary escape must stay
	// byte-for-byte (same worktree, no provisioning attempt, no registry read).
	t.Run("keeps existing worktree", func(t *testing.T) {
		t.Setenv(ReposEnv, `not-json-at-all`) // must not even be consulted
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status, worktree_path)
			VALUES ('rq-keep', '[MAQ-905] thing', 'pending_approval', '/tmp/wt-keep')
		`)

		out, err := RequeueParkedClaim(ctx, pool, "rq-keep", "otavio")
		if err != nil {
			t.Fatalf("RequeueParkedClaim: %v", err)
		}
		if out.Provisioned {
			t.Error("provisioned a task that already had a worktree")
		}
		if out.WorktreePath != "/tmp/wt-keep" {
			t.Errorf("worktree = %q, want the preserved one", out.WorktreePath)
		}
		status, worktree := taskState(t, pool, "rq-keep")
		if status != "ready" || worktree == nil || *worktree != "/tmp/wt-keep" {
			t.Errorf("status=%q worktree=%v, want ready + /tmp/wt-keep", status, worktree)
		}
	})

	// The transition only undoes the park — approve/reject stay terminal.
	t.Run("rejects other statuses", func(t *testing.T) {
		execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('rq-done', 'done', 'done')`)

		if _, err := RequeueParkedClaim(ctx, pool, "rq-done", "otavio"); err == nil {
			t.Fatal("expected requeue of a done task to fail")
		}
		if _, err := RequeueParkedClaim(ctx, pool, "rq-missing", "otavio"); err == nil {
			t.Fatal("expected requeue of an unknown task to fail")
		}
	})
}
