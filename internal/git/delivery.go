// delivery.go — the pre-review delivery gate (MAQ-350).
//
// A PR URL is not evidence that anything was delivered: a leg can open a
// PR from a branch that carries zero commits past origin/main (or commits
// that change zero files). Historically set-pr accepted any URL and flipped
// the task to review, spending a reviewer round on an empty diff and, in
// the worst case, letting a task read done while the work never left the
// guest. This check makes delivery an artifact fact at the verb boundary:
// the task branch is fetched through origin and must be strictly ahead of
// origin/main with a non-empty diff.
package git

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// ErrNothingDelivered is the sentinel for a branch with no deliverable
// content past the base. Callers use errors.Is to distinguish a refusal
// from an operational git failure (unreadable worktree, fetch failure).
var ErrNothingDelivered = errors.New("nothing delivered")

// NothingDeliveredError is the typed refusal. Its message is the
// human-facing announcement ("nothing delivered — 0 commits ahead of
// origin/main") and is deliberately verbatim so the task surface can echo
// it without re-deriving the cause.
type NothingDeliveredError struct {
	Branch  string
	Base    string
	Commits int
	Files   int
	Detail  string
}

func (e *NothingDeliveredError) Error() string {
	base := e.Base
	if base == "" {
		base = "origin/main"
	}
	if e.Detail != "" {
		return "nothing delivered — " + e.Detail
	}
	if e.Commits == 0 {
		return fmt.Sprintf("nothing delivered — 0 commits ahead of %s (branch %q)", base, e.Branch)
	}
	return fmt.Sprintf("nothing delivered — %d commits ahead of %s but 0 file changes (branch %q)",
		e.Commits, base, e.Branch)
}

// Unwrap makes errors.Is(err, ErrNothingDelivered) true for every refusal.
func (e *NothingDeliveredError) Unwrap() error { return ErrNothingDelivered }

// Delivery is the positive result of CheckDelivery.
type Delivery struct {
	Branch       string
	Base         string
	Head         string
	Commits      int // commits in origin/main..origin/<branch>
	Files        int // files changed in origin/main...origin/<branch>
	Additions    int
	Deletions    int
}

// CheckDelivery resolves the delivered artifact for branch in dir: fetch
// origin's main + branch tracking refs, then require
// origin/main..origin/<branch> to be non-empty AND the three-dot diff to
// touch at least one file. The remote branch is the authoritative head (a
// guest leg pushes there while the host worktree stays stale), so the
// check is on origin/<branch>, not the local checkout.
//
// Every failure to observe the artifact is a refusal: a fetch/read error
// is returned as an operational error (the caller must keep the task out
// of review either way), and empty history/diff returns the typed
// *NothingDeliveredError.
func CheckDelivery(dir, branch, base string) (Delivery, error) {
	if strings.TrimSpace(dir) == "" {
		return Delivery{}, &NothingDeliveredError{
			Branch: branch,
			Base:   base,
			Detail: "task has no worktree to resolve a delivered branch from",
		}
	}
	if base == "" {
		base = "origin/main"
	}
	baseName := strings.TrimPrefix(base, "origin/")
	if branch == "" {
		var err error
		branch, err = CurrentBranch(dir)
		if err != nil {
			return Delivery{}, err
		}
	}
	if branch == "" {
		return Delivery{}, fmt.Errorf("check delivery: empty branch in %s", dir)
	}

	// Fetch the two refs this decision needs. Scoped refspecs avoid pulling
	// every sibling task branch into the shared object store. A failed fetch
	// is only fatal when the ref is not already present: tests and offline
	// host probes may carry valid tracking refs without a reachable remote.
	if err := fetchRef(dir, baseName, "refs/remotes/"+base); err != nil && !RefExistsQuiet(dir, base) {
		return Delivery{}, fmt.Errorf("check delivery: base %s in %s: %w", base, dir, err)
	}

	// The remote branch is the authoritative head when it exists (a guest
	// leg pushes there while the host worktree stays stale). If the branch
	// was never pushed, fall back to the local branch so the verb still
	// gates on the artifact's commits rather than on push bookkeeping.
	//
	// A FAILED branch fetch must not leave a stale remote-tracking ref
	// deciding the gate: a force-pushed empty branch plus a stale ref would
	// read as delivered. Prefer the local branch in that case (it is what
	// the host verb operates on); only an offline probe with no local branch
	// falls back to the existing tracking ref.
	branchFetchErr := fetchRef(dir, branch, "refs/remotes/origin/"+branch)
	headRef := ""
	switch {
	case branchFetchErr != nil && RefExistsQuiet(dir, "refs/heads/"+branch):
		headRef = branch
	case RefExistsQuiet(dir, "refs/remotes/origin/"+branch):
		headRef = "origin/" + branch
	case RefExistsQuiet(dir, "refs/heads/"+branch):
		headRef = branch
	}
	if headRef == "" {
		return Delivery{}, &NothingDeliveredError{
			Branch: branch,
			Base:   base,
			Detail: fmt.Sprintf("branch %q has no local or origin ref (0 commits ahead of %s)", branch, base),
		}
	}

	countOut, err := runGitOutput(dir, "rev-list", "--count", base+".."+headRef)
	if err != nil {
		return Delivery{}, fmt.Errorf("check delivery: rev-list %s..%s in %s: %w", base, headRef, dir, err)
	}
	commits, err := strconv.Atoi(strings.TrimSpace(countOut))
	if err != nil {
		return Delivery{}, fmt.Errorf("check delivery: parse commit count %q: %w", countOut, err)
	}

	numstat, err := runGitOutput(dir, "diff", "--numstat", base+"..."+headRef)
	if err != nil {
		return Delivery{}, fmt.Errorf("check delivery: diff %s...%s in %s: %w", base, headRef, dir, err)
	}
	files, additions, deletions := parseNumstat(numstat)
	head, err := RevParse(dir, headRef)
	if err != nil {
		return Delivery{}, fmt.Errorf("check delivery: resolve head %s: %w", headRef, err)
	}

	if commits == 0 || files == 0 {
		return Delivery{}, &NothingDeliveredError{
			Branch:  branch,
			Base:    base,
			Commits: commits,
			Files:   files,
		}
	}
	return Delivery{
		Branch:    branch,
		Base:      base,
		Head:      head,
		Commits:   commits,
		Files:     files,
		Additions: additions,
		Deletions: deletions,
	}, nil
}

// fetchRef fetches remote's branch into the given remote-tracking ref.
func fetchRef(dir, branch, tracking string) error {
	cmd := exec.Command("git", "-C", dir, "fetch", "--quiet", "origin",
		"+refs/heads/"+branch+":"+tracking)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch origin %s: %s: %w", branch, strings.TrimSpace(string(out)), err)
	}
	return nil
}

func runGitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// parseNumstat counts changed files and sums line churn. Binary files use
// "-" in the numeric columns; they count as changed files with zero churn.
func parseNumstat(out string) (files, additions, deletions int) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			continue
		}
		files++
		if fields[0] != "-" {
			if n, err := strconv.Atoi(fields[0]); err == nil {
				additions += n
			}
		}
		if fields[1] != "-" {
			if n, err := strconv.Atoi(fields[1]); err == nil {
				deletions += n
			}
		}
	}
	return files, additions, deletions
}
