package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/verification"
)

// Task represents a work unit.
type Task struct {
	ID               string          `json:"id"`
	Title            string          `json:"title"`
	Body             string          `json:"body"`
	Status           string          `json:"status"`
	Priority         int             `json:"priority"`
	ClaimedBy        *string         `json:"claimed_by,omitempty"`
	ClaimedAt        *time.Time      `json:"claimed_at,omitempty"`
	DoneAt           *time.Time      `json:"done_at,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	Attempt          int             `json:"attempt"`
	MaxAttempts      int             `json:"max_attempts"`
	ProjectID        *string         `json:"project_id,omitempty"`
	Metadata         json.RawMessage `json:"metadata,omitempty"`
	RequiresApproval bool            `json:"requires_approval"`
	ApprovedBy       *string         `json:"approved_by,omitempty"`
	ApprovedAt       *time.Time      `json:"approved_at,omitempty"`
	RejectionReason  *string         `json:"rejection_reason,omitempty"`
	// ParkedMergeUpHeals counts successful explicit approve-head
	// rematerializations of this task's parked branch (MAQ-364).
	ParkedMergeUpHeals int `json:"parked_mergeup_heals"`
	// Origin is the chat thread that asked for the task (ADR-0027). All
	// fields are NULL for ticket-bridge and CLI tasks.
	OriginChannel  *string `json:"origin_channel,omitempty"`
	OriginChatID   *int64  `json:"origin_chat_id,omitempty"`
	OriginThreadID *string `json:"origin_thread_id,omitempty"`
	OriginInboxID  *string `json:"origin_inbox_id,omitempty"`
	// OwnerAgentID is the durable responsible agent (ADR-0027), distinct
	// from the transient claimed_by execution lease.
	OwnerAgentID *string `json:"owner_agent_id,omitempty"`
}

// TaskContext represents a persistent context entry for a task.
type TaskContext struct {
	ID         int64     `json:"id"`
	TaskID     string    `json:"task_id"`
	AgentID    *string   `json:"agent_id,omitempty"`
	Kind       string    `json:"kind"`
	Content    string    `json:"content"`
	SourceTask *string   `json:"source_task,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// Agent represents a running agent instance.
type Agent struct {
	ID           string     `json:"id"`
	TmuxSession  string     `json:"tmux_session"`
	TmuxWindow   string     `json:"tmux_window"`
	TaskID       *string    `json:"task_id,omitempty"`
	Status       string     `json:"status"`
	StartedAt    time.Time  `json:"started_at"`
	LastSeen     *time.Time `json:"last_seen,omitempty"`
	WorktreeDir  *string    `json:"worktree_dir,omitempty"`
	Branch       *string    `json:"branch,omitempty"`
	RunnerType   string     `json:"runner_type"`
	RunnerConfig *string    `json:"runner_config,omitempty"`
	Role         string     `json:"role"`
}

// MergeQueueEntry represents an entry in the merge queue.
type MergeQueueEntry struct {
	ID              int64      `json:"id"`
	TaskID          string     `json:"task_id"`
	AgentID         string     `json:"agent_id"`
	Branch          string     `json:"branch"`
	WorktreeDir     string     `json:"worktree_dir"`
	BaseBranch      string     `json:"base_branch"`
	Status          string     `json:"status"`
	CommitSHA       *string    `json:"commit_sha,omitempty"`
	MergeSHA        *string    `json:"merge_sha,omitempty"`
	ConflictFiles   []string   `json:"conflict_files,omitempty"`
	ErrorMsg        *string    `json:"error_msg,omitempty"`
	MergeupAttempts int        `json:"mergeup_attempts"`
	EnqueuedAt      time.Time  `json:"enqueued_at"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

// mergeEntryCols is the canonical SELECT column list for merge_queue rows.
const mergeEntryCols = `id, task_id, agent_id, branch, worktree_dir, base_branch, status,
	       commit_sha, merge_sha, conflict_files, error_msg, mergeup_attempts,
	       enqueued_at, started_at, completed_at`

func scanMergeEntry(row pgx.Row) (*MergeQueueEntry, error) {
	var e MergeQueueEntry
	err := row.Scan(
		&e.ID, &e.TaskID, &e.AgentID, &e.Branch, &e.WorktreeDir, &e.BaseBranch, &e.Status,
		&e.CommitSHA, &e.MergeSHA, &e.ConflictFiles, &e.ErrorMsg, &e.MergeupAttempts,
		&e.EnqueuedAt, &e.StartedAt, &e.CompletedAt,
	)
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// taskColumns is the canonical SELECT column list for tasks.
const taskColumns = `id, title, body, status, priority, claimed_by, claimed_at,
		       done_at, created_at, attempt, max_attempts, project_id, metadata,
		       requires_approval, approved_by, approved_at, rejection_reason,
		       parked_mergeup_heals, origin_channel, origin_chat_id,
		       origin_thread_id, origin_inbox_id::text, owner_agent_id`

// scanTask scans a single task row (must match taskColumns order).
func scanTask(row pgx.Row) (Task, error) {
	var t Task
	err := row.Scan(
		&t.ID, &t.Title, &t.Body, &t.Status, &t.Priority,
		&t.ClaimedBy, &t.ClaimedAt, &t.DoneAt, &t.CreatedAt, &t.Attempt,
		&t.MaxAttempts, &t.ProjectID, &t.Metadata,
		&t.RequiresApproval, &t.ApprovedBy, &t.ApprovedAt, &t.RejectionReason,
		&t.ParkedMergeUpHeals, &t.OriginChannel, &t.OriginChatID,
		&t.OriginThreadID, &t.OriginInboxID, &t.OwnerAgentID,
	)
	return t, err
}

// TreeNode is a task with its children for tree rendering.
type TreeNode struct {
	Task     *Task
	Children []*TreeNode
}

// CreateTask inserts a new task without ADR-0027 origin stamps.
func CreateTask(pool *pgxpool.Pool, id, title, body string, priority int, projectID *string, metadata json.RawMessage, requiresApproval bool) error {
	_, _, err := CreateTaskWithOrigin(pool, id, title, body, priority, projectID, metadata, requiresApproval, nil)
	return err
}

// TaskOrigin holds the ADR-0027 stamps for a task created from a chat ask.
// All fields are optional; CLI/ticket tasks pass nil. InboxID is the intake
// idempotency key when non-NULL (uq_tasks_origin_inbox).
type TaskOrigin struct {
	Channel      string
	ChatID       *int64
	ThreadID     string
	InboxID      *string
	OwnerAgentID string
}

// CreateTaskWithOrigin inserts a task and its origin/owner stamps in one
// statement. Stamping in the insert (instead of a follow-up UPDATE) means an
// invalid UUID or owner FK cannot leave a half-created ready task behind.
//
// A non-NULL Origin.InboxID is an intake idempotency key: if the asking inbox
// row already owns a task, the insert is a no-op and the existing task id is
// returned with created=false. A retry therefore converges on the same task.
func CreateTaskWithOrigin(pool *pgxpool.Pool, id, title, body string, priority int, projectID *string, metadata json.RawMessage, requiresApproval bool, origin *TaskOrigin) (taskID string, created bool, err error) {
	if origin == nil {
		origin = &TaskOrigin{}
	}

	err = pool.QueryRow(context.Background(), `
		INSERT INTO tasks
			(id, title, body, priority, project_id, metadata, requires_approval,
			 origin_channel, origin_chat_id, origin_thread_id, origin_inbox_id,
			 owner_agent_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7,
		        NULLIF($8, ''), $9, NULLIF($10, ''), NULLIF($11, '')::uuid,
		        NULLIF($12, ''))
		ON CONFLICT (origin_inbox_id) WHERE origin_inbox_id IS NOT NULL DO NOTHING
		RETURNING id
	`, id, title, body, priority, projectID, metadata, requiresApproval,
		origin.Channel, origin.ChatID, origin.ThreadID, origin.InboxID,
		origin.OwnerAgentID).Scan(&taskID)
	if err == nil {
		return taskID, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, fmt.Errorf("creating task: %w", err)
	}

	// The origin-inbox unique index fired: this ask already has a task.
	if origin.InboxID == nil || *origin.InboxID == "" {
		return "", false, errors.New("creating task: no row returned")
	}
	if err := pool.QueryRow(context.Background(), `
		SELECT id FROM tasks WHERE origin_inbox_id = NULLIF($1, '')::uuid
	`, *origin.InboxID).Scan(&taskID); err != nil {
		return "", false, fmt.Errorf("looking up task for origin inbox: %w", err)
	}
	return taskID, false, nil
}

// SetTaskOrigin stamps ADR-0027 origin/owner fields on an existing task.
// A missing task is an error: callers must not report a successful stamp for
// a row that does not exist. `maquinista add` now uses CreateTaskWithOrigin
// (atomic insert + stamp); this remains for callers that stamp after insert.
func SetTaskOrigin(pool *pgxpool.Pool, id, channel string, chatID *int64, threadID string, inboxID *string, ownerAgentID string) error {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET origin_channel   = NULLIF($2, ''),
		    origin_chat_id   = $3,
		    origin_thread_id = NULLIF($4, ''),
		    origin_inbox_id  = NULLIF($5, '')::uuid,
		    owner_agent_id   = NULLIF($6, '')
		WHERE id = $1
	`, id, channel, chatID, threadID, inboxID, ownerAgentID)
	if err != nil {
		return fmt.Errorf("setting task origin: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("setting task origin: no task %q", id)
	}
	return nil
}

// SetTaskStatus sets a task's status directly.
func SetTaskStatus(pool *pgxpool.Pool, id, status string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE tasks SET status = $2 WHERE id = $1
	`, id, status)
	if err != nil {
		return fmt.Errorf("setting task status: %w", err)
	}
	return nil
}

// AddDependency creates a dependency edge.
func AddDependency(pool *pgxpool.Pool, taskID, dependsOn string) error {
	_, err := pool.Exec(context.Background(), `
		INSERT INTO task_deps (task_id, depends_on) VALUES ($1, $2)
	`, taskID, dependsOn)
	if err != nil {
		return fmt.Errorf("adding dependency: %w", err)
	}
	return nil
}

// ResolvePartialID finds a single task ID matching the given prefix.
// Returns an error if zero or multiple tasks match.
func ResolvePartialID(pool *pgxpool.Pool, prefix string) (string, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT id FROM tasks WHERE id LIKE $1 || '%' LIMIT 2
	`, prefix)
	if err != nil {
		return "", fmt.Errorf("resolving partial id: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", fmt.Errorf("scanning id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterating ids: %w", err)
	}

	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no task found matching %q", prefix)
	case 1:
		return ids[0], nil
	default:
		return "", fmt.Errorf("ambiguous prefix %q matches multiple tasks", prefix)
	}
}

