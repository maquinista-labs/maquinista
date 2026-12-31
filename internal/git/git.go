package git

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ConflictError is returned when a merge has conflicts.
type ConflictError struct {
	Files []string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("merge conflict in %d files: %s", len(e.Files), strings.Join(e.Files, ", "))
}

// RepoRoot returns the git repository root for the given directory.
func RepoRoot(dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel in %s: %w", dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// CommonDir returns the repository's main directory (the one holding .git)
// for the given worktree or checkout — the right root for branch cleanup in
// linked-worktree setups, where RepoRoot is the worktree itself.
func CommonDir(dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--git-common-dir")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir in %s: %w", dir, err)
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return filepath.Dir(p), nil
}

// CurrentBranch returns the current branch name for the given directory.
func CurrentBranch(dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --abbrev-ref HEAD in %s: %w", dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// HasUncommittedChanges returns true if there are uncommitted changes in dir.
func HasUncommittedChanges(dir string) (bool, error) {
	err := exec.Command("git", "-C", dir, "diff", "--quiet", "HEAD").Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			if exitErr.ExitCode() == 1 {
				return true, nil
			}
		}
		return false, fmt.Errorf("checking uncommitted changes in %s: %w", dir, err)
	}
	return false, nil
}

// HasUnmergedChanges returns true if branch has commits not in baseBranch.
func HasUnmergedChanges(dir, branch, baseBranch string) (bool, error) {
	out, err := exec.Command("git", "-C", dir, "log", "--oneline", baseBranch+".."+branch).Output()
	if err != nil {
		return false, fmt.Errorf("checking unmerged changes in %s: %w", dir, err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// AddAndCommit stages all changes and commits in the given directory.
// Returns the commit SHA, or empty string if nothing to commit.
func AddAndCommit(dir, message string) (string, error) {
	addCmd := exec.Command("git", "-C", dir, "add", "-A")
	if out, err := addCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git add in %s: %s: %w", dir, strings.TrimSpace(string(out)), err)
	}

	if err := exec.Command("git", "-C", dir, "diff", "--cached", "--quiet").Run(); err == nil {
		return "", nil
	}

	commitCmd := exec.Command("git", "-C", dir, "commit", "-m", message)
	if out, err := commitCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git commit in %s: %s: %w", dir, strings.TrimSpace(string(out)), err)
	}

	shaCmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := shaCmd.Output()
	if err != nil {
		return "", fmt.Errorf("getting commit sha in %s: %w", dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// WorktreeAdd creates a new worktree with a new branch.
func WorktreeAdd(repoRoot, worktreeDir, branch string) error {
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "-b", branch, worktreeDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add -b %s %s: %s: %w", branch, worktreeDir, string(out), err)
	}
	return nil
}

// WorktreeAddFrom creates a new worktree with a new branch starting at
// startRef (e.g. "origin/main") instead of HEAD.
func WorktreeAddFrom(repoRoot, worktreeDir, branch, startRef string) error {
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "-b", branch, worktreeDir, startRef)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add -b %s %s %s: %s: %w", branch, worktreeDir, startRef, string(out), err)
	}
	return nil
}

// WorktreeAddDetached creates a detached worktree checked out at ref (a
// commit-ish like "origin/main"), for throwaway verification builds — no
// branch is created or checked out anywhere.
func WorktreeAddDetached(repoRoot, worktreeDir, ref string) error {
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", "--detach", worktreeDir, ref)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add --detach %s %s: %s: %w", worktreeDir, ref, string(out), err)
	}
	return nil
}

// CloneShared clones repo (a repo path — bare or a worktree's) into dest as
// a throwaway repository: --shared hardlinks the source object store (no
// copy), --no-checkout skips materializing HEAD. The clone carries fresh
// remote-tracking refs at clone time and its OWN worktree registry — which
// is why gateTree materializes from one: a gate tree registered in the task
// repo (or living under a mergegate prefix in TempDir) trips the pipeline
// suite's own leak checks while they run inside the gate.
func CloneShared(repo, dest string) error {
	cmd := exec.Command("git", "clone", "--shared", "--no-checkout", repo, dest)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git clone --shared --no-checkout %s %s: %s: %w", repo, dest, string(out), err)
	}
	return nil
}

