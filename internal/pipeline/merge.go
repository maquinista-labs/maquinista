package pipeline

// GitHub merge mode (ADR appendix EX-05). The determinism boundary extends
// to merging: instead of local git merges, the processor drives the remote
// through a single choke point — the branch is rebased onto origin's
// default, force-pushed with lease, gated on CI, then squash-merged via
// `gh`. The merge_queue entry is the driver; task and board state move in
// the same steps the local flow uses, so the audit trail is identical.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/deploy"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
)

// Merge modes (PIPELINE_MERGE_MODE). "local" is the legacy MergeNoFF path;
// "gh" drives the remote PR via the GhRunner.
const (
	MergeModeLocal = "local"
	MergeModeGH    = "gh"
)

// Checks states returned by GhRunner.PRChecks.
const (
	ChecksGreen   = "green"
	ChecksPending = "pending"
	ChecksFailed  = "failed"
	ChecksNone    = "none" // no checks configured — vacuously green
)

// ErrMergeUpConflict: the PR's base cannot be merged into the branch
// cleanly — GitHub reports HTTP 422 on the update-branch endpoint (MAQ-26).
// A deterministic conflict, not infrastructure: the local merge-up fallback
// would conflict on the same three-way inputs, so it is skipped.
var ErrMergeUpConflict = errors.New("merge-up conflict")

// ErrMergeUpRace: the branch moved since the merge-up's expected head SHA
// (HTTP 409) — e.g. a fixer pushed mid-flight. State changed underneath, so
// the entry is released for a fresh pass instead of consuming budget.
var ErrMergeUpRace = errors.New("merge-up race: branch moved")

// ErrMergeUpBranchDeleted: origin/<branch> does not resolve. Normal post-merge
// hygiene deletes the branch, so this is a state fact, not infrastructure
// (MAQ-531). The caller decides by PR state: merged → finish the done flip;
// open → one terminal failure naming the branch and its remediation, never a
// retry loop against a ref that will not come back by itself.
var ErrMergeUpBranchDeleted = errors.New("merge-up: origin branch deleted")

// ErrMergeUpAlreadyMerged: the PR is already MERGED, so update-branch has no
// branch left to move and GitHub rejects it with a 422 regardless of the
// content (MAQ-533). The caller completes the post-merge flip instead of
// treating the 422 as a deterministic conflict.
var ErrMergeUpAlreadyMerged = errors.New("merge-up: PR already merged")

// ErrMergeUpUpToDate: update-branch rejected with 422 "no new commits on the
// base branch" — the branch already contains the base, so the merge-up is a
// benign no-op, not a content conflict (MAQ-533).
var ErrMergeUpUpToDate = errors.New("merge-up: already up to date")

// prStateRunner is the optional GhRunner surface that reports the PR's
// lifecycle state ("OPEN", "CLOSED", "MERGED"). Production implements it;
// test doubles that predate it keep the normal merge path.
type prStateRunner interface {
	PRState(ctx context.Context, pr int) (string, error)
}

// prStateOf reads the PR state when the runner exposes it. A runner without
// the surface reports an empty state, which every caller treats as "unknown,
// keep the normal path".
func prStateOf(ctx context.Context, gh GhRunner, pr int) (string, error) {
	r, ok := gh.(prStateRunner)
	if !ok {
		return "", nil
	}
	state, err := r.PRState(ctx, pr)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(state), nil
}

// prIsMerged is the MAQ-531 short-circuit predicate: a merged PR means the
// merge-up leg is moot, so the queue entry goes straight to the post-merge
// flip instead of probing a branch that normal cleanup may already have
// deleted.
func prIsMerged(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "MERGED")
}

// prAlreadyMerged reports whether PR pr is MERGED. A runner without the
// optional PRState surface (or a failed lookup) reports false so callers keep
// the normal merge path; the state check is an optimisation, never a reason
// to block a real merge. Used before update-branch so an already-merged PR
// can never reach the endpoint whose 422 used to be misread as a conflict.
func prAlreadyMerged(ctx context.Context, gh GhRunner, pr int) bool {
	state, err := prStateOf(ctx, gh, pr)
	if err != nil {
		log.Printf("pipeline: PR #%d state check before merge-up failed (continuing): %v", pr, err)
		return false
	}
	return prIsMerged(state)
}

// prMergeCommitRunner is the optional GhRunner surface that reports the
// commit a merged PR landed (gh pr view --json mergeCommit). Production
// implements it; test doubles that predate it leave the merge SHA empty and
// the deploy trigger skipped.
type prMergeCommitRunner interface {
	PRMergeCommitSHA(ctx context.Context, pr int) (string, error)
}

// mergeBranchState classifies entry.Branch against origin. The remote itself
// is the authority (RemoteBranchExists), so a stale origin/<branch>
// tracking ref left by a plain non-pruning fetch cannot hide a deleted
// branch. neverPushed is the local-only approve path: a local branch with no
// origin tracking ref and no remote branch still needs the rebase/push leg
// to publish it, so it must not be classified as deleted.
func mergeBranchState(wt, branch string) (exists, neverPushed bool, err error) {
	exists, err = git.RemoteBranchExists(wt, "origin", branch)
	if err != nil || exists {
		return exists, false, err
	}
	tracking, err := git.RefExists(wt, "refs/remotes/origin/"+branch)
	if err != nil {
		return false, false, err
	}
	if tracking {
		return false, false, nil // it was pushed before; the remote deleted it
	}
	local, err := git.RefExists(wt, "refs/heads/"+branch)
	if err != nil {
		return false, false, err
	}
	return false, local, nil
}

// GhRunner abstracts the GitHub side (gh CLI in production, a fake in
// tests). Kept minimal: two reads, two writes (MAQ-16 added the PR-comment
// pair — verdict posts + human-comment reads; MAQ-26 added the branch
// update for the auto merge-up).
type GhRunner interface {
	// PRChecks returns the aggregate state of the PR's CI checks.
	PRChecks(ctx context.Context, pr int) (string, error)
	// PRMergeSquash squash-merges the PR via the API/CLI.
	PRMergeSquash(ctx context.Context, pr int) error
	// PRComments lists the PR's issue comments created after since (zero
	// since = all), oldest first. Same method serves the CommentSource
	// poller (since-cursored) and the reviewer-prompt reader (zero since).
	PRComments(ctx context.Context, pr int, since time.Time) ([]PRComment, error)
	// PRPostComment posts body as a new comment on the PR.
	PRPostComment(ctx context.Context, pr int, body string) error
	// PRUpdateBranch merges the PR's base branch into the PR branch (the
	// "Update branch" button; MAQ-26). expectedHeadSHA is the branch tip the
	// caller observed — GitHub rejects with HTTP 409 when the branch has
	// moved (mapped to ErrMergeUpRace). A 422 — base cannot merge cleanly —
	// maps to ErrMergeUpConflict.
	PRUpdateBranch(ctx context.Context, pr int, expectedHeadSHA string) error
	// PRExistsForHead returns the URL of the open PR whose head is the given
	// branch, or "" when none exists (MAQ-320: the drainer's adopt-first
	// step — a retry must never open a second PR).
	PRExistsForHead(ctx context.Context, branch string) (string, error)
	// PROpenForKey returns the URL of the open PR whose title or body
	// carries the bracketed ticket key ("[MAQ-293]" for key MAQ-293), or ""
	// when none does (MAQ-318: the writeback's key match — a PR a role
	// opened from its own branch name is still the task's PR; head-branch
	// equality alone produced the invisible ready_to_merge task). Runs only
	// when the branch match found nothing.
	PROpenForKey(ctx context.Context, key string) (string, error)
	// PRCreate opens a PR from head with the given title/body and returns
	// the new PR's URL (MAQ-320: the drainer's create fallback).
	PRCreate(ctx context.Context, head, title, body string) (string, error)
}

// MergeConfig carries the merge-mode knobs plus the GhRunner. Gh is nil in
// local mode; the wiring layer injects the real runner (gh binary).
type MergeConfig struct {
	Mode      string
	AutoMerge bool // false: entries wait for the approve verb even in gh mode
	// MergeAgent arms the merger-agent conflict leg (MAQ-15): a rebase
	// conflict parks an episode marker and releases the entry for the
	// dispatch loop's merger agent instead of parking needs-human
	// immediately. false (default): conflicts park needs-human as before.
	MergeAgent bool
	// MaxAttempts caps how many times an auto-merged entry may reclaim a
	// red PR before the task is parked needs-human (EX-06: the release-
	// and-reclaim loop otherwise spams forever). 0 → default 5. The merger
	// conflict leg consumes the SAME budget (MAQ-15): each armed merger
	// episode is one attempt.
	MaxAttempts int
	Gh          GhRunner
	// Card posts the MAQ-333 Approvals-topic card on every park fan-out
	// (the bot's ApprovalHandler, wired at the cmd layer). nil skips the
	// card leg — the merge arms' other fan-out surfaces are unaffected.
	Card ApprovalCardPoster
	// SessionName and KillWindow are the force-approve retire seam: the
	// --force transition marks a live fixer dead in the same tx as the task
	// flip, then tears its pane down here after commit. nil KillWindow still
	// releases the DB row (the live slot); the pane cleanup is best-effort.
	SessionName string
	KillWindow  func(session, windowID string) error
}