// GetTask retrieves a task by exact or partial ID.
func GetTask(pool *pgxpool.Pool, id string) (*Task, error) {
	resolvedID, err := ResolvePartialID(pool, id)
	if err != nil {
		return nil, err
	}

	t, err := scanTask(pool.QueryRow(context.Background(),
		`SELECT `+taskColumns+` FROM tasks WHERE id = $1`, resolvedID))
	if err != nil {
		return nil, fmt.Errorf("getting task %s: %w", resolvedID, err)
	}
	return &t, nil
}

// ListTasks returns all tasks, optionally filtered by project.
func ListTasks(pool *pgxpool.Pool, projectID *string) ([]*Task, error) {
	var rows pgx.Rows
	var err error

	if projectID != nil {
		rows, err = pool.Query(context.Background(),
			`SELECT `+taskColumns+` FROM tasks WHERE project_id = $1
			ORDER BY priority DESC, created_at ASC`, *projectID)
	} else {
		rows, err = pool.Query(context.Background(),
			`SELECT `+taskColumns+` FROM tasks
			ORDER BY priority DESC, created_at ASC`)
	}
	if err != nil {
		return nil, fmt.Errorf("listing tasks: %w", err)
	}
	defer rows.Close()

	return scanTasks(rows)
}

// GetTaskWithContext retrieves a task and all its context entries.
func GetTaskWithContext(pool *pgxpool.Pool, id string) (*Task, []*TaskContext, error) {
	task, err := GetTask(pool, id)
	if err != nil {
		return nil, nil, err
	}

	rows, err := pool.Query(context.Background(), `
		SELECT id, task_id, agent_id, kind, content, source_task, created_at
		FROM task_context
		WHERE task_id = $1
		ORDER BY created_at ASC
	`, task.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("getting task context: %w", err)
	}
	defer rows.Close()

	var ctxs []*TaskContext
	for rows.Next() {
		var c TaskContext
		if err := rows.Scan(&c.ID, &c.TaskID, &c.AgentID, &c.Kind, &c.Content, &c.SourceTask, &c.CreatedAt); err != nil {
			return nil, nil, fmt.Errorf("scanning context: %w", err)
		}
		ctxs = append(ctxs, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterating context: %w", err)
	}

	return task, ctxs, nil
}

// AtomicClaim atomically claims one ready task, injects inherited context, and updates the agent.
// Returns nil if no task is available. When projectID is non-nil, only claims from that project.
func AtomicClaim(pool *pgxpool.Pool, agentID string, projectID *string) (*Task, error) {
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning claim tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var proj interface{}
	if projectID != nil {
		proj = *projectID
	}

	t, claimErr := scanTask(tx.QueryRow(ctx, `
		UPDATE tasks
		SET    status     = 'claimed',
		       claimed_by = $1,
		       claimed_at = NOW(),
		       attempt    = attempt + 1
		WHERE  id = (
			SELECT id FROM tasks
			WHERE  status = 'ready'
			  AND  ($2::text IS NULL OR project_id = $2)
			  AND  attempt < max_attempts
			ORDER  BY priority DESC, created_at ASC
			LIMIT  1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING `+taskColumns+`
	`, agentID, proj))
	if claimErr == pgx.ErrNoRows {
		return nil, nil // No task available.
	}
	if claimErr != nil {
		return nil, fmt.Errorf("claiming task: %w", claimErr)
	}

	// Inject inherited context from done dependencies.
	_, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, source_task)
		SELECT $1, $2, 'inherited', tc.content, tc.task_id
		FROM   task_deps td
		JOIN   task_context tc ON tc.task_id = td.depends_on
		                      AND tc.kind IN ('result', 'observation', 'handoff', 'test_failure')
		JOIN   tasks dep       ON dep.id = td.depends_on
		                      AND dep.status = 'done'
		WHERE  td.task_id = $1
	`, t.ID, agentID)
	if err != nil {
		return nil, fmt.Errorf("injecting inherited context: %w", err)
	}

	// Update agent status.
	_, err = tx.Exec(ctx, `
		UPDATE agents
		SET    task_id   = $2,
		       status    = 'working',
		       last_seen = NOW()
		WHERE  id = $1
	`, agentID, t.ID)
	if err != nil {
		return nil, fmt.Errorf("updating agent: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing claim: %w", err)
	}

	return &t, nil
}

// ClaimByID claims a specific task by ID (with partial matching).
// Returns an error if the task is not found, not ready, or has reached max attempts.
func ClaimByID(pool *pgxpool.Pool, taskID, agentID string) (*Task, error) {
	resolvedID, err := ResolvePartialID(pool, taskID)
	if err != nil {
		return nil, err
	}

	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning claim tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Verify task is claimable and claim it.
	t, err := scanTask(tx.QueryRow(ctx, `
		UPDATE tasks
		SET    status     = 'claimed',
		       claimed_by = $1,
		       claimed_at = NOW(),
		       attempt    = attempt + 1
		WHERE  id         = $2
		  AND  status     = 'ready'
		  AND  attempt    < max_attempts
		RETURNING `+taskColumns+`
	`, agentID, resolvedID))
	if err == pgx.ErrNoRows {
		// Determine reason for failure.
		var status string
		var attempt, maxAttempts int
		scanErr := pool.QueryRow(ctx, `SELECT status, attempt, max_attempts FROM tasks WHERE id = $1`, resolvedID).Scan(&status, &attempt, &maxAttempts)
		if scanErr != nil {
			return nil, fmt.Errorf("task %q not found", resolvedID)
		}
		if attempt >= maxAttempts {
			return nil, fmt.Errorf("task %q has reached max attempts (%d/%d)", resolvedID, attempt, maxAttempts)
		}
		return nil, fmt.Errorf("task %q is not ready (status: %s)", resolvedID, status)
	}
	if err != nil {
		return nil, fmt.Errorf("claiming task: %w", err)
	}

	// Inject inherited context from done dependencies.
	_, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, source_task)
		SELECT $1, $2, 'inherited', tc.content, tc.task_id
		FROM   task_deps td
		JOIN   task_context tc ON tc.task_id = td.depends_on
		                      AND tc.kind IN ('result', 'observation', 'handoff', 'test_failure')
		JOIN   tasks dep       ON dep.id = td.depends_on
		                      AND dep.status = 'done'
		WHERE  td.task_id = $1
	`, t.ID, agentID)
	if err != nil {
		return nil, fmt.Errorf("injecting inherited context: %w", err)
	}

	// Update agent status if agent is registered.
	_, err = tx.Exec(ctx, `
		UPDATE agents
		SET    task_id   = $2,
		       status    = 'working',
		       last_seen = NOW()
		WHERE  id = $1
	`, agentID, t.ID)
	if err != nil {
		return nil, fmt.Errorf("updating agent: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing claim: %w", err)
	}

	return &t, nil
}

