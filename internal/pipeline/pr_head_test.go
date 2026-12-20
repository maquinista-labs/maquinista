package pipeline

// MAQ-435: the reviewer/fixer legs must judge the pushed PR head. These
// tests use a real bare origin + task clone so the stale-checkout reset runs
// the actual git machinery; GitHub is faked at the GhRunner seam.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/git"
)

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %s: %v", args, dir, string(out), err)
	}
	return strings.TrimSpace(string(out))
}

// seedStalePRRepo creates a bare origin whose main is at A and task branch at
// B, then a task clone checked out on task but reset back to A — the exact
// "host checkout several generations stale" shape from MAQ-383.
func seedStalePRRepo(t *testing.T) (worktree, headSHA string) {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, origin, "init", "--bare")

	seed := filepath.Join(root, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOut(t, seed, "init")
	gitOut(t, seed, "config", "user.email", "test@test.com")
	gitOut(t, seed, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "base")
	baseSHA := gitOut(t, seed, "rev-parse", "HEAD")
	gitOut(t, seed, "branch", "-M", "main")
	gitOut(t, seed, "remote", "add", "origin", origin)
	gitOut(t, seed, "push", "origin", "main")

	gitOut(t, seed, "checkout", "-b", "task")
	if err := os.WriteFile(filepath.Join(seed, "fix.txt"), []byte("pushed head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, seed, "add", ".")
	gitOut(t, seed, "commit", "-m", "pushed head")
	headSHA := gitOut(t, seed, "rev-parse", "HEAD")
	gitOut(t, seed, "push", "origin", "task")

	worktree := filepath.Join(root, "wt")
	gitOut(t, root, "clone", "--branch", "main", origin, worktree)
	gitOut(t, worktree, "checkout", "task")
	gitOut(t, worktree, "reset", "--hard", baseSHA)
	if got := gitOut(t, worktree, "rev-parse", "HEAD"); got != baseSHA {
		t.Fatalf("stale checkout HEAD = %s, want %s", got, baseSHA)
	}
	return worktree, headSHA
}

func TestSyncWorktreeToPRHead_ResetsToPushedHead(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree, headSHA := seedStalePRRepo(t)
	seedReviewTask(t, pool, "th435", "uuid-th435", worktree)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"th435", "https://github.com/acme/repo/pull/7")
	fg := &fakeGh{headSHA: headSHA}

	sha, applied, err := syncWorktreeToPRHead(ctx, pool, fg, "th435", worktree)
	if err != nil {
		t.Fatalf("syncWorktreeToPRHead: %v", err)
	}
	if !applied || sha != headSHA {
		t.Fatalf("sync = (%q,%v), want (%q,true)", sha, applied, headSHA)
	}
	if got, err := git.RevParse(worktree, "HEAD"); err != nil || got != headSHA {
		t.Fatalf("worktree HEAD = (%q,%v), want PR head %q", got, err, headSHA)
	}

	recordPRHead(ctx, pool, "th435", "reviewer-th435", sha)
	if got := prHeadForAgent(ctx, pool, "th435", "reviewer-th435"); got != headSHA {
		t.Fatalf("recorded head = %q, want %q", got, headSHA)
	}
}

func TestSyncWorktreeToPRHead_RefusesUnknownHead(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree, _ := seedStalePRRepo(t)
	seedReviewTask(t, pool, "th435x", "uuid-th435x", worktree)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"th435x", "https://github.com/acme/repo/pull/8")
	fg := &fakeGh{headSHA: strings.Repeat("0", 40)}

	_, applied, err := syncWorktreeToPRHead(ctx, pool, fg, "th435x", worktree)
	if err == nil || applied {
		t.Fatalf("unknown PR head must refuse the leg: applied=%v err=%v", applied, err)
	}
}

// TestDispatch_SpawnsOnSyncedPRHead is the end-to-end acceptance path: the
// dispatch pass resets the stale checkout before minting the reviewer and
// records the SHA the verdict comment will quote.
func TestDispatch_SpawnsOnSyncedPRHead(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree, headSHA := seedStalePRRepo(t)
	seedReviewTask(t, pool, "th435d", "uuid-th435d", worktree)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"th435d", "https://github.com/acme/repo/pull/9")
	fg := &fakeGh{headSHA: headSHA}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}

	if err := dispatchPass(ctx, pool, fg, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(sp.spawns))
	}
	if got, err := git.RevParse(worktree, "HEAD"); err != nil || got != headSHA {
		t.Fatalf("worktree HEAD after dispatch = (%q,%v), want %q", got, err, headSHA)
	}
	if got := prHeadForAgent(ctx, pool, "th435d", sp.spawns[0].AgentID); got != headSHA {
		t.Fatalf("recorded review head = %q, want %q", got, headSHA)
	}
}