// defaultMergeAttempts is the CI retry cap when MAQUINISTA_MERGE_ATTEMPTS_MAX
// is unset. A cap of 5 gives a flaky PR room to recover while bounding the
// churn.
const defaultMergeAttempts = 5

// truthyEnv is the accepted spelling set for boolean env knobs (EX-06: the
// reviewer nit — AUTO_MERGE used to accept only 1/TRUE spellings).
var truthyEnv = map[string]bool{
	"1": true, "t": true, "true": true, "y": true, "yes": true,
}

// MergeConfigFromEnv reads PIPELINE_MERGE_MODE ("local"|"gh"),
// PIPELINE_AUTO_MERGE (1/true/yes…, default 0), PIPELINE_MERGE_AGENT
// (truthy → merger-agent conflict leg, default 0) and
// MAQUINISTA_MERGE_ATTEMPTS_MAX (default 5). The GhRunner is wired by the
// caller — env only selects behavior, never binaries.
func MergeConfigFromEnv() MergeConfig {
	cfg := MergeConfig{Mode: MergeModeLocal, MaxAttempts: defaultMergeAttempts}
	if v := os.Getenv("PIPELINE_MERGE_MODE"); v == MergeModeGH {
		cfg.Mode = MergeModeGH
	}
	if truthyEnv[strings.ToLower(os.Getenv("PIPELINE_AUTO_MERGE"))] {
		cfg.AutoMerge = true
	}
	if truthyEnv[strings.ToLower(os.Getenv("PIPELINE_MERGE_AGENT"))] {
		cfg.MergeAgent = true
	}
	if v := os.Getenv("MAQUINISTA_MERGE_ATTEMPTS_MAX"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxAttempts = n
		} else {
			log.Printf("pipeline: invalid MAQUINISTA_MERGE_ATTEMPTS_MAX %q — using %d", v, cfg.MaxAttempts)
		}
	}
	return cfg
}

var prURLNum = regexp.MustCompile(`/pull/(-?\d+)(?:[/?#].*)?$`)

// ErrPRNumberNotPositive marks the poisoned-PR class (MAQ-485): a pull URL
// whose number is 0 or negative is never a real PR. The parser tolerates a
// trailing path/query/fragment (e.g. /pull/5/files) so a poisoned number
// cannot slip through behind a suffix. Callers that can heal (the dispatch
// sweep) test for this sentinel; everything else treats it as an ordinary
// parse failure.
var ErrPRNumberNotPositive = errors.New("PR number must be positive")

// prFromPullURL extracts the PR number from a GitHub pull URL.
func prFromPullURL(url string) (int, error) {
	m := prURLNum.FindStringSubmatch(url)
	if m == nil {
		return 0, fmt.Errorf("pipeline: not a GitHub pull URL: %q", url)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, fmt.Errorf("pipeline: invalid PR number in %q: %w", url, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("pipeline: invalid PR URL %q: %w", url, ErrPRNumberNotPositive)
	}
	return n, nil
}

// taskMergeInfo is the slice of the task row the merge flow needs (the
// shared Task struct does not carry the pipeline columns).
type taskMergeInfo struct {
	Status       string
	PRURL        string
	WorktreePath string
	IssueID      string
}

func loadTaskMergeInfo(pool *pgxpool.Pool, taskID string) (*taskMergeInfo, error) {
	var status string
	var prURL, worktree *string
	var metadata []byte
	err := pool.QueryRow(context.Background(), `
		SELECT status, pr_url, worktree_path, metadata FROM tasks WHERE id = $1
	`, taskID).Scan(&status, &prURL, &worktree, &metadata)
	if err != nil {
		return nil, fmt.Errorf("pipeline: loading merge info for %s: %w", taskID, err)
	}
	info := &taskMergeInfo{Status: status}
	if prURL != nil {
		info.PRURL = *prURL
	}
	if worktree != nil {
		info.WorktreePath = *worktree
	}
	if len(metadata) > 0 {
		var md map[string]any
		if err := json.Unmarshal(metadata, &md); err == nil {
			if id, ok := md["ticket_issue_id"].(string); ok {
				info.IssueID = id
			}
		}
	}
	return info, nil
}

// mergeRetryCooldown is the minimum gap between two automatic re-enqueues of
// the same task's merge (MAQUINISTA_MERGE_RETRY_COOLDOWN, default 30m). A
// human approve bypasses it: RunMergeOnApprove enqueues on demand.
func mergeRetryCooldown() time.Duration {
	def := 30 * time.Minute
	v := strings.TrimSpace(os.Getenv("MAQUINISTA_MERGE_RETRY_COOLDOWN"))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		log.Printf("pipeline: invalid MAQUINISTA_MERGE_RETRY_COOLDOWN %q — using %s", v, def)
		return def
	}
	return d
}

// mergeFailsMax is how many consecutive terminal merge failures park the task
// for a human instead of re-enqueueing it (MAQUINISTA_MERGE_FAILS_MAX,
// default 3, minimum 1).
func mergeFailsMax() int {
	def := 3
	v := strings.TrimSpace(os.Getenv("MAQUINISTA_MERGE_FAILS_MAX"))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		log.Printf("pipeline: invalid MAQUINISTA_MERGE_FAILS_MAX %q — using %d", v, def)
		return def
	}
	return n
}