// MarkDone marks a task as done after tests pass, recording the result summary.
// Pipeline tasks (metadata ticket_issue_id, ADR-0005) branch to 'review'
// instead — the review-dispatch loop (internal/pipeline EX-03) takes over
// from there; the sync loop mirrors 'review' as In Review.
//
// This is THE guarded done transition (ADR-0008): scripts/maquinista-done
// mirrors its SQL in the pane, and the MAQ-303 guest completion channel
// (internal/completion) calls it over the vsock envelope — one guarded code
// path, two transports. ADR-0031 VG-1 adds the dirty-tree veto in front:
// a tracked-dirty worktree returns DoneRefusedError before the transaction
// (the D2 branch-moved/PR-head-match bypass stays a normal done). Keep the
// pane script's probe + refusal + release + retire statements in lockstep
// with this function. The claim guard matches both claimed_by spellings: the
// task scheduler writes '@'+agentID while AGENT_ID env (and every VM
// instance id) is bare.
func MarkDone(pool *pgxpool.Pool, taskID, agentID, summary string) error {
	ctx := context.Background()
	// ADR-0031 VG-1/VG-2: record the shadow verdict, then enforce the D1
	// dirty-tree veto (with the D2 silent-success bypass). A tracked-dirty
	// tree refuses the done verb before the transaction: no result row, no
	// release, no retire. The caller turns the typed refusal into the
	// refused ack/nudge; the agent's round cap/freeze machinery is untouched.
	ShadowDoneCheck(ctx, pool, taskID, agentID)
	refusal, verdict := doneGateForClaim(ctx, pool, taskID, agentID)
	if refusal != nil {
		return refusal
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning done tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// The claim guard fires FIRST: a claim mismatch (task raced out of
	// 'claimed', wrong agent, replay after completion) no-ops the whole
	// transition — no result row, no agent release. The pane script
	// (scripts/maquinista-done) keeps its own mirrored SQL; this function
	// is the guarded code path the completion channel relies on.
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET    status     = CASE
		                      WHEN metadata->>'ticket_issue_id' IS NOT NULL THEN 'review'
		                      ELSE 'done'
		                    END,
		       done_at    = NOW(),
		       claimed_by = NULL,
		       claimed_at = NULL
		WHERE  id         = $1
		AND    claimed_by IN ($2, '@' || $2)
	`, taskID, agentID)
	if err != nil {
		return fmt.Errorf("marking done: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return tx.Commit(ctx) // raced or replayed: nothing owed
	}

	// D2: the tree was dirty but the branch already carried fresh work
	// (commit at/after the episode start, or HEAD == the recorded PR head).
	// The done transition proceeds (pipeline tasks land in 'review', whose
	// dispatch leg syncs the worktree to the PR head); the ledger records
	// the silent success instead of a refusal/nudge.
	if verdict != nil && verdict.Verdict == verification.DoneBypassed {
		if _, err = tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, $2, 'verdict', $3)
		`, taskID, agentID, SilentSuccessNote(*verdict)); err != nil {
			return fmt.Errorf("recording silent success: %w", err)
		}
	}

	if _, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'result', $3)
	`, taskID, agentID, summary); err != nil {
		return fmt.Errorf("recording result: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE agents SET task_id = NULL, status = 'idle', last_seen = NOW()
		WHERE id = $1
	`, agentID)
	if err != nil {
		return fmt.Errorf("releasing agent: %w", err)
	}

	// A resolved task cannot leave another live row behind (a stale
	// implementor/fixer/reviewer from an earlier round). The caller's own row
	// was just detached above; this retires the rest. Pipeline tasks branch to
	// 'review' and still must not carry a stale claimant into the next leg.
	if _, err := RetireTaskAgents(ctx, tx, taskID); err != nil {
		return fmt.Errorf("retiring task agents: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	// ADR-0031 VG-5: the pass/bypass event describes a done transition that
	// actually landed. It is best-effort after the commit, matching the pane
	// script's flipped-CTE placement without letting telemetry abort the done.
	if verdict != nil {
		recordDoneGateEvent(ctx, pool, taskID, agentID, *verdict)
	}
	return nil
}

// TaskExecer is the Exec surface shared by *pgxpool.Pool and pgx.Tx, so a
// terminal task transition can retire its agent rows in the same transaction
// as the flip.
type TaskExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// RetireTaskAgents marks every non-dead agent row bound to a task dead. A
// terminal task has no live workers left: leaving running/stopped/archived
// rows behind makes every later claim guard read a corpse as live. The rows
// themselves stay (historical evidence); only their status changes. The
// tmux_window binding is released too, same as the watchdog retire, so a
// reused window id can never be attributed to this task's dead corpse.
// Idempotent; returns the number of rows retired.
func RetireTaskAgents(ctx context.Context, exec TaskExecer, taskID string) (int64, error) {
	tag, err := exec.Exec(ctx, `
		UPDATE agents SET status='dead', last_seen=NOW(), tmux_window='', instance_ref=''
		WHERE task_id = $1 AND status <> 'dead'
	`, taskID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// RecordFailure records a test failure and resets the task to ready, or marks it failed
// if max attempts reached.
func RecordFailure(pool *pgxpool.Pool, taskID, agentID, output string) error {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning failure tx: %w", err)
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'test_failure', $3)
	`, taskID, agentID, output)
	if err != nil {
		return fmt.Errorf("recording failure: %w", err)
	}

	// Reset to ready if under max attempts.
	_, err = tx.Exec(ctx, `
		UPDATE tasks
		SET    status     = 'ready',
		       claimed_by = NULL,
		       claimed_at = NULL,
		       -- A requeue ends the delegated owner round; leaving the
		       -- stamp would reserve the task for a hand-off that is over.
		       owner_agent_id = NULL
		WHERE  id         = $1
		  AND  claimed_by = $2
		  AND  attempt    < max_attempts
	`, taskID, agentID)
	if err != nil {
		return fmt.Errorf("resetting task: %w", err)
	}

	// Mark failed if at max attempts.
	_, err = tx.Exec(ctx, `
		UPDATE tasks SET status = 'failed'
		WHERE id = $1 AND attempt >= max_attempts
	`, taskID)
	if err != nil {
		return fmt.Errorf("marking failed: %w", err)
	}

	_, err = tx.Exec(ctx, `
		UPDATE agents SET task_id = NULL, status = 'idle', last_seen = NOW()
		WHERE id = $1
	`, agentID)
	if err != nil {
		return fmt.Errorf("releasing agent: %w", err)
	}

	return tx.Commit(ctx)
}

// ReclaimStale resets tasks that have been claimed for longer than the given minutes.
// Returns the number of reclaimed tasks.
func ReclaimStale(pool *pgxpool.Pool, minutes int) (int, error) {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status     = 'ready',
		       claimed_by = NULL,
		       claimed_at = NULL,
		       owner_agent_id = NULL
		WHERE  status     = 'claimed'
		  AND  claimed_at < NOW() - make_interval(mins => $1)
	`, minutes)
	if err != nil {
		return 0, fmt.Errorf("reclaiming stale tasks: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// AddObservation records an observation for a task.
func AddObservation(pool *pgxpool.Pool, taskID, agentID, content string) error {
	_, err := pool.Exec(context.Background(), `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'observation', $3)
	`, taskID, agentID, content)
	if err != nil {
		return fmt.Errorf("adding observation: %w", err)
	}
	return nil
}

// AddHandoff records a handoff note for a task.
func AddHandoff(pool *pgxpool.Pool, taskID, agentID, content string) error {
	_, err := pool.Exec(context.Background(), `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'handoff', $3)
	`, taskID, agentID, content)
	if err != nil {
		return fmt.Errorf("adding handoff: %w", err)
	}
	return nil
}

// GetDependencyTree builds a forest of TreeNodes for tree rendering.
func GetDependencyTree(pool *pgxpool.Pool, projectID *string) ([]*TreeNode, error) {
	tasks, err := ListTasks(pool, projectID)
	if err != nil {
		return nil, err
	}

	// Load all deps.
	rows, err := pool.Query(context.Background(), `SELECT task_id, depends_on FROM task_deps`)
	if err != nil {
		return nil, fmt.Errorf("loading deps: %w", err)
	}
	defer rows.Close()

	// Map of taskID -> list of dependency IDs (parents).
	parents := make(map[string][]string)
	children := make(map[string][]string)
	for rows.Next() {
		var taskID, depID string
		if err := rows.Scan(&taskID, &depID); err != nil {
			return nil, fmt.Errorf("scanning dep: %w", err)
		}
		parents[taskID] = append(parents[taskID], depID)
		children[depID] = append(children[depID], taskID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating deps: %w", err)
	}

	// Build node map.
	nodeMap := make(map[string]*TreeNode)
	for _, t := range tasks {
		nodeMap[t.ID] = &TreeNode{Task: t}
	}

	// Wire children.
	for _, t := range tasks {
		for _, childID := range children[t.ID] {
			if child, ok := nodeMap[childID]; ok {
				nodeMap[t.ID].Children = append(nodeMap[t.ID].Children, child)
			}
		}
	}

	// Roots are tasks with no parents.
	var roots []*TreeNode
	for _, t := range tasks {
		if len(parents[t.ID]) == 0 {
			roots = append(roots, nodeMap[t.ID])
		}
	}

	return roots, nil
}

// SearchContext performs full-text search across task context.
func SearchContext(pool *pgxpool.Pool, query string) ([]*TaskContext, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT tc.id, tc.task_id, tc.agent_id, tc.kind, tc.content, tc.source_task, tc.created_at
		FROM task_context tc
		WHERE to_tsvector('english', tc.content) @@ plainto_tsquery('english', $1)
		ORDER BY ts_rank(to_tsvector('english', tc.content), plainto_tsquery('english', $1)) DESC
	`, query)
	if err != nil {
		return nil, fmt.Errorf("searching context: %w", err)
	}
	defer rows.Close()

	var results []*TaskContext
	for rows.Next() {
		var c TaskContext
		if err := rows.Scan(&c.ID, &c.TaskID, &c.AgentID, &c.Kind, &c.Content, &c.SourceTask, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning search result: %w", err)
		}
		results = append(results, &c)
	}
	return results, rows.Err()
}

// RegisterAgent inserts a new agent record.
func RegisterAgent(pool *pgxpool.Pool, id, tmuxSession, tmuxWindow string, worktreeDir, branch *string, runnerType string, runnerConfig *string, role string) error {
	if runnerType == "" {
		runnerType = "claude"
	}
	if role == "" {
		role = "executor"
	}
	_, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, last_seen, worktree_dir, branch, runner_type, runner_config, role)
		VALUES ($1, $2, $3, NOW(), $4, $5, $6, $7, $8)
	`, id, tmuxSession, tmuxWindow, worktreeDir, branch, runnerType, runnerConfig, role)
	if err != nil {
		return fmt.Errorf("registering agent: %w", err)
	}
	return nil
}

// ListAgents returns all registered agents.
func ListAgents(pool *pgxpool.Pool) ([]*Agent, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT id, tmux_session, tmux_window, task_id, status, started_at, last_seen,
		       worktree_dir, branch, runner_type, runner_config, role
		FROM agents
		ORDER BY started_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("listing agents: %w", err)
	}
	defer rows.Close()

	var agents []*Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.TmuxSession, &a.TmuxWindow, &a.TaskID, &a.Status, &a.StartedAt, &a.LastSeen,
			&a.WorktreeDir, &a.Branch, &a.RunnerType, &a.RunnerConfig, &a.Role); err != nil {
			return nil, fmt.Errorf("scanning agent: %w", err)
		}
		agents = append(agents, &a)
	}
	return agents, rows.Err()
}

// ListAgentsByRole returns all agents with the given role.
func ListAgentsByRole(pool *pgxpool.Pool, role string) ([]*Agent, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT id, tmux_session, tmux_window, task_id, status, started_at, last_seen,
		       worktree_dir, branch, runner_type, runner_config, role
		FROM agents
		WHERE role = $1
		ORDER BY started_at ASC
	`, role)
	if err != nil {
		return nil, fmt.Errorf("listing agents by role: %w", err)
	}
	defer rows.Close()

	var agents []*Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.TmuxSession, &a.TmuxWindow, &a.TaskID, &a.Status, &a.StartedAt, &a.LastSeen,
			&a.WorktreeDir, &a.Branch, &a.RunnerType, &a.RunnerConfig, &a.Role); err != nil {
			return nil, fmt.Errorf("scanning agent: %w", err)
		}
		agents = append(agents, &a)
	}
	return agents, rows.Err()
}

// UpdateAgentStatus updates an agent's status and last_seen.
func UpdateAgentStatus(pool *pgxpool.Pool, id, status string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE agents SET status = $2, last_seen = NOW() WHERE id = $1
	`, id, status)
	if err != nil {
		return fmt.Errorf("updating agent status: %w", err)
	}
	return nil
}

