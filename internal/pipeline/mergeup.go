package pipeline

// Auto merge-up (MAQ-26). Before 03/10 a stale branch — main advanced under
// an open PR — parked needs-human on the FIRST rebase conflict, even when
// the overlap was trivial and a clean merge of the base into the branch
// would have healed it (#24/#27/#28 in one afternoon; #28 healed by hand
// with merge commit 28f6271). This file is the retry leg the watcher
// precedent asked for: on a rebase conflict (and no merger agent armed),
// fold the base into the BRANCH REF — GitHub's update-branch API first, a
// local ref merge in a throwaway detached worktree as fallback — re-check
// mergeability (origin/base must be an ancestor of origin/<branch>), and
// let the normal gates + squash proceed on the healed ref. Only N=2 FAILED
// merge-ups park needs-human: a conflict that survives two attempts is a
// semantic overlap (#24's 7 files), which is exactly what the park is for.
//
// Worktree discipline: the merge-up never touches the task worktree — a
// fixer may be mid-episode in it. The local fallback materializes
// origin/<branch> in its own detached worktree (the build-gate pattern) and
// publishes the merge commit as a strict fast-forward push; the API path is
// GitHub's own push. Either way the checked-out copy stays where it was.
//
// Budget: each failed attempt consumes one unit of merge_queue's
// mergeup_attempts (migration 040) — deliberately separate from `attempts`,
// the CI/merger reclaim budget. Below the cap the entry is released for a
// later pass (base may have moved again); at the cap the conflict parks
// needs-human exactly as before. Every failed attempt comments on the PR
// through the MAQ-16/#18 transport (GhRunner.PRPostComment) so the failure
// is visible where the work lives; the park keeps its Telegram question.
//
// Parked-branch freeze and approve-head rematerialization (MAQ-364). The
// gate leg above only runs for ready_to_merge tasks; a task parked
// pending_approval waits for a human, so its branch is deliberately frozen
// — the MAQ-42 dispatch-tick heal is retired (it healed parked branches
// minute after minute with nobody asking). When the human explicitly
// accepts the current head, RematerializeParkedBranch runs the same
// update-branch-then-local-merge machinery exactly once before the
// pending_approval → ready_to_merge flip; success increments the task's
// parked_mergeup_heals counter. A `resolve` merger episode in flight blocks
// that one attempt, same as it blocks the gate.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
)

const (
	// maxMergeUps is the failed-merge-up budget before a rebase conflict
	// parks needs-human (MAQ-26: "N=2"). One clean merge of the base heals
	// staleness; two consecutive failures mean the overlap is semantic and
	// no amount of retrying will merge it. Deliberately a constant, not a
	// config knob — a tunable parking cap would be argued down to zero.
	maxMergeUps = 2
	// mergeUpDirPrefix names the throwaway worktrees the local fallback
	// creates under os.TempDir() — also the leak-detection glob in tests.
	mergeUpDirPrefix = "maquinista-mergeup-"
)