// parkExhaustedMerge parks a ready_to_merge task whose merge failed maxFails
// times against the same commit: status → pending_approval behind the usual
// guarded single-winner UPDATE, one observation, one 🆘 in the pipeline topic,
// ONE Approvals-topic card. Returns false when the task was no longer
// ready_to_merge (already parked, merged, or claimed elsewhere).
func parkExhaustedMerge(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, taskID string, fails int, lastFail time.Time, sha string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    status = 'pending_approval'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID)
	if err != nil {
		return false, fmt.Errorf("pipeline: parking exhausted merge %s: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	// Name the tree the budget was spent on (MAQ-353): "3 failures" alone read
	// as a permanent verdict on the task, and humans re-approved a branch whose
	// counter had nothing left to spend.
	tree := "this branch (tip unpinned)"
	if sha != "" {
		tree = "commit " + shortSHA(sha)
	}
	summary := fmt.Sprintf("The merge failed %d times against %s (last attempt %s); the queue stopped auto-retrying.",
		fails, tree, lastFail.UTC().Format(time.RFC3339))
	db.AddObservation(pool, taskID, "merger", "Merge retry cap hit. "+summary)
	notifyTaskf(ctx, pool, taskID, "🆘 Merge retry cap reached — %s: %s Re-approve to retry the merge — that enqueues a fresh entry with a fresh budget; pushing a fix starts one too.",
		taskTitle(ctx, pool, taskID), summary)
	parkFanout{card: cfg.Card}.notify(ctx, pool, taskID, summary)
	log.Printf("pipeline: merge %s parked after %d failures against %s", taskID, fails, tree)
	return true, nil
}

// RunMergeEnqueuePass enqueues merge_queue entries for pipeline tasks that
// landed in ready_to_merge with a PR URL and a worktree, but have no live
// queue entry yet. Returns the number of entries created. No-op in local
// mode (the legacy engine owns local merges).
func RunMergeEnqueuePass(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig) (int, error) {
	if cfg.Mode != MergeModeGH {
		return 0, nil
	}
	// The cooldown reads a failure only while it is newer than the current
	// arming (t.status_since, maintained by the tasks_status_since trigger).
	// A failure the task has already recovered from — a push, a fresh verdict,
	// a human approve or a healed conflict all move the task out of
	// ready_to_merge and back in — no longer throttles the new tree: live 13/12,
	// a green #165 (gate re-passed at 20:02) sat armed behind the 19:55 failure's
	// 30m clock and waited 23 minutes for a merge nothing was going to stop.
	// Repeated failures with no re-arming keep status_since older than the
	// failure, so the hot-loop guard is unchanged (and the per-commit budget
	// still caps the same tree).
	rows, err := pool.Query(ctx, `
		SELECT t.id,
		       COALESCE(t.worktree_path, ''),
		       COALESCE(t.pr_url, ''),
		       COALESCE((SELECT max(f.completed_at) FROM merge_queue f
		                 WHERE f.task_id = t.id AND f.status = 'failed'
		                   AND f.completed_at > COALESCE(t.status_since, 'epoch'::timestamptz)),
		               'epoch'::timestamptz) AS last_fail_at
		FROM   tasks t
		WHERE  t.status = 'ready_to_merge'
		  AND  t.pr_url IS NOT NULL
		  AND  t.worktree_path IS NOT NULL
		  AND  NOT EXISTS (
		       SELECT 1 FROM merge_queue q
		       WHERE  q.task_id = t.id
		         AND  q.status IN ('pending','merging'))
	`)
	if err != nil {
		return 0, fmt.Errorf("pipeline: merge enqueue pass: %w", err)
	}
	defer rows.Close()

	type candidate struct {
		id, worktree, prURL string
		lastFail            time.Time
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.worktree, &c.prURL, &c.lastFail); err != nil {
			return 0, fmt.Errorf("pipeline: merge enqueue scan: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("pipeline: merge enqueue rows: %w", err)
	}

	enqueued := 0
	cooldown, maxFails := mergeRetryCooldown(), mergeFailsMax()
	for _, c := range candidates {
		// ADR-0016 decision 5 / R-05: never enqueue a merge whose worktree
		// belongs to a different repo than the PR it would drive. The branch
		// and base are derived from the worktree, so a mislabeled ticket used
		// to push the wrong tree at the PR (the MAQ-62 pending_approval
		// failure). Park needs-human and name BOTH URLs; never guess/re-parent.
		if originURL, originRepo, prRepo, mismatch := mergeRepoMismatch(c.worktree, c.prURL); mismatch {
			if _, err := parkMergeRepoMismatch(ctx, pool, parkFanout{card: cfg.Card}, c.id, c.worktree, c.prURL, originURL, originRepo, prRepo); err != nil {
				return enqueued, err
			}
			continue
		}
		// Two state-based guards keep a failing merge from being re-enqueued on
		// every drain tick (both survive restarts: the queue rows are the state).
		//   1. maxFails terminal failures against the SAME tree park the task for
		//      a human (ONE card) instead of feeding the loop forever; and
		//   2. below the cap, a failure younger than the cooldown holds the
		//      re-enqueue, so a persistent failure retries on a slow cadence
		//      instead of a 20 s hot loop.
		// Live-found 12/12: one already-merged PR's entry kept failing, the pass
		// re-enqueued it every 20 s for 12 h and every terminal entry fanned out
		// a fresh Approvals card — 1324 identical cards, one per tick.
		//
		// MAQ-353: the cap is spent against a COMMIT, not against the task's
		// lifetime (see db.CountMergeFailuresForCommit), so the cooldown is
		// checked first and the budget last — resolving the tip costs a fetch
		// and a held retry must not pay for it.
		if time.Since(c.lastFail) < cooldown {
			log.Printf("pipeline: merge enqueue %s held — last failure %s ago (< %s cooldown)",
				c.id, time.Since(c.lastFail).Round(time.Second), cooldown)
			continue
		}
		branch, err := git.CurrentBranch(c.worktree)
		if err != nil {
			log.Printf("pipeline: merge enqueue %s: worktree %s unreadable: %v", c.id, c.worktree, err)
			continue
		}
		// The tree this attempt would merge. Unresolved (failed fetch, deleted
		// branch) counts the unscoped failures instead: the pass holds no basis
		// to judge a commit it could not read, and the cooldown still throttles.
		sha, shaErr := resolveRemoteTip(c.worktree, branch)
		if shaErr != nil {
			log.Printf("pipeline: merge enqueue %s: pinning tip of %s: %v — counting failures without a commit",
				c.id, branch, shaErr)
			sha = ""
		}
		fails, err := db.CountMergeFailuresForCommit(pool, c.id, sha)
		if err != nil {
			return enqueued, fmt.Errorf("pipeline: merge enqueue %s: %w", c.id, err)
		}
		if fails >= maxFails {
			if _, err := parkExhaustedMerge(ctx, pool, cfg, c.id, fails, c.lastFail, sha); err != nil {
				return enqueued, err
			}
			continue
		}
		base, err := defaultBranch(c.worktree)
		if err != nil {
			base = "main"
		}
		// The PIN is stamped here as well as at claim time (MAQ-352): the entry
		// records the commit it was enqueued for, so a failure recorded on the
		// CI or rebase leg — both of which run before the gate pins the tip —
		// still lands against a commit and spends the right budget.
		if err := db.EnqueueMerge(pool, c.id, "merger", branch, c.worktree, base, sha); err != nil {
			return enqueued, fmt.Errorf("pipeline: merge enqueue %s: %w", c.id, err)
		}
		enqueued++
	}
	return enqueued, nil
}

// defaultBranch resolves the remote default branch (origin/HEAD).
func defaultBranch(worktree string) (string, error) {
	return git.SymbolicRefRemoteHead(worktree, "origin")
}

// repoIdentityFromPRURL extracts the owner/repo a GitHub pull URL targets.
// The PR suffix is dropped before reusing the same normalization as git
// remotes, so https://github.com/o/r/pull/7 and git@github.com:o/r.git
// compare equal.
func repoIdentityFromPRURL(prURL string) string {
	u := strings.TrimSpace(prURL)
	if i := strings.LastIndex(u, "/pull/"); i >= 0 {
		u = u[:i]
	}
	return repoSlugFromRemote(u)
}

// mergeRepoMismatch compares the task worktree's origin remote with the repo
// the task's PR targets (ADR-0016 decision 5 / R-05). originURL and the two
// resolved identities are returned for the observation.
//
// The comparison is deliberately one-sided: only two readable identities can
// prove a mismatch. An unreadable remote or a local-path origin (the test/CI
// fixtures, and deployments whose origin is itself a local mirror) yields no
// evidence and keeps the normal path unchanged, rather than parking on a
// guess. That matches the ADR's "cheap insurance", not a new gate.
func mergeRepoMismatch(worktree, prURL string) (originURL, originRepo, prRepo string, mismatch bool) {
	originURL, err := git.RemoteURL(worktree, "origin")
	if err != nil {
		log.Printf("pipeline: merge repo guard: worktree %s origin unreadable: %v — comparison skipped", worktree, err)
		return "", "", "", false
	}
	originRepo = repoSlugFromRemote(originURL)
	prRepo = repoIdentityFromPRURL(prURL)
	if originRepo == "" || prRepo == "" {
		log.Printf("pipeline: merge repo guard: cannot compare origin %q (repo %q) with PR %q (repo %q) — comparison skipped",
			originURL, originRepo, prURL, prRepo)
		return originURL, originRepo, prRepo, false
	}
	return originURL, originRepo, prRepo, !strings.EqualFold(originRepo, prRepo)
}

// parkMergeRepoMismatch refuses the merge (either enqueue door, or a claimed
// entry from before the guard): the task flips to pending_approval behind the
// usual guarded single-winner UPDATE and records ONE observation naming both
// the worktree origin and the PR URL/repo. It never re-parents the PR or
// rewrites the worktree — a human decides which side is wrong.
func parkMergeRepoMismatch(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, taskID, worktree, prURL, originURL, originRepo, prRepo string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    status = 'pending_approval'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID)
	if err != nil {
		return false, fmt.Errorf("pipeline: parking repo-mismatched merge %s: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	summary := fmt.Sprintf("Merge refused: the task worktree's origin is %s (%s), but PR %s targets %s — they are different repos, so the queue would derive the branch/base from the wrong tree. Nothing was merged or re-parented. Fix the ticket's repo label or the worktree, then requeue/re-approve. (worktree: %s)",
		originURL, originRepo, prURL, prRepo, worktree)
	db.AddObservation(pool, taskID, "merger", summary)
	notifyTaskf(ctx, pool, taskID, "🆘 Merge refused — %s: %s", taskTitle(ctx, pool, taskID), summary)
	fan.notify(ctx, pool, taskID, summary)
	log.Printf("pipeline: merge %s refused — worktree origin %s (%s) != PR repo %s (%s)", taskID, originURL, originRepo, prURL, prRepo)
	return true, nil
}

// mergeEnqueuePass is the dispatch-loop arm of the gh merge flow: enqueue
// merge_queue entries for ready_to_merge tasks (no-op outside gh mode).
func mergeEnqueuePass(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := RunMergeEnqueuePass(ctx, pool, MergeConfigFromEnv())
	return err
}

// ---- daemon-native merge executor (MAQ-21) ------------------------------
//
// The queue used to be drained by an EXTERNAL executor: a bash loop
// (merge-watcher.service → ~/.local/bin/merge-watcher.sh) that re-ran
// `maquinista approve` against ready_to_merge tasks. Two executors drift —
// the bash loop cannot reuse the daemon's guarded transitions, needed
// hand-fixes (the 03/10 attempt-counter flood: 128 duplicate notifies), and
// was always interim. RunMergeDrain moves execution into the orchestrator:
// one pending entry per tick, oldest first, straight through
// ProcessMergeGH (rebase → CI gate → quality gate → squash). Exactly-once
// by claim: the 'merging' status is held for the duration and every
// terminal arm records queue+task state before returning. No second
// executor may poll beside it — with the daemon draining, the watcher unit
// and script retire.

// mergeDrainInterval is the idle poll cadence of the daemon merge executor.
// One entry per tick also bounds concurrency: a merge holds its worktree
// for the rebase+gate duration (~3–5 min budget), and processing entries in
// claim order serially keeps the queue FIFO.
const mergeDrainInterval = 10 * time.Second

// RunMergeDrainPass is one iteration of the daemon merge executor: claim
// the oldest pending merge_queue entry and drive it through ProcessMergeGH.
// processed=false when the queue is empty or the executor is inert
// (non-gh mode, or auto-merge off — those merges belong to the approve
// verb, which bypasses the auto-merge gate for one merge at a time; a
// drain pass would only churn claim→release against it).
//
// ProcessMergeGH returns an error only on infrastructure trouble (DB down,
// unreadable task row). No terminal arm recorded → the entry is released
// back to 'pending' so a later pass retries; ReleaseMergeEntry's 'merging'
// guard keeps an entry that raced to a terminal state safe.
func RunMergeDrainPass(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID string) (processed bool, err error) {
	if cfg.Mode != MergeModeGH || !cfg.AutoMerge {
		return false, nil
	}
	if cfg.Gh == nil {
		return false, fmt.Errorf("pipeline: merge drain requires a GhRunner")
	}
	entry, err := db.ClaimMergeEntry(pool)
	if err != nil {
		return false, fmt.Errorf("pipeline: merge drain claim: %w", err)
	}
	if entry == nil {
		return false, nil
	}
	log.Printf("pipeline: merge drain: entry %d claimed (task %s, branch %s → %s)",
		entry.ID, entry.TaskID, entry.Branch, entry.BaseBranch)
	if err := ProcessMergeGH(ctx, pool, cfg, prov, teamID, entry); err != nil {
		if rerr := db.ReleaseMergeEntry(pool, entry.ID); rerr != nil {
			log.Printf("pipeline: merge drain: releasing entry %d after error: %v", entry.ID, rerr)
		}
		return true, fmt.Errorf("pipeline: merge drain entry %d (task %s): %w", entry.ID, entry.TaskID, err)
	}
	return true, nil
}

// mergeStaleClaimThreshold bounds how old a 'merging' claim may get before
// the drain's startup reconcile releases it. A legitimate hold is one full
// pass — fetch/rebase + CI check + quality gate (10m build + 10m test
// budgets) — so the threshold must clear that with margin: a reconcile
// must never steal an in-flight pass out from under its executor.
const mergeStaleClaimThreshold = 30 * time.Minute

// reconcileStaleMerging recovers entries a dead executor left in 'merging'
// (daemon or approve CLI killed mid-pass — claims are not leased, so
// without this the entry wedges forever: approve's enqueue dedups on
// pending/merging and every claimer only picks 'pending'). Runs once at
// drain startup: below the threshold no in-flight pass can be touched, and
// at startup the only possible concurrent claimer is a manual `maquinista
// approve`, which the same threshold covers.
func reconcileStaleMerging(pool *pgxpool.Pool) {
	ids, err := db.ReleaseStaleMergeEntries(pool, mergeStaleClaimThreshold)
	if err != nil {
		log.Printf("pipeline: merge drain: stale-claim reconcile: %v", err)
		return
	}
	if len(ids) > 0 {
		log.Printf("pipeline: merge drain: released stale 'merging' claims %v — previous executor died mid-pass", ids)
	}
}

// RunMergeDrain runs the daemon merge executor until ctx is cancelled: one
// merge attempt per tick, oldest entry first. Runs only in gh mode with
// auto-merge on; otherwise it exits immediately (the approve verb owns
// those merges) — callers can start it unconditionally alongside the
// dispatch loop.
func RunMergeDrain(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID string) {
	if cfg.Mode != MergeModeGH || !cfg.AutoMerge {
		log.Printf("pipeline: merge drain: inert (mode=%q auto_merge=%v) — merges wait for the approve verb", cfg.Mode, cfg.AutoMerge)
		return
	}
	reconcileStaleMerging(pool)
	ticker := time.NewTicker(mergeDrainInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := RunMergeDrainPass(ctx, pool, cfg, prov, teamID); err != nil {
			log.Printf("%v", err)
		}
	}
}

// ProcessMergeGH runs one merge attempt for a claimed queue entry in gh
// mode. Every terminal outcome records queue + task + observation state and
// returns nil; only infrastructure errors return an error.
func ProcessMergeGH(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID string, entry *db.MergeQueueEntry) error {
	taskID := entry.TaskID
	// MAQ-34: one fan-out instance serves every park/failure arm below.
	fan := parkFanout{gh: ghPoster(cfg.Gh), prov: prov, card: cfg.Card}

	// Human gate: without auto-merge the entry waits for the approve verb.
	if !cfg.AutoMerge {
		if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
			return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
		}
		log.Printf("pipeline: merge %s waiting for approval (auto-merge off)", taskID)
		return nil
	}

	if cfg.Gh == nil {
		return fmt.Errorf("pipeline: gh mode requires a GhRunner")
	}

	info, err := loadTaskMergeInfo(pool, taskID)
	if err != nil {
		return err
	}
	// Status guard: only merge ready_to_merge tasks. The merger episode
	// flips the task to pending_approval atomically with its queue-entry
	// landing — a processor that claimed the entry just before that must
	// release, not merge a parked task behind a needs-human verdict.
	if info.Status != "ready_to_merge" {
		if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
			return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
		}
		log.Printf("pipeline: merge %s skipped — task status %q (entry released)", taskID, info.Status)
		return nil
	}
	// Merger-episode guard (MAQ-15): while a merger agent is resolving a
	// conflict — live pane, or an armed marker no verdict consumed yet —
	// the entry is released untouched. Rebasing a worktree the merger is
	// mid-resolution in would corrupt the episode; re-processing would
	// double-arm it.
	if cfg.MergeAgent {
		pending, err := mergerEpisodePending(ctx, pool, taskID)
		if err != nil {
			log.Printf("pipeline: merge %s: merger episode check: %v", taskID, err)
		}
		if pending {
			if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
				return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
			}
			log.Printf("pipeline: merge %s: merger episode in flight — entry released for a later pass", taskID)
			return nil
		}
	}
	pr, err := prFromPullURL(info.PRURL)
	if err != nil {
		// Bad/unset PR URL: the work is done but the merge machinery
		// cannot run — record failed so the queue shows it instead of
		// wedging the entry in 'merging'.
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("cannot resolve PR: %v", err))
	}
	if info.WorktreePath == "" {
		return failMerge(ctx, pool, fan, entry.ID, taskID, "task has no worktree to merge from")
	}
	wt := info.WorktreePath
	// Defense in depth for entries created before the enqueue guard (or by a
	// manual approve over an old pending row): a claimed mismatch must never
	// reach the rebase/push/squash legs. Fail the entry, park the task, and
	// fan out the same observation the enqueue door writes.
	if originURL, originRepo, prRepo, mismatch := mergeRepoMismatch(wt, info.PRURL); mismatch {
		reason := fmt.Sprintf("repo mismatch: worktree origin %s (%s) != PR %s (%s)", originURL, originRepo, info.PRURL, prRepo)
		if err := db.FailMerge(pool, entry.ID, reason); err != nil {
			return fmt.Errorf("pipeline: failing repo-mismatched merge %d: %w", entry.ID, err)
		}
		if _, err := parkMergeRepoMismatch(ctx, pool, fan, taskID, wt, info.PRURL, originURL, originRepo, prRepo); err != nil {
			return err
		}
		return nil
	}

	base, err := defaultBranch(wt)
	if err != nil {
		base = entry.BaseBranch
	}

	// MAQ-531: a PR that is already merged has nothing left to update. In
	// particular, normal post-merge cleanup deletes origin/<branch>, so the
	// old path either failed merge-up forever or re-pushed a branch nobody
	// needs. Query the PR state at pickup and go straight to the post-merge
	// flip; the merged entry must never enter the merge-up leg.
	if state, stateErr := prStateOf(ctx, cfg.Gh, pr); stateErr != nil {
		log.Printf("pipeline: merge %s: PR #%d state check failed (continuing): %v", taskID, pr, stateErr)
	} else if prIsMerged(state) {
		log.Printf("pipeline: merge %s: PR #%d is already MERGED — skipping merge-up/gates and completing the done flip", taskID, pr)
		return completeAlreadyMergedMergeGH(ctx, pool, cfg, fan, prov, teamID, entry, info, wt, base, pr)
	}

	// MAQ-25: the merge leg's pickup marker on the PR — the gate is about
	// to run for real (human gate, status guard and merger-episode guard
	// all passed). Best effort, deduped once per PR by needle scan: the
	// release-and-reclaim loop re-runs this pass per attempt.
	postPickupComment(ctx, pool, cfg.Gh, taskID, mergePickupNeedle, mergePickupBody(taskIssueKey(ctx, pool, taskID)))

	// 1. Sync the branch with the remote and fold the base in.
	if err := git.Fetch(wt, "origin"); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("git fetch failed: %v", err))
	}
	// MAQ-531: a missing origin/<branch> is a state fact, not a rebase
	// problem. Classify it before Sync/rebase can recreate the ref or hit a
	// conflict: merged → done flip; open → one failure + park. Ask the
	// remote, not the tracking ref: `git fetch` without --prune leaves a
	// deleted branch looking present. A local-only branch (never pushed) is
	// not deleted — the rebase/push leg below still publishes it.
	if exists, neverPushed, err := mergeBranchState(wt, entry.Branch); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("mergeability check failed: %v", err))
	} else if !exists && !neverPushed {
		return handleMergeUpBranchDeleted(ctx, pool, cfg, prov, teamID, entry, info, wt, base, pr)
	} else if neverPushed {
		log.Printf("pipeline: merge %s: branch %s exists only locally — the rebase/push leg will publish it", taskID, entry.Branch)
	}
	// MAQ-304/348: reconcile the worktree's local branch with the fetched
	// remote before anything worktree-local runs. The old FF-only sync left
	// a diverged branch on its stale local tip; the rebase leg then rewrote
	// the wrong history and the lease push erased the remote commit. The
	// action distinguishes guest write-back (fast-forward), unpushed fixer
	// work (keep), a clean divergence (reset to the remote) and a live dirty
	// tree (defer below rather than rebase the wrong branch).
	syncAction := ""
	if action, serr := git.SyncBranchToRemote(wt, entry.Branch); serr != nil {
		log.Printf("pipeline: merge %s: sync of %s failed (continuing — the rebase leg will surface the state): %v", taskID, entry.Branch, serr)
	} else {
		syncAction = action
		switch action {
		case git.SyncActionFastForward:
			log.Printf("pipeline: merge %s: branch %s fast-forwarded to origin/<branch> (guest push materialized)", taskID, entry.Branch)
		case git.SyncActionReset:
			log.Printf("pipeline: merge %s: branch %s diverged with a clean tree — reset to origin/<branch>", taskID, entry.Branch)
		case git.SyncActionUnpushed:
			log.Printf("pipeline: merge %s: branch %s has unpushed commits — kept (not overwritten)", taskID, entry.Branch)
		case git.SyncActionDirty:
			log.Printf("pipeline: merge %s: branch %s diverged with uncommitted changes — deferring if a rebase is needed", taskID, entry.Branch)
		}
	}
	// Up-to-date fast path (MAQ-26): the remote branch already contains the
	// base — a prior pass's clean rebase-push, or an auto merge-up waiting
	// out its CI. Skip the rebase: it could only re-conflict (or silently
	// drop the merge-up's merge commit) and re-push what is already on the
	// remote. Everything downstream reads origin/<branch>, so what is gated
	// and merged is exactly what GitHub holds. A branch never pushed at all
	// (approve-verb paths work off a local-only branch) has nothing to
	// fast-path on — the rebase leg runs and the push creates the ref. Probe
	// the remote again so a branch deleted mid-pass cannot be fast-pathed
	// off its stale tracking ref.
	upToDate := false
	if exists, err := git.RemoteBranchExists(wt, "origin", entry.Branch); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("mergeability check failed: %v", err))
	} else if exists {
		upToDate, err = git.IsAncestor(wt, "origin/"+base, "origin/"+entry.Branch)
		if err != nil {
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("mergeability check failed: %v", err))
		}
	}
	if !upToDate {
		// A diverged branch with uncommitted tracked changes belongs to a
		// live leg. Rebasing here would rewrite the stale tree and the lease
		// push would drop the remote commit; defer instead of guessing.
		if syncAction == git.SyncActionDirty {
			if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
				return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
			}
			log.Printf("pipeline: merge %s: %s diverged and dirty — entry released for a later pass (no rebase)", taskID, entry.Branch)
			return nil
		}
		if _, err := git.Rebase(wt, "origin/"+base); err != nil {
			conflictErr, ok := err.(*git.ConflictError)
			if !ok {
				return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("rebase onto %s failed: %v", base, err))
			}
			// MAQ-15: under PIPELINE_MERGE_AGENT the conflict arms a merger
			// episode (marker + released entry; the dispatch loop spawns the
			// agent) instead of parking needs-human immediately.
			if cfg.MergeAgent {
				return armMergeConflictAgent(ctx, pool, cfg, fan, entry, base, conflictErr)
			}
			// MAQ-26: otherwise attempt an automatic merge-up before any
			// human gets pinged — a stale branch that merges cleanly heals
			// here, on the branch ref, never in the task worktree.
			return mergeUpAfterConflict(ctx, pool, cfg, prov, teamID, entry, info, wt, base, pr, conflictErr)
		}

		// 2. Publish the rebased branch (lease-guarded force push).
		if err := git.PushForceWithLease(wt, entry.Branch, "origin"); err != nil {
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("push failed: %v", err))
		}
	}

	// 3–8. Gates, squash, bookkeeping, cleanup.
	return finishMergeGH(ctx, pool, cfg, fan, prov, teamID, entry, info, wt, base, pr)
}