// DeleteAgent removes an agent and releases any claimed task.
func DeleteAgent(pool *pgxpool.Pool, id string) error {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning delete tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Release any claimed task.
	_, err = tx.Exec(ctx, `
		UPDATE tasks
		SET    status     = 'ready',
		       claimed_by = NULL,
		       claimed_at = NULL,
		       owner_agent_id = NULL
		WHERE  claimed_by = $1
		  AND  status     = 'claimed'
	`, id)
	if err != nil {
		return fmt.Errorf("releasing agent tasks: %w", err)
	}

	_, err = tx.Exec(ctx, `DELETE FROM agents WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("deleting agent: %w", err)
	}

	return tx.Commit(ctx)
}

// UpdateTask updates a task's title and body (for roda edit).
func UpdateTask(pool *pgxpool.Pool, id, title, body string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE tasks SET title = $2, body = $3 WHERE id = $1
	`, id, title, body)
	if err != nil {
		return fmt.Errorf("updating task: %w", err)
	}
	return nil
}

// HasUnmetDeps returns true if any of the task's dependencies are not yet done.
func HasUnmetDeps(pool *pgxpool.Pool, taskID string) (bool, error) {
	var count int
	err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*)
		FROM task_deps td
		JOIN tasks t ON t.id = td.depends_on
		WHERE td.task_id = $1 AND t.status != 'done'
	`, taskID).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("checking unmet deps: %w", err)
	}
	return count > 0, nil
}

// GetAgentByTaskID finds the agent currently working on a given task.
func GetAgentByTaskID(pool *pgxpool.Pool, taskID string) (*Agent, error) {
	var a Agent
	err := pool.QueryRow(context.Background(), `
		SELECT id, tmux_session, tmux_window, task_id, status, started_at, last_seen,
		       worktree_dir, branch, runner_type, runner_config, role
		FROM agents WHERE task_id = $1
	`, taskID).Scan(&a.ID, &a.TmuxSession, &a.TmuxWindow, &a.TaskID, &a.Status, &a.StartedAt, &a.LastSeen,
		&a.WorktreeDir, &a.Branch, &a.RunnerType, &a.RunnerConfig, &a.Role)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting agent by task: %w", err)
	}
	return &a, nil
}

// GetAgent retrieves a single agent by ID.
func GetAgent(pool *pgxpool.Pool, id string) (*Agent, error) {
	var a Agent
	err := pool.QueryRow(context.Background(), `
		SELECT id, tmux_session, tmux_window, task_id, status, started_at, last_seen,
		       worktree_dir, branch, runner_type, runner_config, role
		FROM agents WHERE id = $1
	`, id).Scan(&a.ID, &a.TmuxSession, &a.TmuxWindow, &a.TaskID, &a.Status, &a.StartedAt, &a.LastSeen,
		&a.WorktreeDir, &a.Branch, &a.RunnerType, &a.RunnerConfig, &a.Role)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting agent: %w", err)
	}
	return &a, nil
}

// EnqueueMerge adds an entry to the merge queue.
func EnqueueMerge(pool *pgxpool.Pool, taskID, agentID, branch, worktreeDir, baseBranch, commitSHA string) error {
	// ON CONFLICT targets the migration-036 partial unique index — a live
	// (pending/merging) entry for the same task already existing makes the
	// insert a no-op, so the enqueue pass and the approve verb's
	// demand-enqueue are idempotent instead of racing (EX-06).
	_, err := pool.Exec(context.Background(), `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (task_id) WHERE status IN ('pending', 'merging') DO NOTHING
	`, taskID, agentID, branch, worktreeDir, baseBranch, commitSHA)
	if err != nil {
		return fmt.Errorf("enqueuing merge: %w", err)
	}
	return nil
}

// ClaimMergeEntry atomically claims the next pending merge queue entry.
// Returns nil if no entry is available.
func ClaimMergeEntry(pool *pgxpool.Pool) (*MergeQueueEntry, error) {
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning merge claim tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var e MergeQueueEntry
	entry, err := scanMergeEntry(tx.QueryRow(ctx, `
		UPDATE merge_queue
		SET    status     = 'merging',
		       started_at = NOW()
		WHERE  id = (
			SELECT id FROM merge_queue
			WHERE  status = 'pending'
			ORDER  BY enqueued_at ASC
			LIMIT  1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING `+mergeEntryCols))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claiming merge entry: %w", err)
	}
	e = *entry

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing merge claim: %w", err)
	}
	return &e, nil
}

// CompleteMerge marks a merge queue entry as merged.
func CompleteMerge(pool *pgxpool.Pool, id int64, mergeSHA string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE merge_queue
		SET    status       = 'merged',
		       merge_sha    = $2,
		       completed_at = NOW()
		WHERE  id = $1
	`, id, mergeSHA)
	if err != nil {
		return fmt.Errorf("completing merge: %w", err)
	}
	return nil
}

