// Fixer delivery gate (MAQ-365). A task reaches 'changes_requested' through a
// reviewer verdict, and a fixer round is dispatched on the SAME branch. That
// branch is evidence of the work under review: when it carries zero commits or
// zero changed files past origin/main, there is nothing for the fixer to fix.
// Spawning one anyway spends a fixer episode and a later review round on an
// empty tree — and the branch never gets the implementation it is missing.
//
// The gate is the fixer-side counterpart of the review delivery check: before
// minting a fixer, the branch is tested against origin/main. An empty branch
// is re-dispatched to implementation (changes_requested → ready) and the
// delivery fact is recorded in the same shared no-artifact ledger/cap used by
// the approval and review arms. Git/infrastructure errors are NOT a verdict:
// they log and fall through to the normal spawn path.
//
// Non-git fixture worktrees (the dispatch tests' /tmp paths) are skipped; the
// gate applies only when the candidate has a resolvable repository.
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

// fixerDeliveryEmpty reports whether worktree's branch carries nothing past
// origin/main. ok=false means the gate could not decide (non-git fixture or
// an operational git error); callers must keep the normal fixer path.
func fixerDeliveryEmpty(ctx context.Context, worktree string) (empty bool, cause error, ok bool) {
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

// redispatchEmptyFix heals a changes_requested task whose branch has no
// delivered artifact: changes_requested → ready, guarded on the status, with
// the same ledger prefix/cap as the other no-artifact arms. Returns true when
// it handled the task (the caller must not spawn a fixer this tick).
func redispatchEmptyFix(ctx context.Context, pool *pgxpool.Pool, taskID string, cause error) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("fixer delivery: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var status string
	if err := tx.QueryRow(ctx, `
		SELECT status FROM tasks WHERE id = $1 FOR UPDATE
	`, taskID).Scan(&status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, tx.Commit(ctx)
		}
		return false, fmt.Errorf("fixer delivery: load task: %w", err)
	}
	if status != "changes_requested" {
		return false, tx.Commit(ctx) // raced out of the fix episode — nothing owed
	}

	var prior int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'observation'
		  AND content LIKE $2
	`, taskID, noArtifactLedgerPrefix+"%").Scan(&prior); err != nil {
		return false, fmt.Errorf("fixer delivery: count: %w", err)
	}

	why := fmt.Sprintf("%s: %v — fixer dispatch refused; re-dispatching for a fresh implementation", noArtifactLedgerPrefix, cause)
	landed, ledgerKind := "ready", "observation"
	if prior >= noArtifactRedispatchCap {
		landed, ledgerKind = "pending_approval", "verdict"
		tag, err := tx.Exec(ctx, `
			UPDATE tasks SET status = 'pending_approval', claimed_by = NULL, claimed_at = NULL
			WHERE id = $1 AND status = 'changes_requested'
		`, taskID)
		if err != nil {
			return false, fmt.Errorf("fixer delivery: park: %w", err)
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
			WHERE  id = $1 AND status = 'changes_requested'
		`, taskID)
		if err != nil {
			return false, fmt.Errorf("fixer delivery: requeue: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, tx.Commit(ctx)
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content)
		VALUES ($1, $2, $3)
	`, taskID, ledgerKind, why); err != nil {
		return false, fmt.Errorf("fixer delivery: ledger: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("fixer delivery: commit: %w", err)
	}

	if landed == "ready" {
		NotifyTaskf(ctx, pool, taskID,
			"🔁 Redispatch — %s: fix round had no delivered artifact (%v) — sent back to implementation for a fresh attempt. No action needed.",
			TaskTitle(ctx, pool, taskID), cause)
	} else {
		NotifyTaskf(ctx, pool, taskID,
			"🆘 Needs human — %s: fix rounds keep receiving an empty branch (%v) — the machine gave up and is waiting for you.",
			TaskTitle(ctx, pool, taskID), cause)
	}
	return true, nil
}

// gateFixerDelivery is the fixer-pass hook: an empty branch is re-queued
// before the fixer is minted. Infrastructure errors are logged and fall
// through (the existing spawn path decides); a handled task is skipped.
func gateFixerDelivery(ctx context.Context, pool *pgxpool.Pool, taskID, worktree string) bool {
	empty, cause, ok := fixerDeliveryEmpty(ctx, worktree)
	if ok && !empty {
		return false
	}
	if ok && empty {
		handled, err := redispatchEmptyFix(ctx, pool, taskID, cause)
		if err != nil {
			log.Printf("pipeline: dispatch: fixer delivery gate %s: %v", taskID, err)
			return false
		}
		if handled {
			log.Printf("pipeline: dispatch: %s carries no delivered artifact (%v) — fixer not spawned", taskID, cause)
		}
		return handled
	}
	if cause != nil {
		log.Printf("pipeline: dispatch: fixer delivery gate %s: %v (not a verdict — spawning as before)", taskID, cause)
	}
	return false
}
