// Shadow-mode evaluation for ADR-0031 D1/D2 (VG-2): the dirty-tree veto at
// done. This package is deliberately pure: it computes the hypothetical
// verdict from git state and the episode metadata the caller resolved. It
// never changes a task transition and never talks to a provider — the done
// sinks (internal/db.MarkDone and scripts/maquinista-done) record the result
// as a `shadow_done` task_context row and carry on exactly as before.
package verification

import (
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Done verdict vocabulary. The shadow mode records what a blocking D1 would
// have done; `clean` and `bypassed` are both non-refusals.
const (
	DoneClean       = "clean"
	DoneWouldRefuse = "would_refuse"
	DoneBypassed    = "bypassed"
)

// Bypass reasons (ADR-0031 D2). The first is the silent-success signal
// already used by reReviewFixerTx; the second is the PR-head record written
// before a reviewer/fixer leg.
const (
	BypassCommitAfterEpisode = "commit_after_episode_start"
	BypassPRHeadMatch        = "worktree_head_matches_pr_head"
)

// DoneVerdict is one shadow evaluation. DirtyFiles is only populated when a
// tracked modification exists (untracked files are deliberately ignored:
// they cannot vanish from the PR because they were never part of it).
type DoneVerdict struct {
	Worktree       string
	Verdict        string
	DirtyFiles     []string
	Bypass         string
	EpisodeStart   time.Time
	WorktreeHead   string
	RecordedPRHead string
	Err            string
}

// DirtyTrackedFiles runs the exact ADR-0031 D1 probe:
// `git -C <worktree> status --porcelain --untracked-files=no`.
// A non-git/vanished worktree is an error (the caller logs it); an empty
// list is a clean tree.
func DirtyTrackedFiles(worktree string) ([]string, error) {
	out, err := exec.Command("git", "-C", worktree, "status", "--porcelain", "--untracked-files=no").Output()
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	files := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		// porcelain v1: XY SP PATH. Keep the path verbatim (it may start
		// or end with spaces); only strip the two status columns and the
		// separator. A rename is `old -> new`; the operator needs the
		// destination.
		path := line
		if len(path) > 3 {
			path = path[3:]
		} else if len(path) > 2 {
			path = path[2:]
		}
		if i := strings.LastIndex(path, " -> "); i >= 0 {
			path = path[i+4:]
		}
		if path != "" {
			files = append(files, path)
		}
	}
	return files, nil
}

// WorktreeHead resolves HEAD in the worktree ("" when git cannot).
func WorktreeHead(worktree string) string {
	out, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// HEADCommitTime returns the HEAD commit's committer time (the D2
// silent-success signal). Errors degrade to the zero time, which never
// bypasses.
func HEADCommitTime(worktree string) time.Time {
	out, err := exec.Command("git", "-C", worktree, "log", "-1", "--format=%ct", "HEAD").Output()
	if err != nil {
		return time.Time{}
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// EvaluateDone computes the D1 verdict including the D2 bypasses. It is the
// only place the shadow semantics live; both done sinks feed it the same
// three inputs (worktree, episode start, recorded PR head).
func EvaluateDone(worktree string, episodeStart time.Time, recordedPRHead string) DoneVerdict {
	v := DoneVerdict{
		Worktree:       worktree,
		Verdict:        DoneClean,
		EpisodeStart:   episodeStart,
		RecordedPRHead: strings.TrimSpace(recordedPRHead),
	}
	wt := strings.TrimSpace(worktree)
	if wt == "" {
		return v
	}
	files, err := DirtyTrackedFiles(wt)
	if err != nil {
		v.Err = err.Error()
		return v
	}
	if len(files) == 0 {
		return v
	}
	v.DirtyFiles = files
	v.WorktreeHead = WorktreeHead(wt)
	if v.RecordedPRHead != "" && v.WorktreeHead != "" && v.WorktreeHead == v.RecordedPRHead {
		v.Verdict = DoneBypassed
		v.Bypass = BypassPRHeadMatch
		return v
	}
	if !episodeStart.IsZero() {
		if t := HEADCommitTime(wt); !t.IsZero() && !t.Before(episodeStart) {
			v.Verdict = DoneBypassed
			v.Bypass = BypassCommitAfterEpisode
			return v
		}
	}
	v.Verdict = DoneWouldRefuse
	return v
}

