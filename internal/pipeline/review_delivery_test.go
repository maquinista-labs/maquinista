package pipeline

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func reviewGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// reviewRepo creates a clone whose branch task/empty sits exactly at
// origin/main — the MAQ-364 shape: review reached without a delivered diff.
func reviewRepo(t *testing.T, withCommit bool) string {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	src := filepath.Join(root, "src")
	work := filepath.Join(root, "work")

	reviewGit(t, root, "init", "--bare", remote)
	reviewGit(t, root, "init", "-b", "main", src)
	if err := os.WriteFile(filepath.Join(src, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reviewGit(t, src, "add", "base.txt")
	reviewGit(t, src, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "base")
	reviewGit(t, src, "remote", "add", "origin", remote)
	reviewGit(t, src, "push", "-u", "origin", "main")
	reviewGit(t, src, "symbolic-ref", "HEAD", "refs/heads/main")
	reviewGit(t, root, "clone", remote, work)
	reviewGit(t, work, "checkout", "-b", "task/review", "origin/main")
	if withCommit {
		if err := os.WriteFile(filepath.Join(work, "work.txt"), []byte("work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		reviewGit(t, work, "add", "work.txt")
		reviewGit(t, work, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "work")
		// A delivered branch is pushed: the pre-review compile gate resolves
		// the immutable origin/<branch> tip, not the local checkout.
		reviewGit(t, work, "push", "-u", "origin", "task/review")
	}
	return work
}

// An empty review candidate is re-queued before a reviewer is minted: the
// delivery fact lands in the ledger and no review round is spent.
func TestReviewDelivery_EmptyBranchRedispatches(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	work := reviewRepo(t, false)
	seedReviewTask(t, pool, "tdeliver-empty", "uuid-deliver-empty", work)

	sp := &fakeSpawner{t: t, pool: pool}
	if err := dispatchPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0 on an empty review branch", len(sp.spawns))
	}
	if got := taskCol(t, pool, "tdeliver-empty", "status"); got != "ready" {
		t.Fatalf("task status = %q, want ready", got)
	}
	if n := count(t, pool, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'tdeliver-empty' AND kind = 'observation'
		  AND content LIKE 'pipeline: no delivered artifact%'
	`); n != 1 {
		t.Fatalf("delivery ledger rows = %d, want 1", n)
	}
}

// A branch with a real commit past origin/main is not touched by the gate.
func TestReviewDelivery_DeliveredBranchPasses(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	work := reviewRepo(t, true)

	empty, cause, ok := reviewDeliveryEmpty(ctx, work)
	if !ok || empty {
		t.Fatalf("reviewDeliveryEmpty = (empty %v, cause %v, ok %v), want a decided non-empty branch", empty, cause, ok)
	}

	seedReviewTask(t, pool, "tdeliver-ok", "uuid-deliver-ok", work)
	sp := &fakeSpawner{t: t, pool: pool}
	if err := dispatchPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 for a delivered branch", len(sp.spawns))
	}
	if got := taskCol(t, pool, "tdeliver-ok", "status"); got != "review" {
		t.Fatalf("task status = %q, want review", got)
	}
}

// The gate's failure detail is the delivery fact, not an opaque git error.
func TestReviewDelivery_EmptyCauseIsTyped(t *testing.T) {
	work := reviewRepo(t, false)
	empty, cause, ok := reviewDeliveryEmpty(context.Background(), work)
	if !ok || !empty || cause == nil {
		t.Fatalf("reviewDeliveryEmpty = (empty %v, cause %v, ok %v), want the typed empty refusal", empty, cause, ok)
	}
	if !strings.Contains(cause.Error(), "nothing delivered") {
		t.Fatalf("cause = %q, want the delivery fact", cause)
	}
}