// WorktreeAttach creates a worktree checking out an existing branch.
func WorktreeAttach(repoRoot, worktreeDir, branch string) error {
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "add", worktreeDir, branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree add %s %s: %s: %w", worktreeDir, branch, string(out), err)
	}
	return nil
}

// WorktreePrune drops stale worktree administrative entries (e.g. after a
// worktree directory was removed behind git's back).
func WorktreePrune(repoRoot string) error {
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "prune")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree prune in %s: %s: %w", repoRoot, string(out), err)
	}
	return nil
}

// RefExists reports whether ref resolves in dir (no-op quiet probe) — the
// boolean convenience form of the (bool, error) variant below, for
// best-effort probes like worktree base selection (MAQ-13) where an
// unexpected git failure and "ref missing" degrade the same way.
func RefExistsQuiet(dir, ref string) bool {
	return exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}").Run() == nil
}

// WorktreeRemove removes a worktree directory.
func WorktreeRemove(repoRoot, worktreeDir string) error {
	cmd := exec.Command("git", "-C", repoRoot, "worktree", "remove", "--force", worktreeDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git worktree remove %s: %s: %w", worktreeDir, string(out), err)
	}
	return nil
}

// DeleteBranch deletes a local branch.
func DeleteBranch(repoRoot, branch string) error {
	cmd := exec.Command("git", "-C", repoRoot, "branch", "-D", branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git branch -D %s: %s: %w", branch, string(out), err)
	}
	return nil
}

// Fetch updates remote-tracking branches from the given remote.
func Fetch(dir, remote string) error {
	cmd := exec.Command("git", "-C", dir, "fetch", remote)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch %s in %s: %s: %w", remote, dir, string(out), err)
	}
	return nil
}

// SymbolicRefRemoteHead returns the default branch of the given remote
// (via the remote's HEAD symbolic ref), e.g. "main".
func SymbolicRefRemoteHead(dir, remote string) (string, error) {
	ref := "refs/remotes/" + remote + "/HEAD"
	cmd := exec.Command("git", "-C", dir, "symbolic-ref", ref)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git symbolic-ref %s in %s: %w", ref, dir, err)
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "refs/remotes/"+remote+"/"), nil
}

// RevParse returns the full SHA for a ref in the given directory.
func RevParse(dir, ref string) (string, error) {
	return revParse(dir, ref)
}

// CommitTime returns a ref's commit time (git log -1 --format=%ct). Used by
// pipeline freeze heuristics to tell whether an episode start predates the
// branch tip when no explicit baseline was recorded (legacy episodes).
func CommitTime(dir, ref string) (time.Time, error) {
	cmd := exec.Command("git", "-C", dir, "log", "-1", "--format=%ct", ref)
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, fmt.Errorf("git log -1 --format=%%ct %s in %s: %w", ref, dir, err)
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse commit time for %s in %s: %w", ref, dir, err)
	}
	return time.Unix(secs, 0), nil
}

// RemoteURL returns the fetch URL configured for the given remote
// (git remote get-url). Used by the run-log capture to derive the
// owner/repo slug of the task's target repo (ADR-0016 R-08).
func RemoteURL(dir, remote string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "remote", "get-url", remote)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git remote get-url %s in %s: %w", remote, dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// MergeBase returns the best common ancestor of two commits (git
// merge-base). Used by the merge gate to diff a branch against the exact
// point it forked from the base.
func MergeBase(dir, a, b string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "merge-base", a, b)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git merge-base %s %s in %s: %w", a, b, dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// TreeHash returns the tree object hash for path at ref (git rev-parse
// ref:path). The merge gate uses it to bind evidence to the exact contents of
// a directory without pinning the commit that contains it.
func TreeHash(dir, ref, path string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", ref+":"+path)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse %s:%s in %s: %w", ref, path, dir, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// TreeHashExcluding hashes a deterministic git ls-tree listing for path at
// ref, skipping entries under any excluded path prefix. Unlike a raw tree
// object it is stable across commits that only add/replace evidence files, so
// a manifest can be captured before the report publishes its artifacts and
// still match the gated tree afterwards. The digest is SHA-256 over the
// retained "<mode> <type> <object>\t<path>\n" lines; the maquinista-ui
// scripts/visual-tree.mjs helper computes the same value.
func TreeHashExcluding(dir, ref, path string, excludes []string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "ls-tree", "-r", "--full-tree", ref, "--", path)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git ls-tree %s:%s in %s: %w", ref, path, dir, err)
	}
	return treeListingDigest(string(out), excludes), nil
}