// finishMergeGH runs steps 3–8 of the gh merge flow (CI gate → pin the gated
// SHA → build/test gate → squash-merge → bookkeeping → board sync → cleanup)
// for a branch whose remote tip already contains the base: either the
// caller's clean rebase + lease push, or an auto merge-up (MAQ-26) that
// folded the base in on the ref. Every git read targets origin/<branch> —
// the remote state — never the task worktree copy, which the merge-up path
// deliberately leaves untouched (a fixer may be working there).
//
// The gate is pinned to one immutable SHA (MAQ-352): origin/<branch> is a
// moving ref, so the tip is resolved once, gated by SHA, and re-resolved
// before the squash — a tip that moved mid-gate discards the verdict and
// re-gates instead of merging a commit no gate saw.
func finishMergeGH(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, fan parkFanout, prov TicketProvider, teamID string, entry *db.MergeQueueEntry, info *taskMergeInfo, wt, base string, pr int) error {
	taskID := entry.TaskID

	// 3. CI gate: pending → release for a later pass; failed → park needs-human.
	checks, err := cfg.Gh.PRChecks(ctx, pr)
	if err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("gh pr checks failed: %v", err))
	}
	// Normalize the cap: struct-literal callers (tests, RunMergeOnApprove)
	// leave MaxAttempts at the zero value, which must mean the default —
	// a 0 cap would park a red PR on its first failure.
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMergeAttempts
	}
	switch checks {
	case ChecksPending:
		// CI still running: release for a later pass; the worker keeps
		// pushing (fail-forward).
		db.AddObservation(pool, taskID, "merger",
			fmt.Sprintf("PR #%d checks still running — merge deferred; work continues.", pr))
		if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
			return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
		}
		log.Printf("pipeline: merge %s waiting for CI on PR #%d", taskID, pr)
		return nil
	case ChecksFailed:
		// Cap the reclaim loop (EX-06): a red PR under AUTO_MERGE=1
		// otherwise releases and re-claims forever. Below cap: release
		// with exactly one 🟥 gate-red one-liner (the attempts bump bounds
		// the note to once per distinct red, not once per pass). At cap:
		// entry failed, task parked needs-human, one question out.
		attempts, err := db.BumpMergeAttempts(pool, entry.ID)
		if err != nil {
			return fmt.Errorf("pipeline: bumping attempts %d: %w", entry.ID, err)
		}
		if attempts < maxAttempts {
			if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
				return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
			}
			// MAQ-22: a red gate is a lifecycle transition, not just the
			// final cap question. Each failure bumps attempts (bounded by
			// maxAttempts), so the one-liner fires once per distinct red
			// and cannot spam the way an unbounded release loop would.
			// MAQ-37: task-stamped so the link decoration applies here too.
			notifyTaskf(ctx, pool, taskID, "🟥 CI red — %s: CI is red on PR #%d (attempt %d/%d) — released; the merge queue re-checks automatically. No action needed.",
				TaskTitle(ctx, pool, taskID), pr, attempts, maxAttempts)
			log.Printf("pipeline: merge %s CI failed on PR #%d (attempt %d/%d) — will re-check", taskID, pr, attempts, cfg.MaxAttempts)
			return nil
		}
		if err := db.FailMerge(pool, entry.ID, fmt.Sprintf("CI failed %d times on PR #%d", attempts, pr)); err != nil {
			return fmt.Errorf("pipeline: failing %d: %w", entry.ID, err)
		}
		if _, err := pool.Exec(ctx, `
			UPDATE tasks
			SET    status = 'pending_approval'
			WHERE  id = $1 AND status = 'ready_to_merge'
		`, taskID); err != nil {
			return fmt.Errorf("pipeline: parking %s after CI cap: %w", taskID, err)
		}
		db.AddObservation(pool, taskID, "merger",
			fmt.Sprintf("CI failed %d times on PR #%d — parked needs-human.", attempts, pr))
		notifyTaskf(ctx, pool, taskID, "🆘 CI failed — %s: CI failed %d times on PR #%d — parked for you. Fix and re-push, then approve to retry the merge (reply `approve` here, comment `approve` on the ticket issue, or run `maquinista approve %s`).",
			taskTitle(ctx, pool, taskID), attempts, pr, shortTaskID(taskID))
		// MAQ-34: the park also comments the PR + ticket issue (exactly once
		// per park episode).
		fan.notify(ctx, pool, taskID, fmt.Sprintf("CI failed %d times on PR #%d — the merge is parked until it passes.", attempts, pr))
		log.Printf("pipeline: merge %s CI failed %d times on PR #%d — parked needs-human", taskID, attempts, pr)
		return nil
	default:
		// green / none — proceed.
	}

	// 3.4 Pin the immutable PR head (MAQ-352). origin/<branch> is a MOVING
	// ref: the gate resolves it once and then spends minutes building and
	// testing, and anything that pushes inside that window — a fixer, the
	// implementor, a human — moves the PR head. Merging after the gate would
	// then land a tree no gate ever saw, so the verdict is bound to one SHA:
	// resolve the PR head here, gate that SHA, and re-read it before the
	// squash (step 4). commit_sha records the SHA the verdict belongs to.
	gatedSHA, err := resolveGatedTip(ctx, cfg.Gh, wt, entry.Branch, pr)
	if err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("pinning PR head: %v", err))
	}
	if err := db.RecordGatedSHA(pool, entry.ID, gatedSHA); err != nil {
		return fmt.Errorf("pipeline: recording gated sha for %d: %w", entry.ID, err)
	}
	// The queue row now names gatedSHA, but the in-memory entry still carries
	// the enqueue-time pin. A D4 block below records its reviewer note from
	// this entry, so keep that field aligned with the tree actually gated —
	// otherwise the note/rescan name a pre-rebase commit and the reviewer
	// prompt (keyed on the worktree HEAD = gatedSHA) cannot find it.
	entry.CommitSHA = &gatedSHA
	// VG-4: a human approval is an explicit clear. Bind it to the exact SHA
	// the gate is about to judge so a rebase/merge-up between the approval and
	// this pass does not turn an authorized merge into an assertion-removal
	// block; the clear row records the commit it covers and is carried only
	// when the gated tree adds no new witness removal.
	recordHumanApprovalForGatedSHA(ctx, pool, taskID, wt, "origin/"+base, gatedSHA)

	// 3.45 Visual evidence gate (MAQ-376) — DISABLED 2026-12-22 (ADR-0030
	// interim). The blocking check is removed because the capture step it
	// depends on does not work end-to-end (no browser in guest rootfs per the
	// ADR-0021 credential wall) and it produced the MAQ-389 escape instead of
	// reviewable evidence, parking UI PRs indefinitely. Until the
	// pipeline-owned capture stage ships (ADR-0030, VE cards), UI-slice PRs
	// merge on the quality gate alone; `make e2e-visual*` stay usable as
	// manual tooling. Re-introduction of the gate (hardened) is part of VE-04.

	// 3.46 Named proof contract (MAQ-494): a sandbox worker round must close
	// with exactly one named PROOF line (go-test / host-gate / docs-check).
	// Improvised evidence (ad-hoc balance scripts, workflow-file pushes,
	// "looks right" claims) is gate-red — it routes through the same fixer
	// transition as a red build/test leg. Host legs are proven by the quality
	// gate below; only sandbox legs have a text-only proof story.
	if ok, proofCmd, proofOut, perr := runProofContractGate(ctx, pool, taskID); perr != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("proof-contract gate could not run: %v", perr))
	} else if !ok {
		recordGateEvent(ctx, pool, taskID, "merger", telemetry.Event{
			Gate: proofContractGateStep, Outcome: telemetry.OutcomeReject, SHA: gatedSHA,
		})
		return parkGateFailure(ctx, pool, fan, taskID, entry, proofContractGateStep, proofCmd, proofOut)
	} else {
		recordGateEvent(ctx, pool, taskID, "merger", telemetry.Event{
			Gate: proofContractGateStep, Outcome: telemetry.OutcomePass, SHA: gatedSHA,
		})
	}

	// 3.5 Quality gate (MAQ-20 build + MAQ-21 tests): compile the branch,
	// then run the test suite on the packages it touches, before the squash.
	// CI does not run on PRs, so this is the only point between the
	// implementor verdict and the merge that executes code — PR #21 merged
	// duplicate consts and broke main because nothing here compiled, and
	// `go build ./...` alone cannot see a red test or a broken test-only
	// dependency. The tree built and tested is gatedSHA — the exact commit a
	// squash-merge of this PR takes — never the ref itself, which may have
	// moved since step 1's rebase + lease push.
	passed, gateStep, gateCmd, gateOut, err := runMergeGateTracked(ctx, wt, gatedSHA, "origin/"+base,
		func(step, outcome string) {
			recordGateEvent(ctx, pool, taskID, "merger", telemetry.Event{
				Gate: step, Outcome: outcome, SHA: gatedSHA,
			})
		})
	if err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("%s gate could not run: %v", gateStep, err))
	}
	if !passed {
		// VG-4: an assertion-removal hit blocks unless a reviewer/human
		// explicitly cleared THIS commit. A clear for an older SHA does not
		// carry over — a new push must earn its own. Recording the clear is
		// the authority; the gate itself stays a pure scan.
		if gateStep == assertionRemovalGateStep && assertionRemovalCleared(ctx, pool, taskID, gatedSHA) {
			db.AddObservation(pool, taskID, "merger",
				fmt.Sprintf("assertion-removal tripwire: removed witnesses on %s were explicitly cleared — merge may proceed.", shortSHA(gatedSHA)))
			// VG-5: record the bypass when the clear actually lets a D4 hit
			// through. A human approval made before the block exists clears the
			// SHA without a removal note, so the clear-time recorder skipped it;
			// this is the interaction that must appear in the report.
			recordAssertionRemovalClearEvent(ctx, pool, taskID, "merger", gatedSHA,
				"merge proceeded over an explicitly cleared assertion-removal hit")
			log.Printf("pipeline: merge %s assertion-removal hit on %s explicitly cleared — proceeding", taskID, shortSHA(gatedSHA))
		} else {
			return parkGateFailure(ctx, pool, fan, taskID, entry, gateStep, gateCmd, gateOut)
		}
	}

	// discardMovedVerdict releases the entry when the PR head no longer
	// equals gatedSHA: the verdict belongs to a tree that is not the merge
	// target any more, so the next pass must gate the new tip (fail-forward,
	// the same shape as the CI-pending leg). Never merge a commit no gate
	// saw — that is the hole MAQ-352 closes.
	discardMovedVerdict := func(nowSHA, when string) error {
		db.AddObservation(pool, taskID, "merger",
			fmt.Sprintf("Branch %s moved %s (%s → %s) — verdict discarded; re-gating the new tip.",
				entry.Branch, when, shortSHA(gatedSHA), shortSHA(nowSHA)))
		notifyTaskf(ctx, pool, taskID, "🔁 Branch moved — %s: moved %s — re-gating %s. No action needed.",
			taskTitle(ctx, pool, taskID), when, shortSHA(nowSHA))
		if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
			return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
		}
		log.Printf("pipeline: merge %s tip moved %s (%s → %s) — re-gating", taskID, when, shortSHA(gatedSHA), shortSHA(nowSHA))
		return nil
	}

	// 4. The verdict covers gatedSHA and nothing else. If the PR head moved
	// while the gate ran, this pass validated a tree that is no longer the PR
	// head.
	if nowSHA, err := resolveGatedTip(ctx, cfg.Gh, wt, entry.Branch, pr); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("re-resolving PR head: %v", err))
	} else if nowSHA != gatedSHA {
		return discardMovedVerdict(nowSHA, "during the gate")
	}

	// 5. Squash-merge on the remote, pinned to the SHA the gate validated.
	// The re-read above closes the window up to here; --match-head-commit
	// (when the runner supports it) closes the last gap between that read and
	// GitHub applying the squash: a push that lands now makes gh refuse
	// instead of merging a tree no gate saw. A refusal caused by that race
	// re-reads the head and releases (re-gate), exactly like step 4.
	if m, ok := cfg.Gh.(prMergeAtRunner); ok {
		if err := m.PRMergeSquashAt(ctx, pr, gatedSHA); err != nil {
			if nowSHA, rerr := resolveGatedTip(ctx, cfg.Gh, wt, entry.Branch, pr); rerr == nil && nowSHA != gatedSHA {
				return discardMovedVerdict(nowSHA, "before the squash could land")
			}
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("gh pr merge failed: %v", err))
		}
	} else if err := cfg.Gh.PRMergeSquash(ctx, pr); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("gh pr merge failed: %v", err))
	}

	// 6. Record the squash commit SHA (the merged tip of the default branch).
	mergeSHA := ""
	if err := git.Fetch(wt, "origin"); err != nil {
		log.Printf("pipeline: merge %s post-merge fetch failed, no SHA recorded: %v", taskID, err)
	} else if sha, err := git.RevParse(wt, "origin/"+base); err == nil {
		mergeSHA = sha
	}

	return finalizeMergedMergeGH(ctx, pool, fan, prov, teamID, entry, info, wt, base, pr, mergeSHA, false)
}