// mergeUpAfterConflict is the no-merger-agent conflict leg of ProcessMergeGH.
// Attempts the automatic merge-up; on success re-checks mergeability and
// re-enters the normal gate → squash path; on a deterministic conflict
// consumes one attempt, comments on the PR, and either releases the entry
// for a later pass (below cap) or parks needs-human (at cap). Infrastructure
// trouble fails the entry non-parkingly (failMerge) — the work is done, only
// the machinery hiccupped, and a re-approve retries.
func mergeUpAfterConflict(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID string, entry *db.MergeQueueEntry, info *taskMergeInfo, wt, base string, pr int, conflictErr *git.ConflictError) error {
	taskID := entry.TaskID
	fan := parkFanout{gh: ghPoster(cfg.Gh), prov: prov, card: cfg.Card} // MAQ-34: park/failure arms below

	method, upErr := runMergeUp(ctx, cfg, wt, entry, pr, base)
	if upErr == nil {
		// Re-check mergeability before re-entering the gates: the healed
		// ref must actually contain the base now. This is the guard against
		// a claimed-but-unsynced API success or a lost push — it counts as
		// a failed attempt, never as a mergeable branch.
		if err := git.Fetch(wt, "origin"); err != nil {
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merge-up verification fetch failed: %v", err))
		}
		mergeable, err := git.IsAncestor(wt, "origin/"+base, "origin/"+entry.Branch)
		if err != nil {
			return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("merge-up verification failed: %v", err))
		}
		if mergeable {
			db.AddObservation(pool, taskID, "merger",
				fmt.Sprintf("Auto merge-up healed stale branch %s: origin/%s folded in via %s; re-checked mergeable — proceeding to gates.",
					entry.Branch, base, method))
			notifyTaskf(ctx, pool, taskID, "🔀 Branch stale — %s: an automatic merge-up (%s) folded origin/%s in; merge gates re-run. No action needed.",
				taskTitle(ctx, pool, taskID), method, base)
			log.Printf("pipeline: merge %s conflict healed by auto merge-up (%s) on branch %s", taskID, method, entry.Branch)
			return finishMergeGH(ctx, pool, cfg, fan, prov, teamID, entry, info, wt, base, pr)
		}
		if !mergeable {
			// Claimed but unverifiable (stubbed API success, lost push): not
			// mergeable, not infrastructure — a failed attempt, handled
			// below with the deterministic conflicts.
			log.Printf("pipeline: merge %s merge-up claimed success but origin/%s still lacks origin/%s — counting as a failed attempt",
				taskID, entry.Branch, base)
			upErr = &git.ConflictError{}
		}
	}

	// MAQ-533: a PR merged underneath the gate has no branch left to update.
	// Complete the post-merge flip instead of counting a synthetic conflict.
	if errors.Is(upErr, ErrMergeUpAlreadyMerged) {
		log.Printf("pipeline: merge %s: PR #%d is already MERGED — completing the done flip instead of merge-up", taskID, pr)
		return completeAlreadyMergedMergeGH(ctx, pool, cfg, fan, prov, teamID, entry, info, wt, base, pr)
	}

	// A deleted origin branch is a permanent state fact, not infrastructure.
	// Decide from the PR: merged means the done flip is all that is left; open
	// means the branch must be restored (or the PR reopened) before any retry
	// can work, so fail once and park instead of looping on every drain pass.
	if errors.Is(upErr, ErrMergeUpBranchDeleted) {
		return handleMergeUpBranchDeleted(ctx, pool, cfg, prov, teamID, entry, info, wt, base, pr)
	}

	// A race (branch moved underneath the merge-up) changed the state the
	// conflict was diagnosed in — release for a fresh pass without
	// consuming budget; the next pass re-fetches and re-decides.
	if errors.Is(upErr, ErrMergeUpRace) {
		if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
			return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
		}
		log.Printf("pipeline: merge %s merge-up raced on branch %s — entry released for a fresh pass", taskID, entry.Branch)
		return nil
	}
	// Any other non-conflict failure is infrastructure (network, gh, push
	// transport): terminal entry, task stays re-approvable, human informed.
	var conflict *git.ConflictError
	if !errors.As(upErr, &conflict) {
		return failMerge(ctx, pool, fan, entry.ID, taskID, fmt.Sprintf("auto merge-up failed: %v", upErr))
	}

	// Deterministic conflict. Report the merge-up's own file list when the
	// local fallback produced one; the API's 422 carries none, so fall back
	// to the files the rebase probe named (same three-way overlap).
	files := conflict.Files
	if len(files) == 0 {
		files = conflictErr.Files
	}
	attempts, err := db.BumpMergeUpAttempts(pool, entry.ID)
	if err != nil {
		return fmt.Errorf("pipeline: bumping merge-up attempts %d: %w", entry.ID, err)
	}
	postMergeUpComment(ctx, cfg.Gh, pr, mergeUpCommentBody(entry.Branch, base, files, attempts, false))
	log.Printf("pipeline: merge %s auto merge-up conflicted on branch %s (attempt %d/%d): %v",
		taskID, entry.Branch, attempts, maxMergeUps, conflict)

	if attempts >= maxMergeUps {
		return parkMergeConflict(ctx, pool, fan, taskID, entry, &git.ConflictError{Files: files})
	}
	if err := db.ReleaseMergeEntry(pool, entry.ID); err != nil {
		return fmt.Errorf("pipeline: releasing %d: %w", entry.ID, err)
	}
	log.Printf("pipeline: merge %s will retry merge-up on a later pass (%d/%d used)", taskID, attempts, maxMergeUps)
	return nil
}