func treeListingDigest(listing string, excludes []string) string {
	h := sha256.New()
	for _, raw := range strings.Split(listing, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line == "" {
			continue
		}
		file := ""
		if i := strings.IndexByte(line, '\t'); i >= 0 {
			file = line[i+1:]
		}
		skip := false
		for _, prefix := range excludes {
			prefix = strings.TrimSuffix(prefix, "/")
			if prefix != "" && (file == prefix || strings.HasPrefix(file, prefix+"/")) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		h.Write([]byte(line))
		h.Write([]byte("\n"))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// DiffNameOnly lists the files changed between two commits (git diff
// --name-only), one path per line, repo-root relative.
func DiffNameOnly(dir, from, to string) ([]string, error) {
	cmd := exec.Command("git", "-C", dir, "diff", "--name-only", from, to)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff --name-only %s %s in %s: %w", from, to, dir, err)
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

// DiffUnified returns the unified diff between two commits with the given
// number of context lines. The merge gate's pseudo-assertion leg uses a wide
// context so a read added next to an existing comparison is visible to the
// detector instead of looking unverified.
func DiffUnified(dir, from, to string, contextLines int) (string, error) {
	if contextLines < 0 {
		contextLines = 0
	}
	cmd := exec.Command("git", "-C", dir, "diff", fmt.Sprintf("--unified=%d", contextLines), from, to)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git diff --unified=%d %s %s in %s: %w", contextLines, from, to, dir, err)
	}
	return string(out), nil
}

// RemoteBranchExists asks the remote itself whether branch exists
// (git ls-remote --heads <remote> refs/heads/<branch>). Unlike a
// remote-tracking ref probe, this cannot be fooled by the stale
// refs/remotes/<remote>/<branch> left behind by a plain `git fetch` after
// the branch was deleted on the server; only a pruning fetch (or this
// network probe) reflects the deletion.
func RemoteBranchExists(dir, remote, branch string) (bool, error) {
	ref := "refs/heads/" + branch
	cmd := exec.Command("git", "-C", dir, "ls-remote", "--heads", remote, ref)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return false, fmt.Errorf("git ls-remote --heads %s %s in %s: %s: %w",
			remote, ref, dir, strings.TrimSpace(stderr.String()), err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// RefExists reports whether ref resolves (e.g. "origin/feature" before the
// branch has ever been pushed — callers treat a missing remote ref as
// "nothing to fast-path on", not as an error).
func RefExists(dir, ref string) (bool, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--verify", "--quiet", ref)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	switch {
	case err == nil:
		return true, nil
	case err == exec.ErrNotFound:
		return false, fmt.Errorf("git rev-parse: %w", err)
	default:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil // --quiet: documented code for "no such ref"
		}
		return false, fmt.Errorf("git rev-parse --verify %s in %s: %s: %w", ref, dir, strings.TrimSpace(stderr.String()), err)
	}
}

// Rebase rebases the current branch onto upstream (e.g. "origin/main").
// Returns the new HEAD SHA on success, or a *ConflictError if the rebase
// hits conflicts (the rebase is aborted before returning, leaving the
// worktree clean on the original branch).
func Rebase(dir, upstream string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rebase", upstream)
	out, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		if strings.Contains(outStr, "CONFLICT") || strings.Contains(outStr, "could not apply") {
			files := conflictFiles(dir)
			AbortRebase(dir)
			return "", &ConflictError{Files: files}
		}
		return "", fmt.Errorf("git rebase %s in %s: %s: %w", upstream, dir, outStr, err)
	}
	return revParse(dir, "HEAD")
}

// AbortRebase aborts an in-progress rebase (no-op when none is running).
func AbortRebase(dir string) error {
	cmd := exec.Command("git", "-C", dir, "rebase", "--abort")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git rebase --abort: %s: %w", string(out), err)
	}
	return nil
}

// MergeRefs merges fromRef into the current HEAD (which may be detached) as
// a --no-ff merge commit. The committer identity is pinned so the command
// never depends on ambient repo config (auto merge-up commits are
// pipeline-authored by definition). Returns the merge commit SHA, or a
// *ConflictError — with the merge aborted and HEAD left where it was — when
// the merge conflicts.
func MergeRefs(dir, fromRef, message string) (string, error) {
	cmd := exec.Command("git", "-C", dir,
		"-c", "user.name=maquinista-merger", "-c", "user.email=merger@maquinista.local",
		"merge", "--no-ff", fromRef, "-m", message)
	out, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		if strings.Contains(outStr, "CONFLICT") || strings.Contains(outStr, "Automatic merge failed") {
			files := conflictFiles(dir)
			AbortMerge(dir)
			return "", &ConflictError{Files: files}
		}
		return "", fmt.Errorf("git merge --no-ff %s in %s: %s: %w", fromRef, dir, outStr, err)
	}
	return revParse(dir, "HEAD")
}

