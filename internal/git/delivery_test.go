package git

import (
	"errors"
	"strings"
	"testing"
)

// MAQ-350: the delivery gate's positive and negative shapes. A branch one
// commit past origin/main passes; a branch rooted at origin/main (and a
// commit that changes no files) refuses with the typed error.
func TestMAQ350CheckDelivery_DeliveredAndEmpty(t *testing.T) {
	_, clone := initRemoteRepo(t)

	run(t, clone, "git", "checkout", "-b", "task/delivered", "origin/main")
	addCommit(t, clone, "delivered.txt", "work\n")
	run(t, clone, "git", "push", "-u", "origin", "task/delivered")

	d, err := CheckDelivery(clone, "task/delivered", "origin/main")
	if err != nil {
		t.Fatalf("delivered branch refused: %v", err)
	}
	if d.Commits != 1 || d.Files != 1 || d.Additions == 0 {
		t.Errorf("delivery = %+v, want 1 commit, 1 file, additions > 0", d)
	}
	if d.Head == "" {
		t.Error("delivery head is empty")
	}

	// A branch pushed at exactly origin/main has no artifact.
	run(t, clone, "git", "checkout", "-b", "task/empty", "origin/main")
	run(t, clone, "git", "push", "-u", "origin", "task/empty")

	_, err = CheckDelivery(clone, "task/empty", "origin/main")
	if !errors.Is(err, ErrNothingDelivered) {
		t.Fatalf("empty branch err = %v, want ErrNothingDelivered", err)
	}
	if !strings.Contains(err.Error(), "nothing delivered — 0 commits ahead of origin/main") {
		t.Errorf("empty branch refusal = %q, want verbatim delivery fact", err)
	}

	// An empty commit is history but no content: still a refusal, and the
	// message distinguishes it from the zero-commit case.
	run(t, clone, "git", "checkout", "-b", "task/emptycommit", "origin/main")
	run(t, clone, "git", "commit", "--allow-empty", "-m", "no content")
	run(t, clone, "git", "push", "-u", "origin", "task/emptycommit")

	_, err = CheckDelivery(clone, "task/emptycommit", "origin/main")
	if !errors.Is(err, ErrNothingDelivered) {
		t.Fatalf("empty-commit branch err = %v, want ErrNothingDelivered", err)
	}
	if !strings.Contains(err.Error(), "1 commits ahead of origin/main but 0 file changes") {
		t.Errorf("empty-commit refusal = %q, want commit count + zero file changes", err)
	}
}

// A branch that was never pushed still gates on its local artifact: the
// missing origin ref is not itself a delivery failure.
func TestMAQ350CheckDelivery_NeverPushedLocalBranch(t *testing.T) {
	_, clone := initRemoteRepo(t)

	run(t, clone, "git", "checkout", "-b", "task/local-only", "origin/main")
	addCommit(t, clone, "local.txt", "local work\n")

	d, err := CheckDelivery(clone, "task/local-only", "origin/main")
	if err != nil {
		t.Fatalf("local-only branch refused: %v", err)
	}
	if d.Commits != 1 || d.Files != 1 {
		t.Errorf("delivery = %+v, want 1 commit, 1 file", d)
	}
}

// No worktree means there is no artifact to resolve, so the refusal is
// typed (the caller must keep the task out of review).
func TestMAQ350CheckDelivery_NoWorktree(t *testing.T) {
	_, err := CheckDelivery("", "task/any", "origin/main")
	if !errors.Is(err, ErrNothingDelivered) {
		t.Fatalf("no-worktree err = %v, want ErrNothingDelivered", err)
	}
	if !strings.Contains(err.Error(), "no worktree") {
		t.Errorf("no-worktree refusal = %q, want the missing-artifact reason", err)
	}
}
