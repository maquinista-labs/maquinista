// Review delivery gate (MAQ-364). A task reaches 'review' through the done
// verb, and the done verb is not evidence that the branch carries an
// artifact: a first-token stall, a lost guest filesystem, or a manual
// MarkReview can put an empty branch in front of the dispatch loop. Spawning
// a reviewer on it spends a round on a zero diff and can only end in
// request_changes or a false approve, so the delivery fact is checked BEFORE
// the reviewer is minted:
//
//   - ErrNothingDelivered is a deterministic red artifact: review → ready
//     (fresh implementation), with the delivery fact in the ledger and no
//     review round burned. Repeated empty deliveries park pending_approval
//     at the same cap the MAQ-367 approval path uses.
//   - Any other git/fetch failure is infrastructure trouble, not a verdict:
//     log it and keep the existing dispatch behavior. A transient git error
//     must never silently re-queue a task whose branch may be fine.
//
// Non-git fixture worktrees (the dispatch tests' /tmp paths) are skipped;
// the gate applies only when the candidate has a resolvable repository.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	gitrepo "github.com/maquinista-labs/maquinista/internal/git"
)

// reviewDeliveryEmpty reports whether worktree's branch carries nothing past
// origin/main. ok=false means the gate could not decide (non-git fixture or
// an operational git error); callers must keep the normal dispatch path.
func reviewDeliveryEmpty(ctx context.Context, worktree string) (empty bool, cause error, ok bool) {
	if worktree == "" {
		return false, nil, false
	}
	if _, err := os.Stat(worktree); err != nil {
		return false, nil, false // fixture path (or already gone): no repo to gate
	}
	if _, err := gitrepo.RepoRoot(worktree); err != nil {
		return false, nil, false // not a git worktree — dispatch tests' fixtures
	}
	_, err := gitrepo.CheckDelivery(worktree, "", "origin/main")
	if err == nil {
		return false, nil, true
	}
	if errors.Is(err, gitrepo.ErrNothingDelivered) {
		return true, err, true
	}
	return false, err, false
}

// redispatchEmptyReview heals a review task whose branch has no delivered
// artifact: review → ready, guarded on the status, with the same ledger
// prefix/cap as redispatchUndelivered so the two arms share one re-dispatch
// budget. Returns true when it handled the task (the caller must not spawn a
// reviewer this tick).
func redispatchEmptyReview(ctx context.Context, pool *pgxpool.Pool, taskID string, cause error) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("review delivery: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var status string
	if err := tx.QueryRow(ctx, `
		SELECT status FROM tasks WHERE id = $1 FOR UPDATE
	`, taskID).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, tx.Commit(ctx)
		}
		return false, fmt.Errorf("review delivery: load task: %w", err)
	}
	if status != "review" {
		return false, tx.Commit(ctx) // raced out of review — nothing owed
	}

	var prior int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'observation'
		  AND content LIKE $2
	`, taskID, noArtifactLedgerPrefix+"%").Scan(&prior); err != nil {
		return false, fmt.Errorf("review delivery: count: %w", err)
	}

	why := fmt.Sprintf("%s: %v — review dispatch refused; re-dispatching for a fresh implementation", noArtifactLedgerPrefix, cause)
	landed, ledgerKind := "ready", "observation"
	if prior >= noArtifactRedispatchCap {
		landed, ledgerKind = "pending_approval", "verdict"
		tag, err := tx.Exec(ctx, `
			UPDATE tasks SET status = 'pending_approval', claimed_by = NULL, claimed_at = NULL
			WHERE id = $1 AND status = 'review'
		`, taskID)
		if err != nil {
			return false, fmt.Errorf("review delivery: park: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, tx.Commit(ctx)
		}
		why = fmt.Sprintf("VERDICT: request_changes — %s; %d re-dispatches already spent, parking needs-human", noArtifactLedgerPrefix, prior)
	} else {
		tag, err := tx.Exec(ctx, `
			UPDATE tasks
			SET    status = 'ready', claimed_by = NULL, claimed_at = NULL,
			       owner_agent_id = NULL,
			       done_at = NULL, pr_state = NULL
			WHERE  id = $1 AND status = 'review'
		`, taskID)
		if err != nil {
			return false, fmt.Errorf("review delivery: requeue: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, tx.Commit(ctx)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content)
		VALUES ($1, $2, $3)
	`, taskID, ledgerKind, why); err != nil {
		return false, fmt.Errorf("review delivery: ledger: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("review delivery: commit: %w", err)
	}

	if landed == "ready" {
		NotifyTaskf(ctx, pool, taskID,
			"🔁 Redispatch — %s: review dispatch found no delivered artifact (%v) — sent back to implementation for a fresh attempt. No action needed.",
			TaskTitle(ctx, pool, taskID), cause)
	} else {
		NotifyTaskf(ctx, pool, taskID,
			"🆘 Needs human — %s: review keeps reaching an empty branch (%v) — the machine gave up and is waiting for you.",
			TaskTitle(ctx, pool, taskID), cause)
	}
	return true, nil
}

// gateReviewDelivery is the dispatch-pass hook: an empty branch is re-queued
// before the reviewer is minted. Infrastructure errors are logged and fall
// through (the existing spawn path decides); a handled task is skipped.
func gateReviewDelivery(ctx context.Context, pool *pgxpool.Pool, taskID, worktree string) bool {
	empty, cause, ok := reviewDeliveryEmpty(ctx, worktree)
	if ok && !empty {
		return false
	}
	if ok && empty {
		handled, err := redispatchEmptyReview(ctx, pool, taskID, cause)
		if err != nil {
			log.Printf("pipeline: dispatch: deliverable gate %s: %v", taskID, err)
			return false
		}
		if handled {
			log.Printf("pipeline: dispatch: %s carries no delivered artifact (%v) — reviewer not spawned", taskID, cause)
		}
		return handled
	}
	if cause != nil {
		log.Printf("pipeline: dispatch: deliverable gate %s: %v (not a verdict — spawning as before)", taskID, cause)
	}
	return false
}
