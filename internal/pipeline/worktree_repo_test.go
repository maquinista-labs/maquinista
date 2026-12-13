package pipeline

// Direct (no Postgres) coverage of ADR-0016 R-03's three provisioning paths:
// a `repo:<slug>` label resolves the task repo through MAQUINISTA_REPOS, an
// unknown slug is a typed refusal that never falls back to the deployment
// repo, and a label-free issue ignores the registry entirely. The end-to-end
// claim paths are pinned separately by TestClaimReady_RepoLabels.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureIssueWorktree_RepoLabelForeignSibling(t *testing.T) {
	foreign, trunkSHA := repoWithForeignBase(t)
	deployment := initTestRepo(t)
	t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"base":"origin/trunk"}}`, foreign))

	iss := Issue{ID: "uuid-foreign", Key: "MAQ-140", Title: "t", Labels: []string{"pipeline", "repo:arapuka"}}
	wt, err := EnsureIssueWorktree(deployment, iss)
	if err != nil {
		t.Fatalf("EnsureIssueWorktree: %v", err)
	}
	wantWT := SiblingDir(foreign, "maq140")
	if wt != wantWT {
		t.Fatalf("worktree = %q, want foreign sibling %q", wt, wantWT)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", foreign, "worktree", "remove", "--force", wantWT).Run()
		_ = exec.Command("git", "-C", foreign, "branch", "-D", "maq140").Run()
	})
	if branch := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", wt, "branch", "--show-current"))); branch != "maq140" {
		t.Errorf("branch = %q, want maq140", branch)
	}
	if head := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", wt, "rev-parse", "HEAD"))); head != trunkSHA {
		t.Errorf("worktree HEAD = %s, want registry base origin/trunk %s", head, trunkSHA)
	}
	// The label must never provision the deployment repo's sibling.
	if _, err := os.Stat(SiblingDir(deployment, "maq140")); !os.IsNotExist(err) {
		t.Errorf("deployment sibling exists (err=%v) — repo label fell back", err)
	}
}

func TestEnsureIssueWorktree_UnknownRepoLabelRefused(t *testing.T) {
	deployment := initTestRepo(t)
	t.Setenv(ReposEnv, `{"arapuka":{"path":"/srv/arapuka"}}`)

	iss := Issue{ID: "uuid-unknown", Key: "MAQ-141", Title: "t", Labels: []string{"repo:missing"}}
	_, err := EnsureIssueWorktree(deployment, iss)
	var unknown UnknownRepoError
	if !errors.As(err, &unknown) {
		t.Fatalf("want UnknownRepoError, got %T: %v", err, err)
	}
	if unknown.Slug != "missing" {
		t.Errorf("error slug = %q, want missing", unknown.Slug)
	}
	// Never guess the deployment repo.
	if _, err := os.Stat(SiblingDir(deployment, "maq141")); !os.IsNotExist(err) {
		t.Errorf("deployment sibling exists (err=%v) — unknown slug was guessed", err)
	}
}

func TestEnsureIssueWorktree_LabelFreeIgnoresRegistry(t *testing.T) {
	deployment := initTestRepo(t)
	// A populated registry (pointing at a path that does not even exist) must
	// not affect a label-free ticket: it stays byte-identical to MAQ-13.
	t.Setenv(ReposEnv, `{"arapuka":{"path":"/srv/arapuka","base":"origin/trunk"}}`)

	iss := Issue{ID: "uuid-label-free", Key: "MAQ-142", Title: "t"}
	wt, err := EnsureIssueWorktree(deployment, iss)
	if err != nil {
		t.Fatalf("EnsureIssueWorktree: %v", err)
	}
	wantWT := SiblingDir(deployment, "maq142")
	if wt != wantWT {
		t.Fatalf("worktree = %q, want deployment sibling %q", wt, wantWT)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", deployment, "worktree", "remove", "--force", wantWT).Run()
		_ = exec.Command("git", "-C", deployment, "branch", "-D", "maq142").Run()
	})
	if branch := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", wt, "branch", "--show-current"))); branch != "maq142" {
		t.Errorf("branch = %q, want maq142", branch)
	}
	wantBase := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", deployment, "rev-parse", "refs/remotes/origin/main")))
	if head := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", wt, "rev-parse", "HEAD"))); head != wantBase {
		t.Errorf("worktree HEAD = %s, want deployment origin/main %s", head, wantBase)
	}
	if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
		t.Fatalf("created path is not a worktree (no .git): %v", err)
	}
}
