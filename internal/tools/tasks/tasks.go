// Package tasks is the typed Go surface for task DAG mutations from
// Appendix D. Agents reach it through the maquinista CLI wrapper or MCP;
// the DB remains authoritative, so no caching here.
package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	gitrepo "github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// Task is the insert payload.
type Task struct {
	ID           string
	Title        string
	Body         string
	Priority     int
	ProjectID    *string
	Role         string // 'executor' | 'implementor' | 'planner' | …
	WorktreePath *string

	// Origin links the task back to the chat ask that produced it (ADR-0027).
	// All fields are optional: ticket-bridge and CLI tasks have no chat
	// origin. OriginInboxID references agent_inbox(id).
	OriginChannel  string
	OriginChatID   *int64
	OriginThreadID string
	OriginInboxID  *string

	// OwnerAgentID is the durable owner (the specialist the coordinator
	// defers to). It is distinct from claimed_by, the transient execution
	// lease. Empty leaves the column NULL.
	OwnerAgentID string

	// Status is the initial task status. Empty leaves the DB default
	// ('pending'); intake uses 'ready' so the task is claimable after the
	// coordinator creates it.
	Status string
}

// CreateTask inserts a task row. Role='implementor' requires WorktreePath
// since the implementor spawn depends on it (§D.3). Title cannot be empty.
// Origin/owner fields are nullable and stored first-class per ADR-0027.
//
// A non-NULL OriginInboxID is an intake idempotency key (unique index
// uq_tasks_origin_inbox): if the asking inbox row already produced a task,
// the insert is a no-op and the existing task id is returned. A redelivered
// inbox row therefore converges on the same task instead of creating a
// second one.
func CreateTask(ctx context.Context, pool *pgxpool.Pool, t Task) (string, error) {
	if strings.TrimSpace(t.Title) == "" {
		return "", errors.New("title required")
	}
	if strings.TrimSpace(t.ID) == "" {
		return "", errors.New("id required")
	}
	if t.Role == "implementor" && (t.WorktreePath == nil || *t.WorktreePath == "") {
		return "", errors.New("worktree_path required when role=implementor")
	}

	var id string
	err := pool.QueryRow(ctx, `
		INSERT INTO tasks
			(id, title, body, priority, project_id, worktree_path, metadata,
			 origin_channel, origin_chat_id, origin_thread_id, origin_inbox_id,
			 owner_agent_id, status)
		VALUES ($1, $2, $3, COALESCE(NULLIF($4, 0), 5), $5, $6,
		        jsonb_build_object('role', $7::text),
		        NULLIF($8, ''), $9, NULLIF($10, ''), NULLIF($11, '')::uuid, NULLIF($12, ''),
		        COALESCE(NULLIF($13, ''), 'pending'))
		ON CONFLICT (origin_inbox_id) WHERE origin_inbox_id IS NOT NULL DO NOTHING
		RETURNING id
	`, t.ID, t.Title, t.Body, t.Priority, t.ProjectID, t.WorktreePath, t.Role,
		t.OriginChannel, t.OriginChatID, t.OriginThreadID, t.OriginInboxID,
		t.OwnerAgentID, t.Status).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("insert task: %w", err)
	}

	// The origin-inbox unique index fired: this ask already has a task.
	if t.OriginInboxID == nil || *t.OriginInboxID == "" {
		return "", errors.New("insert task: no row returned")
	}
	if err := pool.QueryRow(ctx, `
		SELECT id FROM tasks WHERE origin_inbox_id = NULLIF($1, '')::uuid
	`, *t.OriginInboxID).Scan(&id); err != nil {
		return "", fmt.Errorf("lookup task for origin inbox: %w", err)
	}
	return id, nil
}