// handleMergeUpBranchDeleted resolves the MAQ-531 deleted-branch case that
// surfaced inside the merge-up leg. A merged PR is the success path: finish
// the post-merge flip without touching the missing ref. An open PR is handed
// to a human exactly once — failMerge records the terminal entry, then the
// task is parked out of ready_to_merge so the enqueue door cannot recreate the
// same doomed entry on the next tick.
func handleMergeUpBranchDeleted(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID string, entry *db.MergeQueueEntry, info *taskMergeInfo, wt, base string, pr int) error {
	taskID := entry.TaskID
	fan := parkFanout{gh: ghPoster(cfg.Gh), prov: prov, card: cfg.Card}
	state, stateErr := prStateOf(ctx, cfg.Gh, pr)
	if stateErr != nil {
		log.Printf("pipeline: merge %s: deleted branch %s; PR #%d state check failed: %v", taskID, entry.Branch, pr, stateErr)
	}
	if prIsMerged(state) {
		log.Printf("pipeline: merge %s: origin/%s is gone but PR #%d is MERGED — completing the done flip", taskID, entry.Branch, pr)
		return completeAlreadyMergedMergeGH(ctx, pool, cfg, fan, prov, teamID, entry, info, wt, base, pr)
	}

	label := strings.ToLower(strings.TrimSpace(state))
	if label == "" {
		label = "still open or unknown"
	}
	msg := fmt.Sprintf("auto merge-up failed: origin/%s was deleted while PR #%d is %s — restore the branch or reopen the PR, then re-approve to re-enqueue",
		entry.Branch, pr, label)
	if err := failMerge(ctx, pool, fan, entry.ID, taskID, msg); err != nil {
		return err
	}
	// Park out of ready_to_merge: the missing ref will not heal by retrying,
	// and leaving the task queued re-creates this failure after the cooldown.
	if _, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    status = 'pending_approval'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID); err != nil {
		return fmt.Errorf("pipeline: parking %s after deleted branch %s: %w", taskID, entry.Branch, err)
	}
	log.Printf("pipeline: merge %s failed once and parked — origin/%s was deleted (PR #%d state %q)",
		taskID, entry.Branch, pr, state)
	return nil
}

