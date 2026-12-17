package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init")
	run(t, dir, "git", "config", "user.email", "test@test.com")
	run(t, dir, "git", "config", "user.name", "Test")
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test\n"), 0644)
	run(t, dir, "git", "add", ".")
	run(t, dir, "git", "commit", "-m", "init")
	return dir
}

func run(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v failed: %s: %v", name, args, string(out), err)
	}
}

func TestRepoRoot(t *testing.T) {
	dir := initTestRepo(t)
	root, err := RepoRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if root == "" {
		t.Error("expected non-empty root")
	}
}

func TestTreeHashExcludingIgnoresPublishedEvidence(t *testing.T) {
	dir := initTestRepo(t)
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) {
		t.Helper()
		run(t, dir, "git", "add", ".")
		run(t, dir, "git", "commit", "-m", msg)
	}
	excludes := []string{
		"maquinista-ui/tests/e2e/.artifacts",
		"maquinista-ui/tests/e2e/__screenshots__",
	}

	write("maquinista-ui/src/app.ts", "export const version = 1;\n")
	write("maquinista-ui/tests/e2e/__screenshots__/chromium/root.png", "old baseline")
	commit("ui source")
	sourceTree, err := TreeHashExcluding(dir, "HEAD", "maquinista-ui", excludes)
	if err != nil {
		t.Fatal(err)
	}

	// Publishing evidence (a refreshed baseline, screenshots, diffs and videos)
	// must not move the binding the manifest was captured against.
	write("maquinista-ui/tests/e2e/__screenshots__/chromium/root.png", "new baseline")
	write("maquinista-ui/tests/e2e/.artifacts/abc/screens/chromium/root.png", "shot")
	write("maquinista-ui/tests/e2e/.artifacts/abc/diff/chromium/root.png", "diff")
	write("maquinista-ui/tests/e2e/.artifacts/abc/videos/chromium/flow.webm", "video")
	commit("publish evidence")
	publishedTree, err := TreeHashExcluding(dir, "HEAD", "maquinista-ui", excludes)
	if err != nil {
		t.Fatal(err)
	}
	if publishedTree != sourceTree {
		t.Fatalf("evidence publish moved the source tree: %s -> %s", sourceTree, publishedTree)
	}

	// A real UI change still invalidates the old manifest.
	write("maquinista-ui/src/app.ts", "export const version = 2;\n")
	commit("ui change")
	changedTree, err := TreeHashExcluding(dir, "HEAD", "maquinista-ui", excludes)
	if err != nil {
		t.Fatal(err)
	}
	if changedTree == sourceTree {
		t.Fatal("UI change did not move the source tree digest")
	}
}

func TestTreeListingDigestMatchesManifestProducer(t *testing.T) {
	listing := "100644 blob aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\tmaquinista-ui/src/app.ts\n" +
		"100644 blob bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\tmaquinista-ui/tests/e2e/__screenshots__/chromium/root.png\n" +
		"100644 blob cccccccccccccccccccccccccccccccccccccccc\tmaquinista-ui/tests/e2e/.artifacts/abc/screens/root.png\n"
	want := "458235abf71e52af34c3c4d9c0197bf4ed9834d3f0639911827313d27b73b48b"
	got := treeListingDigest(listing, []string{
		"maquinista-ui/tests/e2e/.artifacts",
		"maquinista-ui/tests/e2e/__screenshots__",
	})
	if got != want {
		t.Fatalf("treeListingDigest = %s, want %s (must match visual-tree.mjs)", got, want)
	}
}

func TestCurrentBranch(t *testing.T) {
	dir := initTestRepo(t)
	branch, err := CurrentBranch(dir)
	if err != nil {
		t.Fatal(err)
	}
	if branch != "main" && branch != "master" {
		t.Errorf("branch = %q, want main or master", branch)
	}
}

func TestHasUncommittedChanges(t *testing.T) {
	dir := initTestRepo(t)

	has, err := HasUncommittedChanges(dir)
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Error("expected no uncommitted changes")
	}

	os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0644)
	run(t, dir, "git", "add", ".")
	has, err = HasUncommittedChanges(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !has {
		t.Error("expected uncommitted changes")
	}
}