// ConflictMerge marks a merge queue entry as conflicted.
func ConflictMerge(pool *pgxpool.Pool, id int64, conflictFiles []string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE merge_queue
		SET    status         = 'conflict',
		       conflict_files = $2,
		       completed_at   = NOW()
		WHERE  id = $1
	`, id, conflictFiles)
	if err != nil {
		return fmt.Errorf("recording merge conflict: %w", err)
	}
	return nil
}

// FailMerge marks a merge queue entry as failed.
func FailMerge(pool *pgxpool.Pool, id int64, errMsg string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE merge_queue
		SET    status       = 'failed',
		       error_msg    = $2,
		       completed_at = NOW()
		WHERE  id = $1
	`, id, errMsg)
	if err != nil {
		return fmt.Errorf("failing merge: %w", err)
	}
	return nil
}

// ReleaseMergeEntry returns a merge queue entry to 'pending' (clearing the
// claim timestamp), so the processor picks it up again on a later pass.
// Used when CI is still running or a human approval is required. Guarded on
// 'merging': an entry that raced to a terminal state in another arm must not
// be resurrected (EX-06 review follow-up).
func ReleaseMergeEntry(pool *pgxpool.Pool, id int64) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE merge_queue
		SET    status     = 'pending',
		       started_at = NULL
		WHERE  id = $1
		  AND  status = 'merging'
	`, id)
	if err != nil {
		return fmt.Errorf("releasing merge entry: %w", err)
	}
	return nil
}

// RecordGatedSHA stamps a merge-queue entry with the immutable commit the
// quality gate is about to validate (MAQ-352). The entry's branch is a moving
// ref, so commit_sha is the only record of which tree a verdict belongs to:
// written the moment the tip is pinned, before the build/test gate runs, so a
// gate failure or a mid-gate tip move is traceable to an exact SHA instead of
// to "whatever origin/<branch> meant at some point during those minutes".
func RecordGatedSHA(pool *pgxpool.Pool, id int64, sha string) error {
	_, err := pool.Exec(context.Background(), `
		UPDATE merge_queue
		SET    commit_sha = $2
		WHERE  id = $1
	`, id, sha)
	if err != nil {
		return fmt.Errorf("recording gated sha: %w", err)
	}
	return nil
}

// CountMergeFailuresForCommit returns how many terminal merge failures still
// count against one tree (MAQ-353): failures recorded for this task, against
// this exact commit_sha, completed after the human's last approve.
//
// The retry budget belongs to a TREE, not to the task's lifetime. Until
// MAQ-353 both runaway guards — this one in the enqueue pass and the gate
// round cap in parkGateFailure — counted every failure the task had ever
// recorded, so the counters only ever grew: a task parked after three failures
// across three different commits stayed parked forever, and the documented
// escape hatch ("fix and re-push, then approve to retry") could not work,
// because re-approving re-entered the same exhausted counter. Live 12/12: four
// tasks sat in Needs Human with review rounds and merge failures that no new
// verdict, push or approve could reset.
//
// Two events now start a fresh budget, and both are material changes to what is
// being judged: a push (a new commit_sha) and a human approve (approved_at).
// An unchanged tree keeps its spent budget — that is what makes the park mean
// something: three failures against the same commit is a real break, not a
// treadmill.
//
// sha == "" means the tip could not be resolved (failed fetch, deleted branch):
// the caller has no tree to judge, so the count falls back to the unscoped
// failures — the bucket legacy pre-MAQ-352 rows live in, and the only one that
// can still loop (the cooldown is what throttles it).
func CountMergeFailuresForCommit(pool *pgxpool.Pool, taskID, sha string) (int, error) {
	var n int
	err := pool.QueryRow(context.Background(), `
		SELECT count(*)::int
		FROM   merge_queue f
		JOIN   tasks t ON t.id = f.task_id
		WHERE  f.task_id = $1
		  AND  f.status   = 'failed'
		  AND  f.completed_at > COALESCE(t.approved_at, 'epoch'::timestamptz)
		  AND  (f.commit_sha = NULLIF($2, '')
		        OR (NULLIF($2, '') IS NULL AND COALESCE(f.commit_sha, '') = ''))
	`, taskID, sha).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting merge failures for commit: %w", err)
	}
	return n, nil
}

// ReleaseStaleMergeEntries returns merge-queue entries stuck in 'merging'
// with a claim older than the threshold back to 'pending', returning their
// ids. A crashed executor (daemon or approve CLI killed mid-pass) never
// releases or completes its claim, and nothing else would heal it: claims
// are not leased, EnqueueMerge dedups on pending/merging ("vanished after
// enqueue"), and every claimer only picks 'pending'. The threshold must
// exceed the longest legitimate claim hold — one full pass: fetch/rebase +
// CI check + quality gate (10m build + 10m test budgets) — so an in-flight
// pass is never stolen out from under its executor.
func ReleaseStaleMergeEntries(pool *pgxpool.Pool, olderThan time.Duration) ([]int64, error) {
	ctx := context.Background()
	rows, err := pool.Query(ctx, `
		UPDATE merge_queue
		SET    status = 'pending', started_at = NULL
		WHERE  status = 'merging'
		  AND  started_at IS NOT NULL
		  AND  started_at < NOW() - $1::interval
		RETURNING id
	`, olderThan)
	if err != nil {
		return nil, fmt.Errorf("releasing stale merge entries: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("releasing stale merge entries: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("releasing stale merge entries: %w", err)
	}
	return ids, nil
}

// BumpMergeAttempts increments the retry counter of a merge queue entry and
// returns the new count. The gh CI gate uses it to cap red-PR churn (EX-06).
func BumpMergeAttempts(pool *pgxpool.Pool, id int64) (int, error) {
	ctx := context.Background()
	var attempts int
	err := pool.QueryRow(ctx, `
		UPDATE merge_queue
		SET    attempts = attempts + 1
		WHERE  id = $1
		RETURNING attempts
	`, id).Scan(&attempts)
	if err != nil {
		return 0, fmt.Errorf("bumping merge attempts for entry %d: %w", id, err)
	}
	return attempts, nil
}

// BumpMergeUpAttempts increments the failed merge-up counter of a merge
// queue entry and returns the new count. The gh conflict leg uses it to cap
// auto merge-up retries before parking needs-human (MAQ-26). Deliberately a
// separate counter from `attempts`: the CI/merger reclaim budget and the
// merge-up budget must not consume each other's room.
func BumpMergeUpAttempts(pool *pgxpool.Pool, id int64) (int, error) {
	ctx := context.Background()
	var attempts int
	err := pool.QueryRow(ctx, `
		UPDATE merge_queue
		SET    mergeup_attempts = mergeup_attempts + 1
		WHERE  id = $1
		RETURNING mergeup_attempts
	`, id).Scan(&attempts)
	if err != nil {
		return 0, fmt.Errorf("bumping merge-up attempts for entry %d: %w", id, err)
	}
	return attempts, nil
}

// BumpParkedMergeUpAttempts is the MAQ-42 parked-branch variant of
// BumpMergeUpAttempts: same budget column, plus the conflicting file list —
// parked tasks have no rebase probe to name the files, so the merge-up's
// own discovery rides the bump, and COALESCE keeps earlier (richer) lists
// when a later API-path attempt reports none. The entry is terminal, so no
// status guard is needed — the drain/claim paths never touch it.
func BumpParkedMergeUpAttempts(pool *pgxpool.Pool, id int64, files []string) (int, error) {
	ctx := context.Background()
	var attempts int
	err := pool.QueryRow(ctx, `
		UPDATE merge_queue
		SET    mergeup_attempts = mergeup_attempts + 1,
		       conflict_files   = COALESCE($2, conflict_files)
		WHERE  id = $1
		RETURNING mergeup_attempts
	`, id, files).Scan(&attempts)
	if err != nil {
		return 0, fmt.Errorf("bumping parked merge-up attempts for entry %d: %w", id, err)
	}
	return attempts, nil
}

// LatestMergeEntryForTask returns the task's newest merge_queue entry of
// any status (the task's merge ledger head), or nil if it has none.
func LatestMergeEntryForTask(pool *pgxpool.Pool, taskID string) (*MergeQueueEntry, error) {
	entry, err := scanMergeEntry(pool.QueryRow(context.Background(), `
		SELECT `+mergeEntryCols+`
		FROM   merge_queue
		WHERE  task_id = $1
		ORDER  BY id DESC
		LIMIT  1
	`, taskID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading merge ledger for %s: %w", taskID, err)
	}
	return entry, nil
}

// EnsureParkedMergeUpLedger returns the merge_queue entry anchoring a parked
// task's auto merge-up budget (MAQ-42): the task's newest entry — terminal
// rows keep their mergeup_attempts so a gate-parked conflict stays
// exhausted — or, when the park never reached the merge gate (review
// verdicts, watchdog caps: work done, PR open, no queue row ever), a
// terminal 'conflict' row created on the spot so the budget, the branch and
// the conflict-file list live in the same place the gate path keeps them
// (and `maquinista resolve` can read the files). Returns nil when a
// concurrent path inserted a live entry mid-check — the caller skips and
// re-reads next tick.
func EnsureParkedMergeUpLedger(pool *pgxpool.Pool, taskID, branch, worktreeDir, baseBranch string) (*MergeQueueEntry, error) {
	entry, err := LatestMergeEntryForTask(pool, taskID)
	if err != nil {
		return nil, err
	}
	if entry != nil {
		return entry, nil
	}
	entry, err = scanMergeEntry(pool.QueryRow(context.Background(), `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, status, completed_at)
		SELECT $1, 'merger', $2, $3, $4, 'conflict', NOW()
		WHERE  NOT EXISTS (
		       SELECT 1 FROM merge_queue
		       WHERE  task_id = $1 AND status IN ('pending', 'merging'))
		RETURNING `+mergeEntryCols,
		taskID, branch, worktreeDir, baseBranch))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // raced a live entry — not ours to ledger
	}
	if err != nil {
		return nil, fmt.Errorf("creating merge ledger for %s: %w", taskID, err)
	}
	return entry, nil
}

// GetPendingMergeEntryByTask returns the oldest pending merge queue entry for
// a task, or nil if none is queued.
func GetPendingMergeEntryByTask(pool *pgxpool.Pool, taskID string) (*MergeQueueEntry, error) {
	ctx := context.Background()
	entry, err := scanMergeEntry(pool.QueryRow(ctx, `
		SELECT `+mergeEntryCols+`
		FROM   merge_queue
		WHERE  task_id = $1 AND status = 'pending'
		ORDER  BY enqueued_at ASC
		LIMIT  1
	`, taskID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting pending merge entry for %s: %w", taskID, err)
	}
	return entry, nil
}

// ClaimMergeEntryByID claims a specific merge queue entry (status →
// 'merging'), for direct paths like the approve verb that target one task.
// Returns nil if the entry is no longer pending.
func ClaimMergeEntryByID(pool *pgxpool.Pool, id int64) (*MergeQueueEntry, error) {
	ctx := context.Background()
	entry, err := scanMergeEntry(pool.QueryRow(ctx, `
		UPDATE merge_queue
		SET    status = 'merging', started_at = NOW()
		WHERE  id = $1 AND status = 'pending'
		RETURNING `+mergeEntryCols,
		id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("claiming merge entry %d: %w", id, err)
	}
	return entry, nil
}

// ListMergeQueue returns all merge queue entries, ordered by enqueue time.
func ListMergeQueue(pool *pgxpool.Pool) ([]*MergeQueueEntry, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT `+mergeEntryCols+`
		FROM merge_queue
		ORDER BY enqueued_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("listing merge queue: %w", err)
	}
	defer rows.Close()

	var entries []*MergeQueueEntry
	for rows.Next() {
		e, err := scanMergeEntry(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning merge entry: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// AcceptTaskHead is the explicit approve-head decision (MAQ-364): a parked
// task's current branch is accepted, so it moves to ready_to_merge instead
// of ready. The guarded UPDATE is the single-winner transition — a task that
// raced out of pending_approval is a clean no-op.
func AcceptTaskHead(pool *pgxpool.Pool, taskID, approvedBy string) (bool, error) {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status      = 'ready_to_merge',
		       approved_by = $2,
		       approved_at = NOW(),
		       claimed_by  = NULL,
		       claimed_at  = NULL
		WHERE  id     = $1
		  AND  status = 'pending_approval'
	`, taskID, approvedBy)
	if err != nil {
		return false, fmt.Errorf("accepting task head: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// BumpParkedMergeUpHeals increments the per-task counter of successful
// parked-branch rematerializations (MAQ-364) and returns the new value.
func BumpParkedMergeUpHeals(pool *pgxpool.Pool, taskID string) (int, error) {
	var n int
	err := pool.QueryRow(context.Background(), `
		UPDATE tasks
		SET    parked_mergeup_heals = parked_mergeup_heals + 1
		WHERE  id = $1
		RETURNING parked_mergeup_heals
	`, taskID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("bumping parked merge-up heals for %s: %w", taskID, err)
	}
	return n, nil
}

// ApproveTask transitions a task from pending_approval to ready.
//
// Deprecated for the approve verb since MAQ-364: a bare approve now accepts
// the current head (AcceptTaskHead). The pending_approval → ready transition
// remains the explicit "another round" decision and the sanctioned requeue
// path (RequeueTask), so this helper is kept for callers that still mean the
// implementor re-dispatch explicitly.
func ApproveTask(pool *pgxpool.Pool, taskID, approvedBy string) error {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status      = 'ready',
		       approved_by = $2,
		       approved_at = NOW(),
		       owner_agent_id = NULL
		WHERE  id     = $1
		  AND  status = 'pending_approval'
	`, taskID, approvedBy)
	if err != nil {
		return fmt.Errorf("approving task: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %q is not pending_approval", taskID)
	}
	return nil
}

// RejectTask transitions a task from pending_approval to rejected.
func RejectTask(pool *pgxpool.Pool, taskID, reason string) error {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status           = 'rejected',
		       rejection_reason = $2
		WHERE  id     = $1
		  AND  status = 'pending_approval'
	`, taskID, reason)
	if err != nil {
		return fmt.Errorf("rejecting task: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %q is not pending_approval", taskID)
	}
	return nil
}

// RequeueTask transitions a task from pending_approval back to ready — the
// sanctioned manual re-entry after a needs-human park (MAQ-40), replacing
// the one-off shell UPDATE the park used to require. Only pending_approval
// requeues (any other status is an error): approve/reject stay the terminal
// exits. Worktree, branch and metadata are left untouched so the next
// implementor round updates the same PR, and stale claim fields are
// released so the task re-enters at a clean ready node. requeuedBy is
// stamped into the task journal (task_context observation) — the manual-ops
// audit trail naming who requeued; created_at carries the when.
func RequeueTask(pool *pgxpool.Pool, taskID, requeuedBy string) error {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status     = 'ready',
		       claimed_by = NULL,
		       claimed_at = NULL,
		       owner_agent_id = NULL,
		       -- MAQ-339: the spawn-failure ladder is an automated budget; a
		       -- sanctioned human requeue starts over rather than inheriting a
		       -- counter and a backoff window from the parked episode.
		       spawn_failures      = 0,
		       spawn_backoff_until = NULL
		WHERE  id     = $1
		  AND  status = 'pending_approval'
	`, taskID)
	if err != nil {
		return fmt.Errorf("requeueing task: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %q is not pending_approval — requeue only undoes the needs-human park", taskID)
	}
	if err := AddObservation(pool, taskID, requeuedBy,
		"requeued to ready by "+requeuedBy+" — sanctioned pending_approval escape (manual-ops)"); err != nil {
		return fmt.Errorf("journaling requeue: %w", err)
	}
	return nil
}

// RequeueTaskProvisioned is RequeueTask for a claim that was refused before
// any worktree existed (ADR-0016 R-03): it flips pending_approval → ready and
// records the freshly provisioned worktree in the SAME update, so the
// scheduler can never observe the ready+NUL-worktree state that made the old
// "fix the registry and requeue" advice loop (ready → refused claim → park →
// ready). The guard demands worktree_path be NULL (or empty, which the
// scheduler also treats as unspawnable), so it can never overwrite a worktree
// an earlier round produced: a stale or duplicated call affects zero rows and
// says why instead of flipping. note is journaled as the manual-ops audit
// trail (same seam as RequeueTask).
func RequeueTaskProvisioned(pool *pgxpool.Pool, taskID, requeuedBy, worktree, note string) error {
	if worktree == "" {
		return fmt.Errorf("requeueing task %q: empty worktree path", taskID)
	}
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status     = 'ready',
		       worktree_path = $2,
		       claimed_by = NULL,
		       claimed_at = NULL,
		       owner_agent_id = NULL,
		       -- MAQ-339: a sanctioned human requeue starts the spawn ladder over.
		       spawn_failures      = 0,
		       spawn_backoff_until = NULL
		WHERE  id     = $1
		  AND  status = 'pending_approval'
		  AND  (worktree_path IS NULL OR worktree_path = '')
	`, taskID, worktree)
	if err != nil {
		return fmt.Errorf("requeueing task with worktree: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %q did not move: it is either not pending_approval or already has a worktree (plain requeue applies)", taskID)
	}
	if err := AddObservation(pool, taskID, requeuedBy, note); err != nil {
		return fmt.Errorf("journaling requeue: %w", err)
	}
	return nil
}