// AddDep adds a dependency edge: `taskID` depends on `dependsOn`. The
// caller should invoke ValidateDAG after a batch of AddDep calls to catch
// cycles — we don't do it here because intermediate states during a large
// plan write may be temporarily acyclic-invalid.
func AddDep(ctx context.Context, pool *pgxpool.Pool, taskID, dependsOn string) error {
	if taskID == dependsOn {
		return errors.New("self-dependency")
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO task_deps (task_id, depends_on) VALUES ($1, $2)
		ON CONFLICT DO NOTHING
	`, taskID, dependsOn)
	return err
}

// ValidateDAG walks task_deps with WITH RECURSIVE and fails if any cycle
// exists. Returns nil on a clean DAG.
func ValidateDAG(ctx context.Context, pool *pgxpool.Pool) error {
	var cycle []string
	err := pool.QueryRow(ctx, `
		WITH RECURSIVE walk(id, path, cycle) AS (
			SELECT task_id, ARRAY[task_id, depends_on], task_id = depends_on
			  FROM task_deps
			UNION ALL
			SELECT d.task_id, w.path || d.depends_on,
			       d.depends_on = ANY(w.path)
			FROM task_deps d
			JOIN walk w ON w.path[array_upper(w.path,1)] = d.task_id
			WHERE NOT w.cycle
		)
		SELECT path FROM walk WHERE cycle LIMIT 1
	`).Scan(&cycle)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("validate dag: %w", err)
	}
	return fmt.Errorf("cycle detected: %s", strings.Join(cycle, " → "))
}

// SetPRUrl records the opened-PR URL and flips status/pr_state to 'review'/'open'.
// The flip is the guarded transition (MAQ-22): the UPDATE only lands when
// the recorded PR state actually changes, and the Pipeline-topic one-liner
// fires exactly once per transition — a re-set with the same URL/state is
// an idempotent no-op that announces nothing; a NEW URL is a new PR-opened
// transition and announces again.
//
// The flip is also state-aware (MAQ-325): a task already in
// 'ready_to_merge' keeps that status — it is never downgraded back to
// 'review'. The merge enqueue pass scans ready_to_merge + pr_url, so
// stamping the URL there makes the task enqueue-eligible immediately
// instead of costing a full reviewer round to re-derive an approval it
// already has; the note says "PR linked". Fresh tasks (and any other
// status) keep the first-open behavior: flip to 'review' + announce.
//
// Delivery is an artifact fact, not a URL claim (MAQ-350): before any
// transition fires, the task branch is fetched and must carry commits past
// origin/main with a non-empty diff. A URL for an empty/absent branch keeps
// the task out of review and is refused loudly with the typed
// git.NothingDeliveredError; idempotent re-sets bypass the check (the
// transition already happened).
func SetPRUrl(ctx context.Context, pool *pgxpool.Pool, taskID, url string) error {
	if err := db.ValidatePRURLNumber(url); err != nil {
		return fmt.Errorf("set pr url: %w", err)
	}
	var title, status string
	var prURL, prState, worktree *string
	err := pool.QueryRow(ctx, `
		SELECT title, status, pr_url, pr_state, worktree_path
		FROM tasks WHERE id = $1
	`, taskID).Scan(&title, &status, &prURL, &prState, &worktree)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no task %q", taskID)
	}
	if err != nil {
		return err
	}

	// The guarded UPDATE below would be a no-op: this exact PR state is
	// already recorded on a task in a target state. Keep MAQ-22 idempotence
	// (silent re-set) without re-verifying an artifact that may have since
	// been cleaned up.
	if prURL != nil && *prURL == url && prState != nil && *prState == "open" &&
		(status == "review" || status == "ready_to_merge") {
		return nil
	}

	// MAQ-350: verify delivery BEFORE the state transition. A failure leaves
	// the task exactly where it was and announces the refusal verbatim.
	wt := ""
	if worktree != nil {
		wt = *worktree
	}
	if _, derr := gitrepo.CheckDelivery(wt, "", "origin/main"); derr != nil {
		pipeline.NotifyTaskf(ctx, pool, taskID,
			"⛔ Set-PR refused — %s: %v. Task stays %s.", title, derr, status)
		return derr
	}

	err = pool.QueryRow(ctx, `
		UPDATE tasks
		SET pr_url = $2, pr_state = 'open',
		    status = CASE WHEN status = 'ready_to_merge' THEN status ELSE 'review' END
		WHERE id = $1
		  AND (pr_url IS DISTINCT FROM $2
		       OR COALESCE(pr_state, '') IS DISTINCT FROM 'open'
		       OR (status IS DISTINCT FROM 'review'
		           AND status IS DISTINCT FROM 'ready_to_merge'))
		RETURNING title, status
	`, taskID, url).Scan(&title, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		// Raced into the target state after the read above (idempotent).
		var exists bool
		if qerr := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM tasks WHERE id = $1)`, taskID).Scan(&exists); qerr != nil {
			return qerr
		}
		if !exists {
			return fmt.Errorf("no task %q", taskID)
		}
		return nil
	}
	if err != nil {
		return err
	}
	// Task-stamped (MAQ-37): the canonical [MAQ-n] headline and the Linear
	// issue link ride via the notify seam's decoration; the task_id key
	// makes the note reply-commentable (MAQ-24). The landed status picks
	// the wording: ready_to_merge was kept (MAQ-325), everything else took
	// the review flip.
	if status == "ready_to_merge" {
		pipeline.NotifyTaskf(ctx, pool, taskID, "🔗 PR linked — %s: ready_to_merge kept (no review downgrade).\n🔗 PR: %s",
			pipeline.TaskTitle(ctx, pool, taskID), url)
		return nil
	}
	pipeline.NotifyTaskf(ctx, pool, taskID, "📤 PR opened — %s: review.\n🔗 PR: %s",
		pipeline.TaskTitle(ctx, pool, taskID), url)
	return nil
}