// runMergeUp folds origin/<base> into the remote branch ref. Returns the
// method name on success. A *git.ConflictError return means the merge-up is
// deterministically impossible (base cannot merge into the branch cleanly);
// ErrMergeUpRace means the branch moved underneath; anything else is
// infrastructure.
func runMergeUp(ctx context.Context, cfg MergeConfig, wt string, entry *db.MergeQueueEntry, pr int, base string) (method string, err error) {
	// A merged PR cannot be updated: GitHub answers 422 even when the branch
	// is a strict ancestor of the base. Check the lifecycle state first so a
	// merged PR short-circuits to the done flip instead of being classified
	// as a content conflict (MAQ-533).
	if prAlreadyMerged(ctx, cfg.Gh, pr) {
		return "", fmt.Errorf("%w: PR #%d", ErrMergeUpAlreadyMerged, pr)
	}
	// A missing origin/<branch> is its own case, not infrastructure: normal
	// post-merge cleanup deletes the branch, and a re-approve of an open PR
	// cannot heal a ref that is simply gone. Ask the remote rather than the
	// tracking ref: a plain fetch leaves a deleted branch's stale remote ref
	// in place. Classify before RevParse (whose output does not carry git's
	// "unknown revision" stderr).
	exists, refErr := git.RemoteBranchExists(wt, "origin", entry.Branch)
	if refErr != nil {
		return "", fmt.Errorf("reading origin/%s: %w", entry.Branch, refErr)
	}
	if !exists {
		return "", fmt.Errorf("%w: origin/%s", ErrMergeUpBranchDeleted, entry.Branch)
	}
	// The tip the caller's fetch observed — GitHub rejects the update if the
	// branch has moved since (HTTP 409 → ErrMergeUpRace), so a fixer's
	// mid-flight push can never be silently built over.
	headSHA, err := git.RevParse(wt, "origin/"+entry.Branch)
	if err != nil {
		// The remote probe above can race a concurrent post-merge branch
		// deletion between it and rev-parse; re-check against the remote so
		// that race still classifies as a deleted branch, not infrastructure.
		if stillThere, checkErr := git.RemoteBranchExists(wt, "origin", entry.Branch); checkErr == nil && !stillThere {
			return "", fmt.Errorf("%w: origin/%s", ErrMergeUpBranchDeleted, entry.Branch)
		}
		return "", fmt.Errorf("reading origin/%s: %w", entry.Branch, err)
	}
	apiErr := cfg.Gh.PRUpdateBranch(ctx, pr, headSHA)
	switch {
	case apiErr == nil:
		return "github update-branch", nil
	case errors.Is(apiErr, ErrMergeUpUpToDate):
		// GitHub's 422 "no new commits on the base branch" means the branch
		// already contains the base. Treat it as a successful no-op so the
		// caller re-checks mergeability instead of parking a conflict.
		return "github update-branch (already up to date)", nil
	case errors.Is(apiErr, ErrMergeUpConflict):
		// GitHub's own three-way merge says conflict — the local fallback
		// would deterministically conflict on the same inputs. Skip it.
		return "", &git.ConflictError{}
	case errors.Is(apiErr, ErrMergeUpRace):
		return "", apiErr
	default:
		log.Printf("pipeline: merge %s: update-branch API unavailable (%v) — falling back to a local merge-up",
			entry.TaskID, apiErr)
	}
	if err := mergeUpLocal(wt, entry.Branch, base); err != nil {
		return "", err
	}
	return "local merge", nil
}