// IsAncestor reports whether ancestorRef is an ancestor of descendantRef —
// the mergeability re-check for the auto merge-up (base contained in the
// branch ref means the PR is no longer stale).
func IsAncestor(dir, ancestorRef, descendantRef string) (bool, error) {
	err := exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", ancestorRef, descendantRef).Run()
	switch {
	case err == nil:
		return true, nil
	case err == exec.ErrNotFound:
		return false, fmt.Errorf("git merge-base: %w", err)
	default:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return false, nil // documented code: not an ancestor
		}
		return false, fmt.Errorf("git merge-base --is-ancestor %s %s in %s: %w", ancestorRef, descendantRef, dir, err)
	}
}

// BranchUpToDate answers the ADR-0008 silent-success artifacts question:
// is the worktree's branch clean and current with base (nothing
// uncommitted, base fully merged in)? Refreshes the remote ref first —
// "up to date" is only meaningful against a fresh origin. False on any
// git failure: conservative by design, so a read error can never send a
// half-done branch straight to review.
func BranchUpToDate(dir, base string) bool {
	if err := Fetch(dir, "origin"); err != nil {
		return false
	}
	if dirty, err := HasUncommittedChanges(dir); err != nil || dirty {
		return false
	}
	ok, err := IsAncestor(dir, "origin/"+base, "HEAD")
	return err == nil && ok
}

// PushHEAD pushes the current HEAD (typically a detached throwaway worktree)
// to remote's branch as a strict fast-forward — no force. The auto merge-up
// uses it to publish a merge commit created on top of the remote branch tip;
// a non-fast-forward rejection (remote moved underneath) surfaces as a
// normal error.
func PushHEAD(dir, remote, branch string) error {
	refspec := "HEAD:refs/heads/" + branch
	cmd := exec.Command("git", "-C", dir, "push", remote, refspec)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push %s %s in %s: %s: %w", remote, refspec, dir, string(out), err)
	}
	return nil
}

// PushForceWithLease force-pushes branch to remote with --force-with-lease,
// so the push fails if the remote moved underneath the rebase.
func PushForceWithLease(dir, branch, remote string) error {
	cmd := exec.Command("git", "-C", dir, "push", "--force-with-lease", remote, branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push --force-with-lease %s %s: %s: %w", remote, branch, string(out), err)
	}
	return nil
}