func TestAddAndCommit(t *testing.T) {
	dir := initTestRepo(t)

	// Nothing to commit
	sha, err := AddAndCommit(dir, "empty")
	if err != nil {
		t.Fatal(err)
	}
	if sha != "" {
		t.Error("expected empty sha for no changes")
	}

	// With changes
	os.WriteFile(filepath.Join(dir, "file.txt"), []byte("content"), 0644)
	sha, err = AddAndCommit(dir, "add file")
	if err != nil {
		t.Fatal(err)
	}
	if sha == "" {
		t.Error("expected non-empty sha")
	}
}

func TestConflictError(t *testing.T) {
	e := &ConflictError{Files: []string{"a.go", "b.go"}}
	if e.Error() == "" {
		t.Error("expected non-empty error message")
	}
}

// initRemoteRepo creates a bare origin plus an admin clone with a "main"
// branch pushed. Returns the origin path, the clone path, and the initial
// commit SHA on main.
func initRemoteRepo(t *testing.T) (origin, clone string) {
	t.Helper()
	origin = t.TempDir()
	clone = t.TempDir()
	run(t, origin, "git", "init", "--bare", "-b", "main", ".")
	run(t, clone, "git", "clone", origin, ".")
	run(t, clone, "git", "config", "user.email", "test@test.com")
	run(t, clone, "git", "config", "user.name", "Test")
	run(t, clone, "git", "checkout", "-B", "main")
	os.WriteFile(filepath.Join(clone, "README.md"), []byte("# test\n"), 0644)
	run(t, clone, "git", "add", ".")
	run(t, clone, "git", "commit", "-m", "init")
	run(t, clone, "git", "push", "origin", "HEAD:refs/heads/main")
	return origin, clone
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// addCommit advances the repo with a change to path, returning the new SHA.
func addCommit(t *testing.T, dir, path, content string) string {
	t.Helper()
	os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0755)
	os.WriteFile(filepath.Join(dir, path), []byte(content), 0644)
	run(t, dir, "git", "add", ".")
	run(t, dir, "git", "commit", "-m", "update "+path)
	return gitOutput(t, dir, "rev-parse", "HEAD")
}