// completeAlreadyMergedMergeGH is the MAQ-531 terminal path for a PR GitHub
// already reports as MERGED. There is no branch to update, gate or squash, so
// the entry is completed and the task receives the same guarded done flip as
// a normal merge (plus the board/cleanup bookkeeping). The merge commit is
// read from the PR itself (mergeCommit.oid) when the runner exposes it, so an
// externally merged PR still carries a real SHA into the run log and the
// ADR-0024 deploy trigger; guessing it from origin/<base> would record a
// later commit.
func completeAlreadyMergedMergeGH(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, fan parkFanout, prov TicketProvider, teamID string, entry *db.MergeQueueEntry, info *taskMergeInfo, wt, base string, pr int) error {
	mergeSHA := ""
	if r, ok := cfg.Gh.(prMergeCommitRunner); ok {
		sha, err := r.PRMergeCommitSHA(ctx, pr)
		if err != nil {
			log.Printf("pipeline: merge %s: already-merged PR #%d merge commit lookup failed (deploy trigger skipped): %v", entry.TaskID, pr, err)
		} else {
			mergeSHA = strings.TrimSpace(sha)
		}
	}
	return finalizeMergedMergeGH(ctx, pool, fan, prov, teamID, entry, info, wt, base, pr, mergeSHA, true)
}