// SyncBranchFastForward moves the local branch to its remote-tracking ref
// when the local branch is STRICTLY BEHIND (fast-forward, never a merge,
// never a rewrite). MAQ-304: guest pipeline agents push through the git
// relay from their staged VM copies — the host task worktree does not
// advance on its own. Every worktree-local git operation after a guest leg
// (the merge queue's rebase leg, its lease push) must run against the
// PUSHED truth or it rebases a stale branch and force-pushes over the
// guest's commits (the lease passes because the tracking ref was just
// fetched — exactly the clobber this function prevents).
//
// Returns synced=true when a fast-forward was applied; synced=false when
// the branch was already current, the tracking ref does not exist (never
// pushed), or local and remote diverged (the caller keeps its legacy
// behavior — a diverged local branch is host truth the caller must
// reconcile itself). A dirty worktree fails the merge loudly and returns
// the error — callers log it and proceed, the rebase leg then surfaces the
// same dirt through its own path.
//
// Deprecated: the merge leg uses SyncBranchToRemote, which also handles
// divergence explicitly. Kept for callers that only want a strict
// fast-forward.
func SyncBranchFastForward(dir, branch string) (bool, error) {
	remoteRef := "refs/remotes/origin/" + branch
	if !RefExistsQuiet(dir, remoteRef) {
		return false, nil
	}
	if !RefExistsQuiet(dir, "refs/heads/"+branch) {
		return false, nil // no local branch to move (the merge queue always has one; other callers skip)
	}
	// merge --ff-only operates on the CURRENT branch — refuse anything but
	// an exact match (the task worktree always has its task branch checked
	// out; a mismatch means the caller passed the wrong entry).
	current, err := CurrentBranch(dir)
	if err != nil || current != branch {
		return false, nil
	}
	remote := "origin/" + branch
	behind, err := IsAncestor(dir, branch, remote)
	if err != nil {
		return false, fmt.Errorf("merge-base --is-ancestor %s %s in %s: %w", branch, remote, dir, err)
	}
	if !behind {
		return false, nil // current, or diverged: not a fast-forward
	}
	if local, lerr := revParse(dir, branch); lerr == nil {
		if rsha, rerr := revParse(dir, remote); rerr == nil && local == rsha {
			return false, nil // identical tips: nothing to move
		}
	}
	cmd := exec.Command("git", "-C", dir, "merge", "--ff-only", remote)
	if out, err := cmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("git merge --ff-only %s in %s: %s: %w", remote, dir, string(out), err)
	}
	return true, nil
}

// SyncBranchToRemote's actions (see the function for their meaning).
const (
	SyncActionCurrent     = "current"
	SyncActionFastForward = "fast-forward"
	SyncActionUnpushed    = "unpushed"
	SyncActionReset       = "reset"
	SyncActionDirty       = "dirty"
	SyncActionSkip        = "skip"
)

// SyncBranchToRemote reconciles the checked-out local branch with the
// fetched origin/<branch> tip before the merge leg's rebase. The old
// FF-only sync silently ignored divergence, so a branch whose remote had
// been rewritten (a fixer leg pushing from another worktree, a guest
// write-back) stayed on the stale local tip; the rebase leg then rewrote
// the wrong history and the lease push erased the remote commit (MAQ-348).
//
// The returned action says exactly what was done and lets the caller decide
// whether it is safe to continue:
//
//   - "current":      local and remote are the same commit — no-op.
//   - "fast-forward": local was strictly behind → moved to the remote tip
//     (the MAQ-304 guest write-back path).
//   - "unpushed":     local is strictly ahead → fixer/agent work that has
//     not reached the remote yet; never discard it.
//   - "reset":        diverged and the tracked tree is clean → reset --hard
//     to the remote tip (the remote is authoritative).
//   - "dirty":        diverged with uncommitted tracked changes → a live leg
//     may be editing this worktree; do not touch it. The caller must return
//     the queue entry for a later pass rather than rebase the stale tree.
//   - "skip":         no local branch, no remote-tracking ref (never pushed),
//     or the worktree is not on the named branch — nothing to reconcile.
//
// The caller is expected to have fetched origin already: "the remote tip"
// means the fetched tracking ref, never a network round-trip hidden here.
func SyncBranchToRemote(dir, branch string) (string, error) {
	remote := "origin/" + branch
	if !RefExistsQuiet(dir, "refs/remotes/"+remote) {
		return SyncActionSkip, nil
	}
	if !RefExistsQuiet(dir, "refs/heads/"+branch) {
		return SyncActionSkip, nil
	}
	// All the mutations below operate on the CURRENT branch — a worktree on
	// another branch is not ours to reconcile.
	current, err := CurrentBranch(dir)
	if err != nil || current != branch {
		return SyncActionSkip, nil
	}
	local, err := revParse(dir, branch)
	if err != nil {
		return "", err
	}
	remoteTip, err := revParse(dir, remote)
	if err != nil {
		return "", err
	}
	if local == remoteTip {
		return SyncActionCurrent, nil
	}
	localBehind, err := IsAncestor(dir, local, remoteTip)
	if err != nil {
		return "", err
	}
	if localBehind {
		cmd := exec.Command("git", "-C", dir, "merge", "--ff-only", remote)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git merge --ff-only %s in %s: %s: %w", remote, dir, string(out), err)
		}
		return SyncActionFastForward, nil
	}
	remoteBehind, err := IsAncestor(dir, remoteTip, local)
	if err != nil {
		return "", err
	}
	if remoteBehind {
		return SyncActionUnpushed, nil
	}
	// Histories diverged. A clean tree can safely take the remote tip; a
	// dirty tree belongs to a live leg and must not be reset or rebased.
	dirty, err := HasUncommittedChanges(dir)
	if err != nil {
		return "", err
	}
	if dirty {
		return SyncActionDirty, nil
	}
	cmd := exec.Command("git", "-C", dir, "reset", "--hard", remote)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git reset --hard %s in %s: %s: %w", remote, dir, string(out), err)
	}
	return SyncActionReset, nil
}