// mergeUpLocal merges origin/<base> into origin/<branch> on the REF, never
// in the checked-out task worktree: a throwaway detached worktree at the
// branch tip (the build-gate pattern), a --no-ff merge of the base, then a
// strict fast-forward push of the merge commit. A conflicted merge aborts
// and surfaces as *git.ConflictError with the file list. The worktree is
// removed on EVERY path.
func mergeUpLocal(wt, branch, base string) error {
	admin, err := git.CommonDir(wt)
	if err != nil {
		return fmt.Errorf("merge-up: repo root: %w", err)
	}
	// MAQ-348: pin the refs to SHAs in the source repo before creating the
	// worktree. The detach below runs in the admin repo, but resolving both
	// sides once makes the merge-up build/merge exactly the tips the caller
	// observed, immune to a ref moving between materialization and merge.
	tip, err := git.RevParse(admin, "origin/"+branch)
	if err != nil {
		return fmt.Errorf("merge-up: resolve origin/%s: %w", branch, err)
	}
	baseTip, err := git.RevParse(admin, "origin/"+base)
	if err != nil {
		return fmt.Errorf("merge-up: resolve origin/%s: %w", base, err)
	}
	// ADR-0022 L2: same resolved workspace temp root as the merge gate.
	tmpRoot := workspaceTmpRoot(admin)
	if err := ensureWorkspaceTmpRoot(tmpRoot); err != nil {
		return fmt.Errorf("merge-up: %w", err)
	}
	dir, err := os.MkdirTemp(tmpRoot, mergeUpDirPrefix)
	if err != nil {
		return fmt.Errorf("merge-up: temp dir: %w", err)
	}
	// git worktree add wants a non-existent path; MkdirTemp reserved the
	// name, now yield it.
	if err := os.Remove(dir); err != nil {
		return fmt.Errorf("merge-up: temp dir: %w", err)
	}
	// Single cleanup point for every return below: git remove first, then a
	// raw rm + prune if git still balks (a killed merge can leave locks).
	defer func() {
		if rmErr := git.WorktreeRemove(admin, dir); rmErr != nil {
			os.RemoveAll(dir)
			_ = git.WorktreePrune(admin)
		}
	}()

	if err := git.WorktreeAddDetached(admin, dir, tip); err != nil {
		return fmt.Errorf("merge-up: materialize origin/%s (%s): %w", branch, tip, err)
	}
	if _, err := git.MergeRefs(dir, baseTip,
		fmt.Sprintf("Merge %s into %s (auto merge-up)", base, branch)); err != nil {
		return err // ConflictError (already aborted) or infrastructure
	}
	// Fast-forward only: the merge commit sits on top of the exact tip we
	// materialized, so a rejection means the remote moved — a race, not
	// something to force.
	if err := git.PushHEAD(dir, "origin", branch); err != nil {
		return fmt.Errorf("merge-up: push %s: %w", branch, err)
	}
	return nil
}

// mergeUpCommentBody is the per-failed-attempt PR comment (the MAQ-16/#18
// transport): what was tried, the conflicting files, and the budget state.
// alreadyParked (MAQ-42) adjusts the trailer for the parked-branch pass —
// the task is ALREADY needs-human, so the comment reports a failed heal
// instead of announcing a park.
func mergeUpCommentBody(branch, base string, files []string, attempts int, alreadyParked bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🤖 Auto merge-up failed (attempt %d/%d): `%s` cannot be merged into `%s` cleanly.",
		attempts, maxMergeUps, base, branch)
	if len(files) > 0 {
		b.WriteString("\n\nConflicting files:\n")
		for _, f := range files {
			fmt.Fprintf(&b, "- `%s`\n", f)
		}
	}
	if alreadyParked {
		if attempts < maxMergeUps {
			b.WriteString("\n\nThe parked branch is frozen while the task waits for you; approve the current head to rematerialize it once, or comment `maquinista resolve` to spawn a merger session.")
		} else {
			b.WriteString("\n\nMerge-up budget exhausted — the task stays parked for you and this pass goes quiet. Push a resolution, or comment `maquinista resolve` to spawn a merger session.")
		}
		return b.String()
	}
	if attempts < maxMergeUps {
		b.WriteString("\nThe merge gate will retry on the next pass; after 2 failed merge-ups the task parks for a human decision.")
	} else {
		b.WriteString("\n\nTask parked for you — push a resolution, or comment `maquinista resolve` to spawn a merger session.")
	}
	return b.String()
}

// postMergeUpComment is best-effort by contract (the #18 transport): a
// failed comment post logs and never fails the conflict leg — the queue
// state remains the system of record.
func postMergeUpComment(ctx context.Context, g GhRunner, pr int, body string) {
	if g == nil {
		return
	}
	if err := g.PRPostComment(ctx, pr, body); err != nil {
		log.Printf("pipeline: PR #%d merge-up comment: %v (continuing)", pr, err)
	}
}