// finalizeMergedMergeGH runs the post-merge bookkeeping shared by the normal
// squash path and the already-merged short-circuit: queue completion, the
// guarded done+run-log transaction, the observation/notification, deploy
// request (when a merge SHA exists), board Done sync, and worktree/branch
// cleanup. Every git/board step here is best-effort; only the state
// transitions can fail the pass.
func finalizeMergedMergeGH(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, prov TicketProvider, teamID string, entry *db.MergeQueueEntry, info *taskMergeInfo, wt, base string, pr int, mergeSHA string, alreadyMerged bool) error {
	taskID := entry.TaskID

	if err := db.CompleteMerge(pool, entry.ID, mergeSHA); err != nil {
		return fmt.Errorf("pipeline: completing merge %d: %w", entry.ID, err)
	}
	// The done flip and the run-log capture commit atomically (ADR-0016
	// R-08): the row rides the guarded transition — exactly-once, same law
	// as EX-06. The worktree is still on disk here (cleanup is step 8), so
	// the repo slug can still be read off its origin remote.
	if err := completeDoneWithRunLog(ctx, pool, taskID, entry.Branch, mergeSHA, wt); err != nil {
		return fmt.Errorf("pipeline: marking %s merged: %w", taskID, err)
	}
	if alreadyMerged {
		db.AddObservation(pool, taskID, "merger",
			fmt.Sprintf("PR #%d was already merged before this pass — merge-up and quality gates are moot; completed the done transition.", pr))
		notifyTaskf(ctx, pool, taskID, "✅ Merged — %s: PR #%d was already merged; task closed.",
			taskTitle(ctx, pool, taskID), pr)
	} else {
		db.AddObservation(pool, taskID, "merger",
			fmt.Sprintf("PR #%d squash-merged into %s (%s).", pr, base, mergeSHA))
		notifyTaskf(ctx, pool, taskID, "✅ Merged — %s: PR #%d squash-merged into %s.%s",
			taskTitle(ctx, pool, taskID), pr, base, commitLinkSuffix(prURLof(ctx, pool, taskID), mergeSHA))
	}

	// Post-merge deploy trigger (ADR-0024). The worktree still exists here;
	// CommonDir resolves the runtime checkout, and a foreign-repo merge is a
	// quiet no-op. The request file is consumed by the systemd deploy service,
	// never by this process — the orchestrator cannot restart itself. Only an
	// unknown merge SHA (a runner without the PR mergeCommit surface) skips
	// the request; we never deploy a guessed commit.
	if mergeSHA != "" {
		requestDeployAfterMerge(wt, mergeSHA)
	}

	// 7. Board sync (best-effort — the sync loop self-heals on next tick).
	if prov != nil && info.IssueID != "" {
		if cols, err := prov.Columns(ctx, teamID); err == nil {
			if colID, ok := cols[ColDone]; ok {
				if err := prov.SetIssueColumn(ctx, info.IssueID, colID); err != nil {
					log.Printf("pipeline: merge %s board sync failed: %v", taskID, err)
				}
			}
		} else {
			log.Printf("pipeline: merge %s board columns unavailable: %v", taskID, err)
		}
	}

	// 8. Cleanup: remove the task worktree + local and remote branches. A
	// deleted origin branch is expected on the already-merged path.
	admin, err := git.CommonDir(wt)
	if err == nil {
		if err := git.DeleteRemoteBranch(admin, entry.Branch, "origin"); err != nil {
			log.Printf("pipeline: merge %s remote branch cleanup: %v", taskID, err)
		}
		if err := git.WorktreeRemove(admin, wt); err != nil {
			log.Printf("pipeline: merge %s worktree cleanup: %v", taskID, err)
		}
		if err := git.DeleteBranch(admin, entry.Branch); err != nil {
			log.Printf("pipeline: merge %s branch cleanup: %v", taskID, err)
		}
	} else {
		log.Printf("pipeline: merge %s cleanup skipped (repo root unreadable): %v", taskID, err)
	}

	if alreadyMerged {
		log.Printf("pipeline: merge %s closed already-merged PR #%d", taskID, pr)
	} else {
		log.Printf("pipeline: merge %s merged PR #%d (%s)", taskID, pr, mergeSHA)
	}
	return nil
}

