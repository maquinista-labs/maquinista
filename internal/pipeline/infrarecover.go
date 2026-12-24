// Implementor infra-failure recovery (MAQ-466).
//
// Before this pass an egress/LLM stop on the implementor phase left the task
// terminal `failed` and, because the sync loop skipped infra stops, the board
// card stayed In Progress forever. Neither the promoter (reads Backlog) nor
// the bridge (reads Todo) could see it, so the card was stranded even though
// no live leg existed. New stops now park the card in Backlog and implementor
// egress retries use the spawn ladder, but already-stranded rows still need a
// state-machine exit. This pass supplies it: a failed implementor infra stop
// is re-armed once, with its retry ledger checkpointed so the old episode's
// budget cannot immediately fail it again.
//
// The recovery is deliberately one-shot per task (metadata marker). A task
// that fails again after recovery follows the normal terminal path: the card
// goes to Backlog for a fresh intake row rather than looping the same dead
// task forever. Reviewer/fixer/merger infra stops are left alone — their
// state machine already has a re-dispatch path, and reopening them here would
// duplicate it.

package pipeline

import (
	"context"
	"errors"
	"log"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// infraRecoveredMarker is the task metadata key that makes the recovery
// one-shot. It survives later failures so a genuinely broken task cannot be
// rearmed into an infinite failed→ready loop by this belt.
const infraRecoveredMarker = "infra_recovered_at"

// recoverInfraFailedCandidatesSQL selects failed implementor infra stops that
// still have an artifact to continue from (the worktree) and have never been
// auto-recovered. The newest verdict row names the arm; only implementor
// stops start with "watchdog: implementor".
//
// The pass must not resurrect a card the bridge already moved on. A fresh
// intake row for the same issue re-points ticket_issue_map.task_id; the old
// failed task sharing the issue's sibling worktree would otherwise be claimed
// alongside the new one. Likewise a card that reached Done is finished. Skip
// both: a mapping that no longer points at this task (matched by issue id or
// key from metadata) or a mapping whose last synced column is Done. Tasks
// with no mapping row at all still recover — mapping is a board concern, not
// a prerequisite for the worktree continuation.
const recoverInfraFailedCandidatesSQL = `
SELECT t.id
FROM tasks t
WHERE t.status = 'failed'
  AND t.metadata->>'stop_reason' = 'infra'
  AND NOT (COALESCE(t.metadata, '{}'::jsonb) ? '` + infraRecoveredMarker + `')
  AND t.worktree_path IS NOT NULL AND t.worktree_path <> ''
  AND NOT EXISTS (
        SELECT 1 FROM ticket_issue_map m
        WHERE m.task_id = t.id
          AND COALESCE(m.last_synced_state, '') = 'Done')
  AND NOT EXISTS (
        SELECT 1 FROM ticket_issue_map m
        WHERE m.task_id <> t.id
          AND (m.issue_id = t.metadata->>'ticket_issue_id'
               OR (t.metadata->>'issue_key' IS NOT NULL
                   AND m.issue_key = t.metadata->>'issue_key')))
  AND COALESCE((
        SELECT tc.content FROM task_context tc
        WHERE tc.task_id = t.id AND tc.kind = 'verdict'
        ORDER BY tc.created_at DESC, tc.id DESC
        LIMIT 1), '') LIKE 'watchdog: implementor%'
ORDER BY t.status_since
LIMIT 100`

// recoverInfraFailedPass re-arms failed implementor infra stops to ready. It
// runs on the dispatch tick so the scheduler can claim the fresh leg on its
// next wake. Every transition is guarded and durable (metadata marker +
// recovery observation), so concurrent dispatchers cannot double-reopen.
func recoverInfraFailedPass(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, recoverInfraFailedCandidatesSQL)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, taskID := range ids {
		recovered, err := recoverInfraFailedTask(ctx, pool, taskID)
		if err != nil {
			log.Printf("pipeline: infra-recover: task=%s: %v", taskID, err)
			continue
		}
		if recovered {
			log.Printf("pipeline: infra-recover: task=%s failed→ready — implementor infra stop re-armed with a fresh retry ledger", taskID)
			notifyTaskf(ctx, pool, taskID,
				"🔄 Re-armed — %s: an implementor infrastructure failure was requeued to ready with a fresh retry budget. No action needed.",
				TaskTitle(ctx, pool, taskID))
		}
	}
	return nil
}

func recoverInfraFailedTask(ctx context.Context, pool *pgxpool.Pool, taskID string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	// Re-check the reclaim guard inside this transaction, and lock the mapping
	// rows that could invalidate it. The candidate query's plain SELECT is only
	// a prefilter: claimIssue repoints ticket_issue_map.task_id under a
	// `FOR UPDATE OF m` lock, so locking the same rows here means either the
	// repoint commits first (we see the new task_id and skip) or our recovery
	// commits first (claimIssue then sees a live task and declines to reclaim).
	// Without this, a repoint between candidate selection and the UPDATE could
	// resurrect the old task alongside the fresh intake task.
	var issueID, issueKey *string
	err = tx.QueryRow(ctx, `
		SELECT metadata->>'ticket_issue_id', metadata->>'issue_key'
		FROM tasks WHERE id = $1
	`, taskID).Scan(&issueID, &issueKey)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	rows, err := tx.Query(ctx, `
		SELECT task_id, COALESCE(last_synced_state, '')
		FROM ticket_issue_map
		WHERE task_id = $1
		   OR ($2::text IS NOT NULL AND issue_id = $2)
		   OR ($3::text IS NOT NULL AND issue_key = $3)
		FOR UPDATE
	`, taskID, issueID, issueKey)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var mappedTaskID, lastSynced string
		if err := rows.Scan(&mappedTaskID, &lastSynced); err != nil {
			rows.Close()
			return false, err
		}
		if mappedTaskID != taskID || lastSynced == "Done" {
			rows.Close()
			return false, nil // bridge reclaimed the card / finished it while we selected
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'ready',
		    claimed_by = NULL,
		    claimed_at = NULL,
		    owner_agent_id = NULL,
		    attempt = 0,
		    spawn_failures = 0,
		    spawn_backoff_until = NULL,
		    metadata = (COALESCE(metadata, '{}'::jsonb) - 'stop_reason' - 'infra_cause') ||
		               jsonb_build_object('`+infraRecoveredMarker+`', NOW())
		WHERE id = $1
		  AND status = 'failed'
		  AND metadata->>'stop_reason' = 'infra'
		  AND NOT (COALESCE(metadata, '{}'::jsonb) ? '`+infraRecoveredMarker+`')
		  AND NOT EXISTS (
		        SELECT 1 FROM ticket_issue_map m
		        WHERE m.task_id = tasks.id
		          AND COALESCE(m.last_synced_state, '') = 'Done')
		  AND NOT EXISTS (
		        SELECT 1 FROM ticket_issue_map m
		        WHERE m.task_id <> tasks.id
		          AND (m.issue_id = tasks.metadata->>'ticket_issue_id'
		               OR (tasks.metadata->>'issue_key' IS NOT NULL
		                   AND m.issue_key = tasks.metadata->>'issue_key')))
	`, taskID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil // raced with another dispatcher / operator
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ($1, 'observation', $2, $3)
	`, taskID,
		"failed→ready recovery (MAQ-466): implementor infrastructure failure auto-requeued; retry ledger checkpointed so the next leg starts with a fresh infra budget",
		CauseInfraRecovery); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
