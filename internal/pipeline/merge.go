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
	"github.com/maquinista-labs/maquinista/internal/git"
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
}

// PRCreator is the optional GhRunner extension behind the merger leg
// (MAQ-320): a task can reach ready_to_merge with no PR on record (the
// implementor never ran set-pr — the MAQ-319/293/300 morning's recurring
// manual rescue), and the leg needs GitHub to materialize one. gh.Runner
// implements it; a runner without it makes no-PR entries fail with an
// explicit message instead of sitting silently.
type PRCreator interface {
	// PRCreate opens a PR head→base and returns its URL. dir is the task
	// worktree — gh resolves the repo from that checkout's origin remote.
	PRCreate(ctx context.Context, dir, branch, base, title, body string) (string, error)
	// PROpenForBranch returns the URL of the PR already open for branch,
	// or "" when none exists — the leg's dedup probe (an implementor who
	// opened the PR by hand must not get a duplicate) and its crash
	// recovery (a create that landed but whose pr_url write did not).
	PROpenForBranch(ctx context.Context, dir, branch string) (string, error)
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

var prURLNum = regexp.MustCompile(`/pull/(\d+)/?$`)

// prFromPullURL extracts the PR number from a GitHub pull URL.
func prFromPullURL(url string) (int, error) {
	m := prURLNum.FindStringSubmatch(url)
	if m == nil {
		return 0, fmt.Errorf("pipeline: not a GitHub pull URL: %q", url)
	}
	return strconv.Atoi(m[1])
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

// RunMergeEnqueuePass enqueues merge_queue entries for pipeline tasks that
// landed in ready_to_merge with a worktree, but have no live queue entry
// yet. A missing pr_url is NOT a disqualifier (MAQ-320): the merge
// processor's merger leg materializes the PR for exactly those tasks —
// enqueuing them here is the approve→merge transition the state machine
// was missing. Worktrees git cannot read park needs-human (safety net:
// without it the task would now be enqueued nowhere AND merged nowhere —
// the silent sit this leg exists to kill). Returns the number of entries
// created. No-op in local mode (the legacy engine owns local merges).
func RunMergeEnqueuePass(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig) (int, error) {
	if cfg.Mode != MergeModeGH {
		return 0, nil
	}
	rows, err := pool.Query(ctx, `
		SELECT t.id, COALESCE(t.worktree_path, '')
		FROM   tasks t
		WHERE  t.status = 'ready_to_merge'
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

	type candidate struct{ id, worktree string }
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.worktree); err != nil {
			return 0, fmt.Errorf("pipeline: merge enqueue scan: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("pipeline: merge enqueue rows: %w", err)
	}

	enqueued := 0
	fan := parkFanout{gh: ghPoster(cfg.Gh), prov: nil} // no provider here — PR-surface fan-out only
	for _, c := range candidates {
		branch, err := git.CurrentBranch(c.worktree)
		if err != nil {
			// MAQ-320 safety net: an unreadable worktree can never be
			// enqueued nor materialized — park it needs-human instead of
			// skipping (a skip here is the exact silent-sit MAQ-320 closes).
			if perr := parkUnreadableWorktree(ctx, pool, fan, c.id, c.worktree, err); perr != nil {
				return enqueued, perr
			}
			continue
		}
		base, err := defaultBranch(c.worktree)
		if err != nil {
			base = "main"
		}
		if err := db.EnqueueMerge(pool, c.id, "merger", branch, c.worktree, base, ""); err != nil {
			return enqueued, fmt.Errorf("pipeline: merge enqueue %s: %w", c.id, err)
		}
		enqueued++
	}
	return enqueued, nil
}

// parkUnreadableWorktree is the guarded ready_to_merge → pending_approval
// transition for tasks whose worktree git cannot read at enqueue time. The
// guarded UPDATE is the exactly-once guard: only its single winner notifies
// and fans out. Returns whether the park landed (false = the task raced to
// another status; nothing fires).
func parkUnreadableWorktree(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, taskID, worktree string, cause error) error {
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    status = 'pending_approval'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID)
	if err != nil {
		return fmt.Errorf("pipeline: parking %s (unreadable worktree): %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil // raced to another status — not this pass's task anymore
	}
	msg := fmt.Sprintf("worktree %s unreadable: %v", worktree, cause)
	db.AddObservation(pool, taskID, "merger",
		fmt.Sprintf("Merger leg parked the merge: %s. The approved branch can neither enqueue nor materialize a PR."+" Human: restore the worktree (requeue re-enters at ready with a fresh checkout) or close the task.", msg))
	notifyTaskf(ctx, pool, taskID, "🆘 %s: the approved task's worktree is unreadable (%v) — parked for you. `maquinista requeue %s` re-enters it at ready with a fresh checkout.",
		taskTitle(ctx, pool, taskID), cause, shortTaskID(taskID))
	fan.notify(ctx, pool, taskID, fmt.Sprintf("Merge parked — worktree unreadable: %v", cause))
	log.Printf("pipeline: merge enqueue %s: parked needs-human (worktree unreadable): %v", taskID, cause)
	return nil
}

// defaultBranch resolves the remote default branch (origin/HEAD).
func defaultBranch(worktree string) (string, error) {
	return git.SymbolicRefRemoteHead(worktree, "origin")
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
	fan := parkFanout{gh: ghPoster(cfg.Gh), prov: prov}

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
	if info.WorktreePath == "" {
		return failMerge(ctx, pool, fan, entry.ID, taskID, "task has no worktree to merge from")
	}
	wt := info.WorktreePath

	// Resolve the PR the merge machinery drives — or materialize one (MAQ-320
	// merger leg): an approval that landed with pr_url NULL (dirty worktree,
	// unpushed commits, PR never opened) still carries the reviewer-approved
	// diff, so the leg sweeps it into a branch, pushes, opens the PR and
	// records it — the transition between approve and merge the state machine
	// was missing. Only a genuinely empty approval (nothing dirty, nothing
	// ahead of base) parks here, with a doctor card.
	var pr int
	if info.PRURL != "" {
		pr, err = prFromPullURL(info.PRURL)
		if err != nil {
			// Malformed (not unset — the leg above handles unset) PR URL: the
			// work is done but the merge machinery cannot run — record failed
			// so the queue shows it instead of wedging the entry in 'merging'.
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("cannot resolve PR: %v", err))
		}
	} else {
		if pr, err = materializePR(ctx, pool, cfg, fan, entry, info); err != nil {
			return err // infrastructure trouble — the pass releases the entry
		}
		if pr == 0 {
			// A terminal arm recorded inside the leg (empty-approval park or
			// failMerge): the entry and task state are final — stop here. The
			// zero PR number can never reach the gates below.
			return nil
		}
	}

	// MAQ-25: the merge leg's pickup marker on the PR — the gate is about
	// to run for real (human gate, status guard and merger-episode guard
	// all passed). Best effort, deduped once per PR by needle scan: the
	// release-and-reclaim loop re-runs this pass per attempt.
	postPickupComment(ctx, pool, cfg.Gh, taskID, mergePickupNeedle, mergePickupBody(taskIssueKey(ctx, pool, taskID)))

	// 1. Sync the branch with the remote and fold the base in.
	base, err := defaultBranch(wt)
	if err != nil {
		base = entry.BaseBranch
	}
	if err := git.Fetch(wt, "origin"); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("git fetch failed: %v", err))
	}
	// Up-to-date fast path (MAQ-26): the remote branch already contains the
	// base — a prior pass's clean rebase-push, or an auto merge-up waiting
	// out its CI. Skip the rebase: it could only re-conflict (or silently
	// drop the merge-up's merge commit) and re-push what is already on the
	// remote. Everything downstream reads origin/<branch>, so what is gated
	// and merged is exactly what GitHub holds. A branch never pushed at all
	// (approve-verb paths work off a local-only branch) has nothing to
	// fast-path on — the rebase leg runs and the push creates the ref.
	upToDate := false
	if exists, err := git.RefExists(wt, "origin/"+entry.Branch); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("mergeability check failed: %v", err))
	} else if exists {
		upToDate, err = git.IsAncestor(wt, "origin/"+base, "origin/"+entry.Branch)
		if err != nil {
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("mergeability check failed: %v", err))
		}
	}
	if !upToDate {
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

	// 3–7. Gates, squash, bookkeeping, cleanup.
	return finishMergeGH(ctx, pool, cfg, fan, prov, teamID, entry, info, wt, base, pr)
}

// ---- merger leg (MAQ-320) ------------------------------------------------
//
// The approve verdict is the release authority for the DIFF, but nothing
// used to guarantee the artifact the merge machinery needs: a pushed branch
// with an open PR. Three real mornings (MAQ-319, MAQ-293, MAQ-300 — plus
// MAQ-46's NOPR poison) ended with an operator hand-running commit + push +
// gh pr create + tasks set-pr for work a reviewer had already approved.
// materializePR is that rescue as a state transition: it runs inside the
// claimed queue entry, so the queue's claim, attempts budget, failure arms
// and notifications all bound it — no second executor, no operator SQL.

// materializePR turns an approved-but-artifact-less ready_to_merge task into
// a pushed branch with an open PR, records the URL, and returns the PR
// number. Idempotent: an already-open PR for the branch is adopted, not
// duplicated. Every deterministic dead end parks needs-human with a doctor
// card (parkEmptyApprove); every infra failure fails the entry the standard
// failMerge way (re-approve retries).
func materializePR(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, fan parkFanout, entry *db.MergeQueueEntry, info *taskMergeInfo) (int, error) {
	taskID, wt := entry.TaskID, info.WorktreePath
	creator, ok := cfg.Gh.(PRCreator)
	if !ok {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID,
			"task has no PR and the wired gh runner cannot create one (PRCreator missing)")
	}
	base, err := defaultBranch(wt)
	if err != nil {
		base = entry.BaseBranch
	}
	title := taskTitle(ctx, pool, taskID)

	// 1. Sweep the working tree the reviewer approved into a commit — dirty
	// at done is the NORMAL arrival shape now, not an anomaly to gate on
	// (the uncommitted diff IS the approved work; committing it must not
	// wait for a human). Pinned committer: no ambient-config dependence.
	swept, err := git.CommitAll(wt, fmt.Sprintf("maquinista: %s — %s", taskID, title))
	if err != nil {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg commit failed: %v", err))
	}

	// 2. Content check against a fresh origin: clean worktree AND nothing
	// ahead of base means the approval materialized nothing — no branch
	// can be pushed, no PR can be opened, and pushing/sitting silent would
	// both be lies. Park needs-human with a doctor card.
	if err := git.Fetch(wt, "origin"); err != nil {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg fetch failed: %v", err))
	}
	ahead, err := git.HasUnmergedChanges(wt, "HEAD", "origin/"+base)
	if err != nil {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg mergeability check failed: %v", err))
	}
	if swept == "" && !ahead {
		return 0, parkEmptyApprove(ctx, pool, fan, entry, base)
	}

	// 3. Publish the branch (strict fast-forward: a remote branch ahead of
	// the local tip is a divergence no leg may force over).
	if err := git.PushHEAD(wt, "origin", entry.Branch); err != nil {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg push failed: %v", err))
	}

	// 4. Adopt an already-open PR (implementor opened one by hand and never
	// ran set-pr) or open one. The probe doubles as crash recovery: a
	// create whose pr_url write died re-attaches instead of erroring.
	url, err := creator.PROpenForBranch(ctx, wt, entry.Branch)
	if err != nil {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg PR probe failed: %v", err))
	}
	if url == "" {
		// The minted PR must obey the repo's own PR contract (AGENTS.md binds
		// every PR opened in this repo, pipeline or human, to a title carrying
		// the ticket issue key and a `## What?` / `## Why?` body): the
		// pipeline's own review would otherwise request_changes on the leg's
		// output — including on this task's own PR.
		key := taskIssueKey(ctx, pool, taskID)
		body := fmt.Sprintf("## What?\n"+
			"Branch `%s` committed and pushed to origin (%s), then opened as this PR against `%s`; the merge gate resumes over it.\n\n"+
			"## Why?\n"+
			"%s\n",
			entry.Branch, map[bool]string{true: "one sweep commit", false: "worktree already clean"}[swept != ""],
			base, prWhyLine(key, taskID))
		url, err = creator.PRCreate(ctx, wt, entry.Branch, base, prTitle(title, key), body)
		if err != nil {
			return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg gh pr create failed: %v", err))
		}
	}
	pr, err := prFromPullURL(url)
	if err != nil {
		return 0, failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merger leg produced a non-PR url: %v", err))
	}

	// 5. Record the URL — guarded to keep the task in ready_to_merge (the
	// approve verdict stands; flipping to review would mint a duplicate
	// reviewer round over the same diff). Single winner announces.
	if err := recordMaterializedPR(ctx, pool, entry, pr, url); err != nil {
		return 0, err
	}
	return pr, nil
}

// prTitle makes the minted PR title carry its ticket issue key, as
// AGENTS.md requires of every PR opened in this repo: the task title
// usually carries the [MAQ-n] prefix already; when it lacks one, the key
// is appended.
func prTitle(title, key string) string {
	if key == "" || strings.Contains(title, key) {
		return title
	}
	return title + " (" + key + ")"
}

// prWhyLine renders the minted PR body's `## Why?` anchor: the ticket
// issue key when the task carries one, the raw task id otherwise.
func prWhyLine(key, taskID string) string {
	if key == "" {
		return fmt.Sprintf("Implements task %s.", taskID)
	}
	return fmt.Sprintf("Implements %s (task %s).", key, taskID)
}

// parkEmptyApprove records the one approval shape the merger leg cannot
// heal: a reviewer approved a diff that materialized nothing — clean
// worktree, zero commits ahead of base. Queue entry → failed (terminal),
// task → pending_approval, doctor-card observation + 🆘 with the exact
// numbers, MAQ-34 fan-out. The human escapes are requeue (work is missing)
// or reject (false done).
func parkEmptyApprove(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, entry *db.MergeQueueEntry, base string) error {
	taskID := entry.TaskID
	if err := db.FailMerge(pool, entry.ID, fmt.Sprintf("nothing to merge: branch %s has no commits ahead of %s and the worktree is clean", entry.Branch, base)); err != nil {
		return fmt.Errorf("pipeline: failing merge %d: %w", entry.ID, err)
	}
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    status = 'pending_approval'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID)
	if err != nil {
		return fmt.Errorf("pipeline: parking %s after empty approval: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil // raced to another status — the entry's failure stands
	}
	db.AddObservation(pool, taskID, "merger",
		fmt.Sprintf("Merger leg parked the merge (doctor card): approved branch %s carries no artifact — working tree clean, 0 commits ahead of origin/%s. Either the deliverable never landed in the worktree (requeue %s to re-run the implementor) or the done was false (reject).", entry.Branch, base, shortTaskID(taskID)))
	notifyTaskf(ctx, pool, taskID, "🆘 %s: approved but there is nothing to merge — branch %s has no commits ahead of %s and the worktree is clean. Parked for you: `maquinista requeue %s` re-runs the work, or reject if the done was false.",
		taskTitle(ctx, pool, taskID), entry.Branch, base, shortTaskID(taskID))
	fan.notify(ctx, pool, taskID, fmt.Sprintf("Approved but nothing to merge: branch %s has no commits ahead of %s and the worktree is clean.", entry.Branch, base))
	log.Printf("pipeline: merge %s parked needs-human — empty approval (branch %s vs %s)", taskID, entry.Branch, base)
	return nil
}

// recordMaterializedPR links the freshly opened PR without disturbing the
// approved status. The guarded UPDATE (ready_to_merge + pr_url NULL) is the
// exactly-once guard: only its single winner writes the observation and the
// 📤 note — a pass that raced a concurrent recorder just proceeds to merge.
func recordMaterializedPR(ctx context.Context, pool *pgxpool.Pool, entry *db.MergeQueueEntry, pr int, url string) error {
	taskID := entry.TaskID
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    pr_url = $2, pr_state = 'open'
		WHERE  id = $1 AND status = 'ready_to_merge' AND pr_url IS NULL
	`, taskID, url)
	if err != nil {
		return fmt.Errorf("pipeline: recording materialized PR for %s: %w", taskID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil // someone else recorded it — proceed with the merge
	}
	db.AddObservation(pool, taskID, "merger",
		fmt.Sprintf("Merger leg: branch %s reached ready_to_merge with no PR — pushed and opened PR #%d; task stays ready_to_merge.", entry.Branch, pr))
	notifyTaskf(ctx, pool, taskID, "🔀 %s: no PR existed — the merger leg pushed `%s` and opened PR #%d; the approved merge proceeds.",
		taskTitle(ctx, pool, taskID), entry.Branch, pr)
	log.Printf("pipeline: merger leg %s: opened PR #%d for branch %s", taskID, pr, entry.Branch)
	return nil
}

// finishMergeGH runs steps 3–7 of the gh merge flow (CI gate → build gate →
// squash-merge → bookkeeping → board sync → cleanup) for a branch whose
// remote tip already contains the base: either the caller's clean rebase +
// lease push, or an auto merge-up (MAQ-26) that folded the base in on the
// ref. Every git read targets origin/<branch> — the remote state — never
// the task worktree copy, which the merge-up path deliberately leaves
// untouched (a fixer may be working there).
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
			notifyTaskf(ctx, pool, taskID, "🟥 %s: CI is red on PR #%d (attempt %d/%d) — released; the merge queue re-checks automatically. No action needed.",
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
		notifyTaskf(ctx, pool, taskID, "🆘 %s: CI failed %d times on PR #%d — parked for you. Fix and re-push, then approve to retry the merge (reply `approve` here, comment `approve` on the ticket issue, or run `maquinista approve %s`).",
			taskTitle(ctx, pool, taskID), attempts, pr, shortTaskID(taskID))
		// MAQ-34: the park also comments the PR + ticket issue (exactly once
		// per park episode).
		fan.notify(ctx, pool, taskID, fmt.Sprintf("CI failed %d times on PR #%d — the merge is parked until it passes.", attempts, pr))
		log.Printf("pipeline: merge %s CI failed %d times on PR #%d — parked needs-human", taskID, attempts, pr)
		return nil
	default:
		// green / none — proceed.
	}

	// 3.5 Quality gate (MAQ-20 build + MAQ-21 tests): compile the branch,
	// then run the test suite on the packages it touches, before the squash.
	// CI does not run on PRs, so this is the only point between the
	// implementor verdict and the merge that executes code — PR #21 merged
	// duplicate consts and broke main because nothing here compiled, and
	// `go build ./...` alone cannot see a red test or a broken test-only
	// dependency. origin/<branch> is the tree a squash-merge takes: step 1's
	// rebase already folded in the latest base and step 2 lease-pushed it,
	// so the gate never builds a stale tree.
	passed, gateStep, gateCmd, gateOut, err := runMergeGate(ctx, wt, "origin/"+entry.Branch, "origin/"+base)
	if err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("%s gate could not run: %v", gateStep, err))
	}
	if !passed {
		return parkGateFailure(ctx, pool, fan, taskID, entry, gateStep, gateCmd, gateOut)
	}

	// 4. Squash-merge on the remote.
	if err := cfg.Gh.PRMergeSquash(ctx, pr); err != nil {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("gh pr merge failed: %v", err))
	}

	// 5. Record the squash commit SHA (the merged tip of the default branch).
	mergeSHA := ""
	if err := git.Fetch(wt, "origin"); err != nil {
		log.Printf("pipeline: merge %s post-merge fetch failed, no SHA recorded: %v", taskID, err)
	} else if sha, err := git.RevParse(wt, "origin/"+base); err == nil {
		mergeSHA = sha
	}

	if err := db.CompleteMerge(pool, entry.ID, mergeSHA); err != nil {
		return fmt.Errorf("pipeline: completing merge %d: %w", entry.ID, err)
	}
	// The done flip and the run-log capture commit atomically (ADR-0016
	// R-08): the row rides the guarded transition — exactly-once, same law
	// as EX-06. The worktree is still on disk here (cleanup is step 7), so
	// the repo slug can still be read off its origin remote.
	if err := completeDoneWithRunLog(ctx, pool, taskID, entry.Branch, mergeSHA, wt); err != nil {
		return fmt.Errorf("pipeline: marking %s merged: %w", taskID, err)
	}
	db.AddObservation(pool, taskID, "merger",
		fmt.Sprintf("PR #%d squash-merged into %s (%s).", pr, base, mergeSHA))
	notifyTaskf(ctx, pool, taskID, "✅ %s merged — PR #%d squash-merged into %s.%s",
		taskTitle(ctx, pool, taskID), pr, base, commitLinkSuffix(prURLof(ctx, pool, taskID), mergeSHA))

	// 6. Board sync (best-effort — the sync loop self-heals on next tick).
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

	// 7. Cleanup: remove the task worktree + local and remote branches.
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

	log.Printf("pipeline: merge %s merged PR #%d (%s)", taskID, pr, mergeSHA)
	return nil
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
	notifyTaskf(ctx, pool, taskID, "🆘 %s: the merge hit rebase conflicts on branch %s. Conflicting files:\n%s\nParked for you — resolve by hand, or re-approve to send a merge agent.",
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
	// The failure observation is also the MAQ-34 fan-out's episode anchor:
	// each failed entry moves it, so every failure comments once and a
	// re-approve + fresh failure comments again (unlike the parks, the task
	// never left ready_to_merge — nothing else moves the anchor here).
	db.AddObservation(pool, taskID, "merger", fmt.Sprintf("Merge failed: %s (entry %d terminal — re-approve to re-enqueue).", msg, entryID))
	notifyTaskf(ctx, pool, taskID, "⚠️ %s: the merge machinery failed — %s. The work is safe. Approve again to retry the merge: reply `approve %s` here or comment `approve` on the ticket issue.",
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