// MarkReview is a manual transition for tasks that should stop auto-claim
// (e.g., awaiting human review outside a PR).
func MarkReview(ctx context.Context, pool *pgxpool.Pool, taskID string) error {
	_, err := pool.Exec(ctx, `UPDATE tasks SET status='review' WHERE id=$1`, taskID)
	return err
}

// Release retires the task's live worker agent row(s) — the end-of-turn
// cleanup for the /work-on-task flow. Role-agnostic on purpose: heal cards
// dispatch role=healer rows through the same flow, and a role-keyed release
// silently retired nothing for them — the row stayed live and
// uq_agents_task_live blocked the reviewer spawn with no retire path left
// (MAQ-286). The uq index guarantees at most one live row per task, so the
// worker's role is irrelevant here: the turn is over, the slot must free.
// set-pr flips the task to 'review' but touches no agents row; without a
// release (or a maquinista-done, which pipeline implementors must not run —
// it would force status='done'), that slot stays blocked. The task row
// itself is untouched. Idempotent. Returns the number of rows retired.
func Release(ctx context.Context, pool *pgxpool.Pool, taskID string) (int64, error) {
	return db.RetireTaskAgents(ctx, pool, taskID)
}

// TaskByPR looks up the task whose pr_url matches url. Used by
// /close-pr to bridge webhook payload → task id.
func TaskByPR(ctx context.Context, pool *pgxpool.Pool, url string) (string, error) {
	var id string
	err := pool.QueryRow(ctx,
		`SELECT id FROM tasks WHERE pr_url = $1 LIMIT 1`, url).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, nil
}

// MarkMerged flips pr_state='merged', status='done'. The existing
// refresh_ready_tasks trigger (migration 001/003) fires on
// status='done' and promotes eligible dependents to 'ready'.
//
// The run-log capture rides this door too (ADR-0016 R-08): this is the
// foreign-task path — ZERO maquinista PRs, the deliverable PR lives in the
// target repo and a human/pr-closer marks the task merged — and the
// pr-closer webhook's path for native PRs merged outside the queue.
// Idempotent against the pipeline's guarded done-transition capture:
// ON CONFLICT (task_id) DO NOTHING keeps the first row.
func MarkMerged(ctx context.Context, pool *pgxpool.Pool, taskID string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET pr_state='merged', status='done', done_at=$2
		WHERE id=$1
	`, taskID, time.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no task %q", taskID)
	}
	// A done task has no live workers: retire every row for it in the same
	// transaction as the flip (mark-merged is the pr-closer/foreign path that
	// previously left stale running/stopped rows behind claim guards).
	if _, err := db.RetireTaskAgents(ctx, tx, taskID); err != nil {
		return fmt.Errorf("retiring task agents: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if err := pipeline.CaptureRunLog(ctx, pool, taskID); err != nil {
		return fmt.Errorf("run-log capture: %w (re-run mark-merged to retry — the row is the system of record)", err)
	}
	return nil
}

// MarkClosed flips pr_state='closed', status='failed' — the PR was
// rejected/abandoned. Dependents stay 'pending'.
func MarkClosed(ctx context.Context, pool *pgxpool.Pool, taskID string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE tasks SET pr_state='closed', status='failed' WHERE id=$1
	`, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no task %q", taskID)
	}
	// Failed is terminal too: retire every agent row for the task so no later
	// guard reads a dead round as a live claim.
	if _, err := db.RetireTaskAgents(ctx, tx, taskID); err != nil {
		return fmt.Errorf("retiring task agents: %w", err)
	}
	return tx.Commit(ctx)
}