// ---- parked-branch rematerialization (MAQ-364) -------------------------
//
// MAQ-42 used to heal parked branches on EVERY dispatch tick. MAQ-364
// reverses that: a card parked pending_approval is waiting for a human and
// its branch is frozen. The only rematerialization left is the explicit
// approve-head decision ("accept the current head"), performed exactly once
// between the decision and the pending_approval -> ready_to_merge flip. The
// approve-reround path intentionally does not touch the branch: a new
// implementor round owns it.
//
// RunParkedMergeUpPass remains as a compatibility no-op for callers/tests
// that used to drive the periodic pass; the dispatch loop no longer calls
// it. The explicit arm reuses the same merge-up machinery (GitHub
// update-branch first, local ref merge fallback) but never consumes the
// merge-up budget and never loops: success increments the per-task
// parked_mergeup_heals counter and the caller then transitions the task.

// parkedMergeUpPass is retained as an inert compatibility wrapper. The
// dispatch loop must not heal parked branches (MAQ-364: parked is frozen).
func parkedMergeUpPass(ctx context.Context, pool *pgxpool.Pool, g GhRunner) error {
	return nil
}

// RunParkedMergeUpPass is the old MAQ-42 periodic heal. Since MAQ-364 a
// parked branch is frozen while the card waits for a human, so this pass is
// a no-op. Rematerialization happens only through the explicit approve-head
// decision (RematerializeParkedBranch).
func RunParkedMergeUpPass(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, g GhRunner) (int, error) {
	return 0, nil
}