// ReopenFailedTask is the operator's one-tap exit from the terminal failed
// state (MAQ-445 quick actions). It is guarded on status='failed' so a stale
// card racing a newer transition is a clean no-op. Worktree, branch and PR
// are preserved: the next round continues the same artifact instead of
// starting a duplicate. The attempt budget and spawn-failure ladder are
// reset, exactly like a sanctioned requeue: a reopen gives the task another
// full life, so a task that failed at attempt >= max_attempts is not marked
// failed again on its next test failure.
func ReopenFailedTask(pool *pgxpool.Pool, taskID, reopenedBy, note string) (bool, error) {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status              = 'ready',
		       claimed_by          = NULL,
		       claimed_at          = NULL,
		       owner_agent_id      = NULL,
		       done_at             = NULL,
		       attempt             = 0,
		       spawn_failures      = 0,
		       spawn_backoff_until = NULL,
		       -- A reopen starts a normal life: an old infra classification
		       -- must not make a later ordinary failure look like an infra
		       -- stop (Backlog derivation / one-shot recovery, MAQ-466 r3).
		       metadata            = COALESCE(metadata, '{}'::jsonb)
		                              - 'stop_reason' - 'infra_cause'
		WHERE  id = $1
		  AND  status = 'failed'
	`, taskID)
	if err != nil {
		return false, fmt.Errorf("reopening failed task: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	msg := "reopened failed→ready by " + reopenedBy
	if note != "" {
		msg += " — " + note
	}
	if err := AddObservation(pool, taskID, reopenedBy, msg); err != nil {
		return true, fmt.Errorf("journaling reopen: %w", err)
	}
	return true, nil
}

// UnclaimTask releases a claimed task back to ready.
func UnclaimTask(pool *pgxpool.Pool, taskID string) error {
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status     = 'ready',
		       claimed_by = NULL,
		       claimed_at = NULL,
		       owner_agent_id = NULL
		WHERE  id     = $1
		  AND  status = 'claimed'
	`, taskID)
	if err != nil {
		return fmt.Errorf("unclaiming task: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %q is not claimed", taskID)
	}
	return nil
}