// DeleteRemoteBranch deletes a branch on the remote.
func DeleteRemoteBranch(dir, branch, remote string) error {
	cmd := exec.Command("git", "-C", dir, "push", remote, "--delete", branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git push %s --delete %s: %s: %w", remote, branch, string(out), err)
	}
	return nil
}

// MergeNoFF attempts a no-fast-forward merge. Returns the merge commit SHA on success,
// or a *ConflictError if there are conflicts.
func MergeNoFF(dir, branch, baseBranch, message string) (string, error) {
	checkout := exec.Command("git", "-C", dir, "checkout", baseBranch)
	if out, err := checkout.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git checkout %s: %s: %w", baseBranch, string(out), err)
	}

	mergeCmd := exec.Command("git", "-C", dir, "merge", "--no-ff", branch, "-m", message)
	out, err := mergeCmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		if strings.Contains(outStr, "CONFLICT") || strings.Contains(outStr, "Automatic merge failed") {
			files := conflictFiles(dir)
			return "", &ConflictError{Files: files}
		}
		return "", fmt.Errorf("git merge --no-ff %s: %s: %w", branch, outStr, err)
	}

	sha, err := revParse(dir, "HEAD")
	if err != nil {
		return "", err
	}
	return sha, nil
}

// MergeSquash performs a squash merge.
func MergeSquash(dir, branch, baseBranch, message string) (string, error) {
	checkout := exec.Command("git", "-C", dir, "checkout", baseBranch)
	if out, err := checkout.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git checkout %s: %s: %w", baseBranch, string(out), err)
	}

	squashCmd := exec.Command("git", "-C", dir, "merge", "--squash", branch)
	out, err := squashCmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		if strings.Contains(outStr, "CONFLICT") || strings.Contains(outStr, "Automatic merge failed") {
			files := conflictFiles(dir)
			return "", &ConflictError{Files: files}
		}
		return "", fmt.Errorf("git merge --squash %s: %s: %w", branch, outStr, err)
	}

	commitCmd := exec.Command("git", "-C", dir, "commit", "-m", message)
	if out, err := commitCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git commit: %s: %w", string(out), err)
	}

	sha, err := revParse(dir, "HEAD")
	if err != nil {
		return "", err
	}
	return sha, nil
}

// ListUnmergedBranches returns local branches not yet merged into the given base branch.
func ListUnmergedBranches(dir, baseBranch string) ([]string, error) {
	cmd := exec.Command("git", "-C", dir, "branch", "--no-merged", baseBranch, "--format", "%(refname:short)")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git branch --no-merged %s: %w", baseBranch, err)
	}
	var branches []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			branches = append(branches, line)
		}
	}
	return branches, nil
}

// ResetHard resets the working tree and index to HEAD.
func ResetHard(dir string) error {
	return ResetHardTo(dir, "HEAD")
}

// ResetHardTo resets the working tree, index and current branch to ref (a
// commit-ish such as a PR head SHA). Used by the pipeline's pre-review sync:
// the checkout must materialize the exact tree the PR names, not a stale
// local generation.
func ResetHardTo(dir, ref string) error {
	cmd := exec.Command("git", "-C", dir, "reset", "--hard", ref)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git reset --hard %s: %s: %w", ref, string(out), err)
	}
	return nil
}

// AbortMerge aborts an in-progress merge.
func AbortMerge(dir string) error {
	cmd := exec.Command("git", "-C", dir, "merge", "--abort")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git merge --abort: %s: %w", string(out), err)
	}
	return nil
}

func conflictFiles(dir string) []string {
	cmd := exec.Command("git", "-C", dir, "diff", "--name-only", "--diff-filter=U")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	return files
}

func revParse(dir, ref string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", ref)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse %s: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}
