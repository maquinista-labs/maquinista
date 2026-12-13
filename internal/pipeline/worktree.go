package pipeline

// Sibling worktree provisioning for bridge-claimed tasks (MAQ-13): every
// bridged ticket must land with a usable worktree_path — the task scheduler
// refuses to spawn an implementor without one (EnsureAgent: "don't leak a
// half-spawned pane"), so a worktree-less claim loops forever. House
// convention, matching the manual incident fix this replaces:
//
//	dir    <parent>/<repoBase>.<slug>   e.g. ~/code/maquinista.maq13
//	branch <slug>                       e.g. maq13
//	base   origin/main                  (fallbacks: origin/HEAD, HEAD)
//
// The worktree is a sibling of the repo root, never inside it. Since
// ADR-0016 R-03 the repo root and base are per task: the bridge resolves a
// ticket's `repo:<slug>` label through MAQUINISTA_REPOS and calls
// EnsureIssueWorktreeFrom with that entry; label-free tickets keep the
// deployment repo + default base (today's behavior). Provisioning is best
// effort by design: a failure claims the task WITHOUT a worktree and the task
// scheduler parks it needs-human with one notification — the loud path, never
// a spawn wedge.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/maquinista-labs/maquinista/internal/git"
)

// WorktreeRepoEnv is the operator override for the repo root sibling
// worktrees are created from. Unset → the git root of the current working
// directory (the orchestrator runs from a checkout).
const WorktreeRepoEnv = "MAQUINISTA_TICKETS_REPO"

// WorktreeRepo returns the repo root worktrees are created from.
func WorktreeRepo() (string, error) {
	if r := strings.TrimSpace(os.Getenv(WorktreeRepoEnv)); r != "" {
		return r, nil
	}
	return git.RepoRoot(".")
}

// SlugFromKey derives the worktree/branch slug from a ticket key:
// "MAQ-13" → "maq13" (lowercase, [a-z0-9] kept). Empty when the key has no
// usable characters — callers must refuse to provision (git would mangle it).
func SlugFromKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SiblingDir is the house-convention path for slug's worktree: a sibling of
// repoRoot named <repoBase>.<slug> — never inside the repo.
func SiblingDir(repoRoot, slug string) string {
	return filepath.Join(filepath.Dir(repoRoot), filepath.Base(repoRoot)+"."+slug)
}

// EnsureIssueWorktree returns a usable sibling worktree for iss, resolving
// the task repo from the issue itself: a `repo:<slug>` label goes through
// MAQUINISTA_REPOS, no label uses repoRoot (the deployment repo, unchanged).
// An unknown slug/malformed registry returns the typed error — callers must
// refuse the claim, never fall back to repoRoot (ADR-0016 R-03).
func EnsureIssueWorktree(repoRoot string, iss Issue) (string, error) {
	slug, labeled := iss.RepoSlug()
	if !labeled {
		return EnsureIssueWorktreeFrom(repoRoot, "", iss)
	}
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		return "", err
	}
	entry, err := reg.Resolve(slug)
	if err != nil {
		return "", err
	}
	return EnsureIssueWorktreeFrom(entry.Path, entry.Base, iss)
}

// EnsureIssueWorktreeFrom returns a usable sibling worktree for iss in the
// task repo, creating it on first use (branch <slug> from base). An empty
// base (or the default origin/main) keeps MAQ-13's fallback ladder;
// an explicitly configured foreign base is authoritative — if it does not
// resolve, provisioning fails loudly instead of guessing another branch.
// Idempotent: an existing worktree is reused, an existing branch is attached
// (worktree removed but branch kept). Refuses to touch a non-git directory at
// the target path.
func EnsureIssueWorktreeFrom(repoRoot, base string, iss Issue) (string, error) {
	slug := SlugFromKey(iss.Key)
	if slug == "" {
		return "", fmt.Errorf("pipeline: issue %s: no slug from key %q", iss.ID, iss.Key)
	}
	dir := SiblingDir(repoRoot, slug)

	// Reuse: linked worktrees carry a .git FILE pointing at the gitdir.
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return dir, nil
	}
	if _, err := os.Stat(dir); err == nil {
		return "", fmt.Errorf("pipeline: %s exists but is not a git worktree — refusing to touch it", dir)
	}

	base, err := resolveWorktreeBase(repoRoot, base)
	if err != nil {
		return "", err
	}

	if err := git.WorktreeAddFrom(repoRoot, dir, slug, base); err != nil {
		// Branch already exists (leftover from a removed worktree, or the
		// task retried after a partial cleanup): attach it instead.
		if attachErr := git.WorktreeAttach(repoRoot, dir, slug); attachErr != nil {
			return "", fmt.Errorf("pipeline: worktree add %s (branch %s from %s): %v; attach fallback: %w", dir, slug, base, err, attachErr)
		}
	}
	return dir, nil
}

// resolveWorktreeBase applies the per-task base contract: the deployment
// default (empty or origin/main) retains MAQ-13's origin/main → origin/HEAD
// → HEAD fallback ladder; a registry-configured base must exist and is used
// verbatim.
func resolveWorktreeBase(repoRoot, base string) (string, error) {
	base = strings.TrimSpace(base)
	if base != "" && base != RepoBaseDefault {
		if !git.RefExistsQuiet(repoRoot, base) {
			return "", fmt.Errorf("pipeline: worktree base %q not found in %s", base, repoRoot)
		}
		return base, nil
	}
	base = RepoBaseDefault
	switch {
	case git.RefExistsQuiet(repoRoot, base):
	case git.RefExistsQuiet(repoRoot, "origin/HEAD"):
		base = "origin/HEAD"
	default:
		base = "HEAD"
	}
	return base, nil
}