// RematerializeParkedBranch folds origin/<base> into the parked task's
// branch exactly once for the approve-head decision. It returns healed=true
// only when the remote branch was actually stale and the merge-up verified.
// A clean/current branch is a no-op (healed=false). A deterministic conflict
// returns an error and leaves the task parked: the caller must not flip to
// ready_to_merge over a branch it could not rematerialize. Infrastructure
// git/transport trouble is logged and treated as "no heal" (accept the head;
// the gate re-checks it), matching the pipeline's infra-vs-verdict rule. No
// merge-up budget is consumed here — this is a human decision, not the
// gate's retry loop.
func RematerializeParkedBranch(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, g GhRunner, taskID, prURL, wt string) (bool, error) {
	ghMode := cfg.Mode == MergeModeGH && g != nil
	pr := 0
	var err error
	if ghMode {
		pr, err = prFromPullURL(prURL)
		if err != nil {
			return false, fmt.Errorf("pipeline: parked rematerialize %s: %w", taskID, err)
		}
		// MAQ-533: a merged PR needs no branch work. Calling update-branch
		// here returned 422 for every parked task whose PR had already been
		// squash-merged, which the old classifier reported as a conflict and
		// left the task parked forever. Let the caller accept the head; the
		// merge path then finishes the done flip from the PR state.
		if prAlreadyMerged(ctx, g, pr) {
			db.AddObservation(pool, taskID, "merger",
				fmt.Sprintf("Approve-head rematerialization skipped: PR #%d is already merged; no branch update is needed.", pr))
			log.Printf("pipeline: parked rematerialize %s: PR #%d is already MERGED — skipping merge-up", taskID, pr)
			return false, nil
		}
	}
	// A `resolve` merger session owns the branch while its episode is in
	// flight. Do not push under it; the human can approve again once the
	// merger finishes.
	pending, err := mergerEpisodePending(ctx, pool, taskID)
	if err != nil {
		return false, fmt.Errorf("pipeline: parked rematerialize %s: merger episode check: %w", taskID, err)
	}
	if pending {
		return false, fmt.Errorf("pipeline: parked rematerialize %s: a merger episode is in flight — retry the approve after it finishes", taskID)
	}
	if err := git.Fetch(wt, "origin"); err != nil {
		// Infrastructure trouble reading the worktree is not a code verdict:
		// accept the head without a heal rather than block the human.
		log.Printf("pipeline: parked rematerialize %s: fetch failed (accepting head without heal): %v", taskID, err)
		return false, nil
	}
	base, err := defaultBranch(wt)
	if err != nil {
		base = "main"
	}
	branch, err := git.CurrentBranch(wt)
	if err != nil {
		log.Printf("pipeline: parked rematerialize %s: branch unreadable (accepting head without heal): %v", taskID, err)
		return false, nil
	}
	if exists, err := git.RefExists(wt, "origin/"+branch); err != nil {
		log.Printf("pipeline: parked rematerialize %s: ref check failed (accepting head without heal): %v", taskID, err)
		return false, nil
	} else if !exists {
		// A local-only branch has nothing to fold on the remote yet; the
		// merge gate's rebase/push leg publishes it after the transition.
		return false, nil
	}
	upToDate, err := git.IsAncestor(wt, "origin/"+base, "origin/"+branch)
	if err != nil {
		log.Printf("pipeline: parked rematerialize %s: ancestry failed (accepting head without heal): %v", taskID, err)
		return false, nil
	}
	if upToDate {
		return false, nil
	}

	probe := &db.MergeQueueEntry{TaskID: taskID, Branch: branch, WorktreeDir: wt, BaseBranch: base}
	var method string
	var upErr error
	if ghMode {
		cfg.Gh = g
		method, upErr = runMergeUp(ctx, cfg, wt, probe, pr, base)
	} else {
		// Local mode has no PR tooling: merge the base into the branch ref
		// directly (same throwaway-worktree machinery, no budget).
		upErr = mergeUpLocal(wt, branch, base)
		method = "local merge"
	}
	if upErr == nil {
		// Verify like the gate: an API success that did not actually move
		// the ref is not a heal.
		if err := git.Fetch(wt, "origin"); err != nil {
			log.Printf("pipeline: parked rematerialize %s: verification fetch failed (accepting head without heal): %v", taskID, err)
			return false, nil
		}
		mergeable, err := git.IsAncestor(wt, "origin/"+base, "origin/"+branch)
		if err != nil {
			log.Printf("pipeline: parked rematerialize %s: verification failed (accepting head without heal): %v", taskID, err)
			return false, nil
		}
		if mergeable {
			heals, herr := db.BumpParkedMergeUpHeals(pool, taskID)
			if herr != nil {
				log.Printf("pipeline: parked rematerialize %s: heal counter: %v", taskID, herr)
			}
			db.AddObservation(pool, taskID, "merger",
				fmt.Sprintf("Approve-head rematerialized parked branch %s once via %s (origin/%s folded in); heal count %d. Proceeding to ready_to_merge.",
					branch, method, base, heals))
			notifyTaskf(ctx, pool, taskID, "🔀 Branch stale — %s: approving the current head — the parked branch %s was stale, so origin/%s was folded in once (%s); moving to Ready to Merge.",
				taskTitle(ctx, pool, taskID), branch, base, method)
			log.Printf("pipeline: parked rematerialize %s healed branch %s via %s (heal %d) for approve-head", taskID, branch, method, heals)
			return true, nil
		}
		upErr = &git.ConflictError{}
	}
	if errors.Is(upErr, ErrMergeUpRace) {
		return false, fmt.Errorf("pipeline: parked rematerialize %s: branch moved during the merge-up — no transition; retry the approve", taskID)
	}
	var conflict *git.ConflictError
	if errors.As(upErr, &conflict) {
		files := conflict.Files
		db.AddObservation(pool, taskID, "merger",
			fmt.Sprintf("Approve-head rematerialization of parked branch %s conflicted with origin/%s (files: %s). Task stays parked for a human resolution; no ready_to_merge flip.",
				branch, base, strings.Join(files, ", ")))
		return false, fmt.Errorf("pipeline: parked rematerialize %s: branch %s conflicts with origin/%s (%s) — resolve it (maquinista resolve) and approve again",
			taskID, branch, base, strings.Join(files, ", "))
	}
	// Infrastructure failure (network/gh/push transport): the work is safe
	// and the human asked to accept the head, so do not block the transition
	// on a transport hiccup.
	log.Printf("pipeline: parked rematerialize %s: merge-up failed (accepting head without heal): %v", taskID, upErr)
	return false, nil
}