// requestDeployAfterMerge drops a systemd path-unit trigger when the merge
// landed in the runtime checkout. Same-repo worktrees resolve to the main
// checkout via --git-common-dir; a task targeting a foreign repository is
// skipped by internal/deploy (repo mismatch), so it can never redeploy us.
func requestDeployAfterMerge(wt, mergeSHA string) {
	root, err := git.CommonDir(wt)
	if err != nil {
		log.Printf("pipeline: post-merge deploy request skipped (repo root unreadable): %v", err)
		return
	}
	path, requested, err := deploy.RequestDeploy(root, mergeSHA)
	if err != nil {
		log.Printf("pipeline: post-merge deploy request failed: %v", err)
		return
	}
	if requested {
		log.Printf("pipeline: post-merge deploy requested for %s (%s)", shortSHA(mergeSHA), path)
	}
}

// parkMergeConflict records a rebase conflict: queue entry → conflict, task
// → pending_approval (a human untangles conflicts), observation with the
// conflicting files, and the MAQ-34 fan-out to the PR + ticket issue.
func parkMergeConflict(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, taskID string, entry *db.MergeQueueEntry, conflictErr *git.ConflictError) error {
	if err := db.ConflictMerge(pool, entry.ID, conflictErr.Files); err != nil {
		return fmt.Errorf("pipeline: recording conflict %d: %w", entry.ID, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    status = 'pending_approval'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID); err != nil {
		return fmt.Errorf("pipeline: parking %s needs-human: %w", taskID, err)
	}
	db.AddObservation(pool, taskID, "merger",
		fmt.Sprintf("Rebase conflict on branch %s: %s. Resolving requires human judgment.",
			entry.Branch, conflictErr.Error()))
	// EX-06: the needs-human question carries the conflict files so the
	// human can decide without opening the worktree. (Conflict →
	// merger-agent resolution stays deferred; the plan records why.)
	notifyTaskf(ctx, pool, taskID, "🆘 Merge conflicts — %s: rebase conflicts on branch %s. Conflicting files:\n%s\nParked for you — resolve by hand, or re-approve to send a merge agent.",
		taskTitle(ctx, pool, taskID), entry.Branch, strings.Join(conflictErr.Files, "\n"))
	fan.notify(ctx, pool, taskID, fmt.Sprintf("Rebase conflict on branch %s. Conflicting files:\n%s", entry.Branch, strings.Join(conflictErr.Files, "\n")))
	log.Printf("pipeline: merge %s conflict: %v", taskID, conflictErr)
	return nil
}

// failMerge records an infrastructure failure on the queue entry and leaves
// the task in ready_to_merge (the work is done; only the merge machinery
// failed, so a retry can succeed). The entry is terminal — the queue will
// NOT retry it — so a human gets a note (EX-06) plus the MAQ-34 fan-out
// (the PR + issue learn the entry failed and how to re-enqueue); re-approving re-enqueues.
func failMerge(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, entryID int64, taskID, msg string) error {
	if err := db.FailMerge(pool, entryID, msg); err != nil {
		return fmt.Errorf("pipeline: failing merge %d: %w", entryID, err)
	}
	// A repeated mechanical failure is NOT a new episode: the drain loop can
	// re-fail the same cause several times a minute, and each terminal entry
	// used to move the fan-out anchor and post another Approvals card (12/12:
	// 1324 identical cards in 12 h). The signature claim makes the card/PR/
	// issue legs fire once per distinct failure per window; the observation is
	// suppressed with them so the task dossier stops repeating too. Fail open:
	// a guard error never swallows a real alert.
	sig := failureSignature(msg)
	fresh, claimErr := claimFailureFanout(ctx, pool, taskID, sig)
	if claimErr != nil {
		log.Printf("pipeline: merge %s: failure fanout claim: %v — alerting anyway", taskID, claimErr)
		fresh = true
	}
	if !fresh {
		log.Printf("pipeline: merge %s failed again with signature %s (entry %d) — card/PR/issue suppressed until the window clears",
			taskID, sig, entryID)
		return nil
	}
	// Only a DISTINCT failure reaches this point (the signature claim above
	// gates the repeats), so the anchor comment below still describes one
	// episode per real cause.
	db.AddObservation(pool, taskID, "merger", fmt.Sprintf("Merge failed: %s (entry %d terminal — re-approve to re-enqueue).", msg, entryID))
	notifyTaskf(ctx, pool, taskID, "⚠️ Merge machinery failed — %s: %s. The work is safe. Approve again to retry the merge: reply `approve %s` here or comment `approve` on the ticket issue.",
		taskTitle(ctx, pool, taskID), msg, shortTaskID(taskID))
	fan.notify(ctx, pool, taskID, fmt.Sprintf("Merge failed — %s. The queue entry is failed; re-approve to re-enqueue the merge.", msg))
	log.Printf("pipeline: merge %s failed: %s", taskID, msg)
	return nil
}

// RunMergeOnApprove is the approve verb's gh-mode arm: merge one
// ready_to_merge task now, bypassing the auto-merge gate. The entry is
// enqueued on demand if the pass hasn't created one yet.
func RunMergeOnApprove(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID string, taskID string) error {
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil {
		return err
	}
	if entry == nil {
		info, err := loadTaskMergeInfo(pool, taskID)
		if err != nil {
			return err
		}
		if info.WorktreePath == "" {
			return fmt.Errorf("merge: task %s has no worktree", taskID)
		}
		// The approve verb is the other enqueue door (ADR-0016 R-05): the
		// on-demand entry must obey the same repo guard as the periodic pass.
		if originURL, originRepo, prRepo, mismatch := mergeRepoMismatch(info.WorktreePath, info.PRURL); mismatch {
			if _, err := parkMergeRepoMismatch(ctx, pool, parkFanout{card: cfg.Card}, taskID, info.WorktreePath, info.PRURL, originURL, originRepo, prRepo); err != nil {
				return err
			}
			return nil
		}
		branch, err := git.CurrentBranch(info.WorktreePath)
		if err != nil {
			return fmt.Errorf("merge: reading branch of %s: %w", info.WorktreePath, err)
		}
		base, err := defaultBranch(info.WorktreePath)
		if err != nil {
			base = "main"
		}
		if err := db.EnqueueMerge(pool, taskID, "merger", branch, info.WorktreePath, base, ""); err != nil {
			return err
		}
		if entry, err = db.GetPendingMergeEntryByTask(pool, taskID); err != nil {
			return err
		}
		if entry == nil {
			return fmt.Errorf("merge: entry for %s vanished after enqueue", taskID)
		}
	}

	// Human approval overrides the auto-merge gate for this one merge.
	approvedCfg := cfg
	approvedCfg.AutoMerge = true
	claimed, err := db.ClaimMergeEntryByID(pool, entry.ID)
	if err != nil {
		return err
	}
	if claimed == nil {
		return fmt.Errorf("merge: entry for %s is being processed elsewhere", taskID)
	}
	return ProcessMergeGH(ctx, pool, approvedCfg, prov, teamID, claimed)
}

// prHeadSHARunner is the optional GhRunner surface that reports the PR's
// immutable head commit. Production implements it (gh pr view --json
// headRefOid); test doubles that predate the surface fall back to the branch
// tip, which is the same commit for a same-repo PR.
type prHeadSHARunner interface {
	PRHeadSHA(ctx context.Context, pr int) (string, error)
}

// prMergeAtRunner is the optional GhRunner surface that squash-merges only
// when the PR head still equals the validated SHA. Production implements it
// (gh pr merge --match-head-commit); doubles without it keep the plain path
// after the caller's own pre-merge re-read.
type prMergeAtRunner interface {
	PRMergeSquashAt(ctx context.Context, pr int, headSHA string) error
}

// resolveGatedTip pins the exact commit the merge verdict belongs to
// (MAQ-352). The PR head SHA is the source of truth: the PR is what gets
// squash-merged, and its headRefOid is immutable even while the branch moves.
// The object is fetched into the task repo before it is returned, so
// gateTree can materialize the pinned SHA. A runner without the head-SHA
// surface falls back to resolving origin/<branch>.
func resolveGatedTip(ctx context.Context, gh GhRunner, wt, branch string, pr int) (string, error) {
	if h, ok := gh.(prHeadSHARunner); ok {
		sha, err := h.PRHeadSHA(ctx, pr)
		if err != nil {
			return "", fmt.Errorf("PR head sha: %w", err)
		}
		if sha = strings.TrimSpace(sha); sha != "" {
			if err := git.Fetch(wt, "origin"); err != nil {
				return "", fmt.Errorf("fetch origin for PR head %s: %w", shortSHA(sha), err)
			}
			exists, err := git.RefExists(wt, sha+"^{commit}")
			if err != nil {
				return "", fmt.Errorf("verify PR head %s: %w", shortSHA(sha), err)
			}
			if !exists {
				return "", fmt.Errorf("PR head %s is not present after fetching origin", shortSHA(sha))
			}
			return sha, nil
		}
	}
	return resolveRemoteTip(wt, branch)
}

// resolveRemoteTip fetches origin and returns the immutable commit SHA that
// origin/<branch> points at right now (MAQ-352). The ref is a moving target;
// the SHA is what the gate can be held to: build that object, test that
// object, and compare it again before the squash.
func resolveRemoteTip(wt, branch string) (string, error) {
	if err := git.Fetch(wt, "origin"); err != nil {
		return "", fmt.Errorf("fetch origin: %w", err)
	}
	sha, err := git.RevParse(wt, "refs/remotes/origin/"+branch)
	if err != nil {
		return "", fmt.Errorf("rev-parse origin/%s: %w", branch, err)
	}
	return sha, nil
}

// shortSHA abbreviates a commit SHA for observations and Telegram lines.
func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