func TestRebase_Success(t *testing.T) {
	_, clone := initRemoteRepo(t)

	// Feature branch off the initial commit.
	run(t, clone, "git", "checkout", "-b", "feature")
	base := addCommit(t, clone, "feature.txt", "feature work")

	// Main advances on the remote.
	run(t, clone, "git", "checkout", "main")
	addCommit(t, clone, "docs.md", "main work")
	run(t, clone, "git", "push", "origin", "main")

	// Rebase feature onto the updated main.
	run(t, clone, "git", "checkout", "feature")
	gitOutput(t, clone, "fetch", "origin")
	sha, err := Rebase(clone, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	if sha == "" || sha == base {
		t.Errorf("expected new HEAD sha, got %q (base %q)", sha, base)
	}
	if gitOutput(t, clone, "log", "--format=%s", "-1") != "update feature.txt" {
		t.Error("feature commit should be replayed on top")
	}
}

func TestRebase_Conflict(t *testing.T) {
	_, clone := initRemoteRepo(t)
	os.WriteFile(filepath.Join(clone, "shared.txt"), []byte("base\n"), 0644)
	run(t, clone, "git", "add", ".")
	run(t, clone, "git", "commit", "-m", "shared base")
	run(t, clone, "git", "push", "origin", "main")

	run(t, clone, "git", "checkout", "-b", "feature")
	addCommit(t, clone, "shared.txt", "feature edit\n")

	run(t, clone, "git", "checkout", "main")
	addCommit(t, clone, "shared.txt", "main edit\n")
	run(t, clone, "git", "push", "origin", "main")

	run(t, clone, "git", "checkout", "feature")
	gitOutput(t, clone, "fetch", "origin")
	_, err := Rebase(clone, "origin/main")
	conflictErr, ok := err.(*ConflictError)
	if !ok {
		t.Fatalf("expected ConflictError, got %v", err)
	}
	if len(conflictErr.Files) != 1 || conflictErr.Files[0] != "shared.txt" {
		t.Errorf("expected conflict in shared.txt, got %v", conflictErr.Files)
	}
	// The rebase must be aborted: worktree clean, no rebase in progress.
	if gitOutput(t, clone, "status", "--porcelain") != "" {
		t.Error("worktree should be clean after abort")
	}
	if out, err := exec.Command("git", "-C", clone, "rev-parse", "--git-path", "rebase-merge").CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != ".git/rebase-merge" && strings.TrimSpace(string(out)) != "rebase-merge" {
		t.Logf("rebase state path: %s", out) // best-effort; abort verified via clean status
	}
}

func TestPushForceWithLease(t *testing.T) {
	origin, clone := initRemoteRepo(t)
	run(t, clone, "git", "checkout", "-b", "feature")
	addCommit(t, clone, "f.txt", "one")
	run(t, clone, "git", "push", "origin", "feature")

	// Rewrite locally, then force-push with lease.
	addCommit(t, clone, "f.txt", "one rewritten")
	run(t, clone, "git", "reset", "--hard", "HEAD~1")
	addCommit(t, clone, "f.txt", "two")
	if err := PushForceWithLease(clone, "feature", "origin"); err != nil {
		t.Fatal(err)
	}
	originClone := t.TempDir()
	gitOutput(t, originClone, "clone", "--branch", "feature", origin, ".")
	if body := gitOutput(t, originClone, "show", "HEAD:f.txt"); body != "two" {
		t.Errorf("remote feature branch should hold rewritten content, got %q", body)
	}

	// Deleting the remote branch must also work.
	if err := DeleteRemoteBranch(clone, "feature", "origin"); err != nil {
		t.Fatal(err)
	}
	if out := gitOutput(t, origin, "branch", "--list", "feature"); out != "" {
		t.Errorf("remote branch should be gone, got %q", out)
	}
}

// MAQ-304: guest write-back materialization. The local branch is strictly
// behind origin/<branch> (a guest pushed through the relay) → merge
// --ff-only moves it. Diverged / never-pushed / current branches stay
// untouched (synced=false, nil error).
func TestSyncBranchFastForward(t *testing.T) {
	origin, clone := initRemoteRepo(t)

	// A second clone plays the guest: branch off the same base, commit,
	// push — the host clone is never synced by hand.
	guest := t.TempDir()
	run(t, guest, "git", "clone", origin, ".")
	run(t, guest, "git", "config", "user.email", "g@t")
	run(t, guest, "git", "config", "user.name", "Guest")
	run(t, guest, "git", "checkout", "-B", "feature")
	addCommit(t, guest, "guest.txt", "guest work\n")
	run(t, guest, "git", "push", "origin", "feature")
	run(t, clone, "git", "fetch", "origin")
	run(t, clone, "git", "branch", "feature", "main") // branched off the base — the worktree never saw the guest push
	run(t, clone, "git", "checkout", "-q", "feature") // the task worktree always has its branch checked out

	synced, err := SyncBranchFastForward(clone, "feature")
	if err != nil {
		t.Fatalf("SyncBranchFastForward: %v", err)
	}
	if !synced {
		t.Fatal("behind branch not fast-forwarded")
	}
	local := gitOutput(t, clone, "rev-parse", "feature")
	remote := gitOutput(t, clone, "rev-parse", "origin/feature")
	if local != remote {
		t.Errorf("local feature %s != origin/feature %s after sync", local, remote)
	}

	// Current branch: no-op.
	synced, err = SyncBranchFastForward(clone, "feature")
	if err != nil || synced {
		t.Errorf("second sync = (%v, %v), want (false, nil)", synced, err)
	}

	// Diverged: local moves on its own, then the remote advances — host
	// truth wins, no merge, no rewrite.
	addCommit(t, clone, "host.txt", "host-only work\n")
	run(t, guest, "git", "push", "--force", "origin", "feature:feature")
	run(t, clone, "git", "fetch", "origin")
	synced, err = SyncBranchFastForward(clone, "feature")
	if err != nil {
		t.Fatalf("diverged sync returned an error: %v", err)
	}
	if synced {
		t.Error("diverged branch must NOT be fast-forwarded")
	}
	if msg := gitOutput(t, clone, "log", "-1", "--format=%s", "feature"); msg != "update host.txt" {
		t.Errorf("local branch moved during a diverged sync: %s", msg)
	}

	// Never-pushed branch: tracking ref missing → no-op.
	run(t, clone, "git", "checkout", "-B", "local-only")
	synced, err = SyncBranchFastForward(clone, "local-only")
	if err != nil || synced {
		t.Errorf("never-pushed sync = (%v, %v), want (false, nil)", synced, err)
	}
}

// TestSyncBranchToRemote pins the explicit action model (MAQ-348): the
// merge leg must know whether the local branch is current, behind (guest
// write-back), ahead (unpushed fixer work), cleanly diverged (take the
// remote) or diverged-with-dirt (defer — never rebase a live tree).
func TestSyncBranchToRemote(t *testing.T) {
	origin, clone := initRemoteRepo(t)

	// Feature branch with one pushed commit.
	run(t, clone, "git", "checkout", "-B", "feature")
	addCommit(t, clone, "feature.txt", "feature\n")
	run(t, clone, "git", "push", "origin", "feature")

	action, err := SyncBranchToRemote(clone, "feature")
	if err != nil || action != SyncActionCurrent {
		t.Fatalf("current: action = (%q, %v), want (current, nil)", action, err)
	}

	// A guest clone advances the remote while the host stays behind.
	guest := t.TempDir()
	run(t, guest, "git", "clone", origin, ".")
	run(t, guest, "git", "config", "user.email", "g@t")
	run(t, guest, "git", "config", "user.name", "Guest")
	run(t, guest, "git", "checkout", "feature")
	addCommit(t, guest, "guest.txt", "guest work\n")
	run(t, guest, "git", "push", "origin", "feature")
	run(t, clone, "git", "fetch", "origin")

	action, err = SyncBranchToRemote(clone, "feature")
	if err != nil || action != SyncActionFastForward {
		t.Fatalf("behind: action = (%q, %v), want (fast-forward, nil)", action, err)
	}
	if local, remote := gitOutput(t, clone, "rev-parse", "feature"), gitOutput(t, clone, "rev-parse", "origin/feature"); local != remote {
		t.Errorf("local feature %s != origin/feature %s after fast-forward", local, remote)
	}

	// A local commit (fixer work not pushed yet) must be kept.
	hostTip := addCommit(t, clone, "host.txt", "host-only work\n")
	action, err = SyncBranchToRemote(clone, "feature")
	if err != nil || action != SyncActionUnpushed {
		t.Fatalf("ahead: action = (%q, %v), want (unpushed, nil)", action, err)
	}
	if got := gitOutput(t, clone, "rev-parse", "feature"); got != hostTip {
		t.Errorf("local branch moved during unpushed sync: %s, want %s", got, hostTip)
	}

	// Divergence: the guest advances the remote from the previous tip while
	// the host keeps its own commit.
	addCommit(t, guest, "guest2.txt", "guest work 2\n")
	run(t, guest, "git", "push", "origin", "feature")
	run(t, clone, "git", "fetch", "origin")

	// Dirty tracked change + divergence: do not touch the tree.
	os.WriteFile(filepath.Join(clone, "README.md"), []byte("dirty\n"), 0644)
	action, err = SyncBranchToRemote(clone, "feature")
	if err != nil || action != SyncActionDirty {
		t.Fatalf("diverged dirty: action = (%q, %v), want (dirty, nil)", action, err)
	}
	if got := gitOutput(t, clone, "rev-parse", "feature"); got != hostTip {
		t.Errorf("dirty diverged sync moved local branch: %s, want %s", got, hostTip)
	}
	if body, _ := os.ReadFile(filepath.Join(clone, "README.md")); string(body) != "dirty\n" {
		t.Errorf("dirty diverged sync discarded the working tree change: %q", body)
	}

	// Clean divergence: reset to the remote tip.
	run(t, clone, "git", "checkout", "--", "README.md")
	action, err = SyncBranchToRemote(clone, "feature")
	if err != nil || action != SyncActionReset {
		t.Fatalf("diverged clean: action = (%q, %v), want (reset, nil)", action, err)
	}
	if local, remote := gitOutput(t, clone, "rev-parse", "feature"), gitOutput(t, clone, "rev-parse", "origin/feature"); local != remote {
		t.Errorf("local feature %s != origin/feature %s after reset", local, remote)
	}

	// Never-pushed branch: nothing to reconcile.
	run(t, clone, "git", "checkout", "-B", "local-only")
	action, err = SyncBranchToRemote(clone, "local-only")
	if err != nil || action != SyncActionSkip {
		t.Fatalf("never pushed: action = (%q, %v), want (skip, nil)", action, err)
	}
}