// DraftRelease transitions a single task from draft to ready (respecting deps).
func DraftRelease(pool *pgxpool.Pool, taskID string) error {
	// Check if task has unmet deps — if so, transition to pending instead.
	hasUnmet, err := HasUnmetDeps(pool, taskID)
	if err != nil {
		return err
	}
	targetStatus := "ready"
	if hasUnmet {
		targetStatus = "pending"
	}

	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks SET status = $2, owner_agent_id = NULL WHERE id = $1 AND status = 'draft'
	`, taskID, targetStatus)
	if err != nil {
		return fmt.Errorf("releasing draft task: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("task %q is not in draft status", taskID)
	}
	return nil
}

// DraftReleaseAll transitions all draft tasks in a project.
// Tasks with unmet deps go to pending; tasks with all deps met go to ready.
func DraftReleaseAll(pool *pgxpool.Pool, projectID string) (int, error) {
	// First, move drafts with unmet deps to pending.
	pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status = 'pending', owner_agent_id = NULL
		WHERE  status     = 'draft'
		  AND  project_id = $1
		  AND  id IN (
			SELECT td.task_id
			FROM task_deps td
			JOIN tasks dep ON dep.id = td.depends_on
			WHERE dep.status != 'done'
		  )
	`, projectID)

	// Then, move remaining drafts (no unmet deps) to ready.
	tag, err := pool.Exec(context.Background(), `
		UPDATE tasks
		SET    status = 'ready', owner_agent_id = NULL
		WHERE  status     = 'draft'
		  AND  project_id = $1
	`, projectID)
	if err != nil {
		return 0, fmt.Errorf("releasing draft tasks: %w", err)
	}

	// Count total released (both pending + ready).
	var count int
	pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM tasks
		WHERE project_id = $1 AND status IN ('pending', 'ready')
		  AND created_at > NOW() - INTERVAL '1 minute'
	`, projectID).Scan(&count)

	return int(tag.RowsAffected()), nil
}

// PlannerSession represents a planner session.
type PlannerSession struct {
	ID         string     `json:"id"`
	TopicID    int64      `json:"topic_id"`
	ProjectID  *string    `json:"project_id,omitempty"`
	TmuxWindow *string    `json:"tmux_window,omitempty"`
	Status     string     `json:"status"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	StoppedAt  *time.Time `json:"stopped_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// UpsertPlannerSession creates or updates a planner session.
func UpsertPlannerSession(pool *pgxpool.Pool, topicID int64, projectID, tmuxWindow, status string) error {
	_, err := pool.Exec(context.Background(), `
		INSERT INTO planner_sessions (topic_id, project_id, tmux_window, status, started_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (topic_id) DO UPDATE SET
			tmux_window = $3,
			status      = $4,
			started_at  = NOW(),
			stopped_at  = NULL
	`, topicID, projectID, tmuxWindow, status)
	if err != nil {
		return fmt.Errorf("upserting planner session: %w", err)
	}
	return nil
}

// StopPlannerSession marks a planner session as stopped.
func StopPlannerSession(pool *pgxpool.Pool, topicID int64) error {
	tag, err := pool.Exec(context.Background(), `
		UPDATE planner_sessions
		SET    status     = 'stopped',
		       stopped_at = NOW()
		WHERE  topic_id = $1
		  AND  status   IN ('running', 'crashed')
	`, topicID)
	if err != nil {
		return fmt.Errorf("stopping planner session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("no active planner session for topic %d", topicID)
	}
	return nil
}

// ReopenPlannerSession re-activates a stopped or crashed planner session.
func ReopenPlannerSession(pool *pgxpool.Pool, topicID int64, tmuxWindow string) (*PlannerSession, error) {
	var s PlannerSession
	err := pool.QueryRow(context.Background(), `
		UPDATE planner_sessions
		SET    status      = 'running',
		       tmux_window = $2,
		       started_at  = NOW(),
		       stopped_at  = NULL
		WHERE  topic_id = $1
		  AND  status   IN ('stopped', 'crashed')
		RETURNING id, topic_id, project_id, tmux_window, status, started_at, stopped_at, created_at
	`, topicID, tmuxWindow).Scan(
		&s.ID, &s.TopicID, &s.ProjectID, &s.TmuxWindow, &s.Status,
		&s.StartedAt, &s.StoppedAt, &s.CreatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("no planner session found for topic %d", topicID)
	}
	if err != nil {
		return nil, fmt.Errorf("reopening planner session: %w", err)
	}
	return &s, nil
}

// GetPlannerSession retrieves a planner session by topic ID.
func GetPlannerSession(pool *pgxpool.Pool, topicID int64) (*PlannerSession, error) {
	var s PlannerSession
	err := pool.QueryRow(context.Background(), `
		SELECT id, topic_id, project_id, tmux_window, status, started_at, stopped_at, created_at
		FROM planner_sessions WHERE topic_id = $1
	`, topicID).Scan(
		&s.ID, &s.TopicID, &s.ProjectID, &s.TmuxWindow, &s.Status,
		&s.StartedAt, &s.StoppedAt, &s.CreatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting planner session: %w", err)
	}
	return &s, nil
}

// ListPlannerSessions lists all planner sessions, optionally filtered by project.
func ListPlannerSessions(pool *pgxpool.Pool, projectID *string) ([]*PlannerSession, error) {
	var rows pgx.Rows
	var err error
	if projectID != nil {
		rows, err = pool.Query(context.Background(), `
			SELECT id, topic_id, project_id, tmux_window, status, started_at, stopped_at, created_at
			FROM planner_sessions WHERE project_id = $1
			ORDER BY created_at DESC
		`, *projectID)
	} else {
		rows, err = pool.Query(context.Background(), `
			SELECT id, topic_id, project_id, tmux_window, status, started_at, stopped_at, created_at
			FROM planner_sessions ORDER BY created_at DESC
		`)
	}
	if err != nil {
		return nil, fmt.Errorf("listing planner sessions: %w", err)
	}
	defer rows.Close()

	var sessions []*PlannerSession
	for rows.Next() {
		var s PlannerSession
		if err := rows.Scan(&s.ID, &s.TopicID, &s.ProjectID, &s.TmuxWindow, &s.Status,
			&s.StartedAt, &s.StoppedAt, &s.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning planner session: %w", err)
		}
		sessions = append(sessions, &s)
	}
	return sessions, rows.Err()
}

func scanTasks(rows pgx.Rows) ([]*Task, error) {
	var tasks []*Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(
			&t.ID, &t.Title, &t.Body, &t.Status, &t.Priority,
			&t.ClaimedBy, &t.ClaimedAt, &t.DoneAt, &t.CreatedAt, &t.Attempt,
			&t.MaxAttempts, &t.ProjectID, &t.Metadata,
			&t.RequiresApproval, &t.ApprovedBy, &t.ApprovedAt, &t.RejectionReason,
		); err != nil {
			return nil, fmt.Errorf("scanning task: %w", err)
		}
		tasks = append(tasks, &t)
	}
	return tasks, rows.Err()
}

// BindTopicToAgent creates an observation binding between a Telegram topic and an agent.
func BindTopicToAgent(pool *pgxpool.Pool, topicID int64, agentID, bindingType string) error {
	if bindingType == "" {
		bindingType = "observe"
	}
	_, err := pool.Exec(context.Background(), `
		INSERT INTO topic_agent_bindings (topic_id, agent_id, binding_type)
		VALUES ($1, $2, $3)
		ON CONFLICT (topic_id, agent_id) DO UPDATE SET binding_type = $3
	`, topicID, agentID, bindingType)
	if err != nil {
		return fmt.Errorf("binding topic %d to agent %s: %w", topicID, agentID, err)
	}
	return nil
}

// UnbindTopicFromAgent removes the observation binding.
func UnbindTopicFromAgent(pool *pgxpool.Pool, topicID int64, agentID string) error {
	_, err := pool.Exec(context.Background(), `
		DELETE FROM topic_agent_bindings WHERE topic_id = $1 AND agent_id = $2
	`, topicID, agentID)
	if err != nil {
		return fmt.Errorf("unbinding topic %d from agent %s: %w", topicID, agentID, err)
	}
	return nil
}

// TopicAgentBinding represents a binding between a topic and an agent.
type TopicAgentBinding struct {
	TopicID     int64     `json:"topic_id"`
	AgentID     string    `json:"agent_id"`
	BindingType string    `json:"binding_type"`
	CreatedAt   time.Time `json:"created_at"`
}

// GetAgentsForTopic returns all agents observed by a topic.
func GetAgentsForTopic(pool *pgxpool.Pool, topicID int64) ([]TopicAgentBinding, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT topic_id, agent_id, binding_type, created_at
		FROM topic_agent_bindings WHERE topic_id = $1
		ORDER BY created_at ASC
	`, topicID)
	if err != nil {
		return nil, fmt.Errorf("getting agents for topic %d: %w", topicID, err)
	}
	defer rows.Close()

	var bindings []TopicAgentBinding
	for rows.Next() {
		var b TopicAgentBinding
		if err := rows.Scan(&b.TopicID, &b.AgentID, &b.BindingType, &b.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning binding: %w", err)
		}
		bindings = append(bindings, b)
	}
	return bindings, rows.Err()
}

// GetTopicsForAgent returns all topics observing an agent.
func GetTopicsForAgent(pool *pgxpool.Pool, agentID string) ([]TopicAgentBinding, error) {
	rows, err := pool.Query(context.Background(), `
		SELECT topic_id, agent_id, binding_type, created_at
		FROM topic_agent_bindings WHERE agent_id = $1
		ORDER BY created_at ASC
	`, agentID)
	if err != nil {
		return nil, fmt.Errorf("getting topics for agent %s: %w", agentID, err)
	}
	defer rows.Close()

	var bindings []TopicAgentBinding
	for rows.Next() {
		var b TopicAgentBinding
		if err := rows.Scan(&b.TopicID, &b.AgentID, &b.BindingType, &b.CreatedAt); err != nil {
			return nil, fmt.Errorf("scanning binding: %w", err)
		}
		bindings = append(bindings, b)
	}
	return bindings, rows.Err()
}
