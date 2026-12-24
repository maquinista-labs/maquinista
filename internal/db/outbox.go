package db

// Task outbox (MAQ-320): the work-plane outbox. A state transition and the
// side effect it owes (e.g. open a PR for a task landing in 'ready_to_merge')
// become atomic by enqueueing a durable intent in the SAME transaction; a
// drainer (pipeline.RunOutboxDrain) executes the obligations at-least-once,
// idempotently. See arch/outbox.md for the family pattern.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OutboxIntent is one row of task_outbox: a durable obligation of kind
// (e.g. 'open_pr') owed by a task. ClaimedAt/DoneAt are NULL while the
// intent is pending.
type OutboxIntent struct {
	ID        int64      `json:"id"`
	TaskID    string     `json:"task_id"`
	Kind      string     `json:"kind"`
	Status    string     `json:"status"`
	Attempts  int        `json:"attempts"`
	Payload   []byte     `json:"payload,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	ClaimedAt *time.Time `json:"claimed_at,omitempty"`
	DoneAt    *time.Time `json:"done_at,omitempty"`
}

// EnqueueOutboxIntent inserts a pending intent of kind for taskID inside the
// caller's transaction (the transition tx — OUT-01). Duplicate live intents
// are rejected by the partial unique index uq_task_outbox_live (OUT-02):
// ON CONFLICT DO NOTHING makes the enqueue idempotent.
func EnqueueOutboxIntent(ctx context.Context, tx pgx.Tx, taskID, kind string) error {
	return EnqueueOutboxIntentPayload(ctx, tx, taskID, kind, nil)
}

// EnqueueOutboxIntentPayload is EnqueueOutboxIntent with an optional JSONB
// payload (the guest completion channel stores the envelope's pr_create
// title/body there; the drainer branch reads them). Same idempotency:
// ON CONFLICT DO NOTHING against uq_task_outbox_live.
func EnqueueOutboxIntentPayload(ctx context.Context, tx pgx.Tx, taskID, kind string, payload []byte) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO task_outbox (task_id, kind, payload)
		VALUES ($1, $2, $3)
		ON CONFLICT (task_id, kind) WHERE status IN ('pending', 'running')
		DO NOTHING`, taskID, kind, nullIfEmpty(payload))
	return err
}

// nullIfEmpty maps an empty payload to SQL NULL (payload stays a NULLable
// column; the pre-MAQ-303 rows and intents carry no payload).
func nullIfEmpty(payload []byte) []byte {
	if len(payload) == 0 {
		return nil
	}
	return payload
}

// GuestPROptions is the task_outbox payload for guest_open_pr intents
// (MAQ-303): the completion envelope's optional pr_create title/body.
// Empty fields fall back to the drainer's defaults (task title, standard
// body) — same shape as the pipeline's own open_pr intents. Marshal side:
// internal/completion; parse side: the drainer branch — one shape, one home
// (this file owns the outbox row contracts).
type GuestPROptions struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

// ParseGuestPROptions decodes an intent payload. Nil/garbled payloads yield
// the zero value (defaults apply) — a payload is advisory, never a reason
// to fail the obligation.
func ParseGuestPROptions(payload []byte) GuestPROptions {
	var o GuestPROptions
	if len(payload) == 0 {
		return o
	}
	_ = json.Unmarshal(payload, &o)
	return o
}

// ClaimOutboxIntents claims up to limit intents with FOR UPDATE SKIP LOCKED,
// oldest first, at most ONE live intent per task (per-task single-flight,
// OUT-04): the DISTINCT ON (task_id) arm picks the oldest intent of each
// task, so two drainers never execute two intents of the same task at once.
// The row locks are taken by the outer plain SELECT over the CTE, because
// PostgreSQL forbids FOR UPDATE together with DISTINCT. Stale claims
// ('running' rows older than the 10-minute stale window) are reclaimable —
// a daemon restart mid-execution self-heals.
func ClaimOutboxIntents(ctx context.Context, pool *pgxpool.Pool, limit int) ([]OutboxIntent, error) {
	rows, err := pool.Query(ctx, `
		WITH candidates AS (
			SELECT DISTINCT ON (task_id) id, created_at
			FROM task_outbox
			WHERE (status = 'pending'
			   OR (status = 'running' AND claimed_at < now() - interval '10 minutes'))
			  -- single-flight is PER TASK even across claims: a task whose
			  -- intent is currently running (fresh claim) yields nothing
			  -- until that claim completes or goes stale.
			  AND task_id NOT IN (SELECT task_id FROM task_outbox
			                      WHERE status = 'running'
			                        AND claimed_at >= now() - interval '10 minutes')
			ORDER BY task_id, created_at, id
		),
		locked AS (
			SELECT id FROM candidates
			ORDER BY created_at, id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE task_outbox o
		SET status = 'running', claimed_at = now()
		FROM locked
		WHERE o.id = locked.id
		RETURNING o.id, o.task_id, o.kind, o.status, o.attempts,
		          COALESCE(o.payload, '{}'::jsonb),
		          o.created_at, o.claimed_at, o.done_at`, limit)
	if err != nil {
		return nil, fmt.Errorf("claim outbox intents: %w", err)
	}
	defer rows.Close()

	var out []OutboxIntent
	for rows.Next() {
		var it OutboxIntent
		if err := rows.Scan(&it.ID, &it.TaskID, &it.Kind, &it.Status, &it.Attempts,
			&it.Payload, &it.CreatedAt, &it.ClaimedAt, &it.DoneAt); err != nil {
			return nil, fmt.Errorf("scan outbox intent: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// UPDATE ... RETURNING does not guarantee output order — sort oldest
	// first (ties broken by id) so claim order is deterministic.
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// OutboxExecer is the Exec surface shared by *pgxpool.Pool and pgx.Tx. The
// completion must be able to ride the caller's transaction (e.g. the
// re-dispatch task flip) so the task write and the intent terminalisation
// commit atomically.
type OutboxExecer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// CompleteOutboxIntent marks a claimed intent done (terminal). Guarded on
// the claim (id + task_id + status='running') so a raced re-claim writes
// nothing. Pass a *pgxpool.Pool for the standalone completion, or the open
// pgx.Tx when the completion belongs to the caller's transaction.
func CompleteOutboxIntent(ctx context.Context, exec OutboxExecer, id int64, taskID string) error {
	_, err := exec.Exec(ctx, `
		UPDATE task_outbox
		SET status = 'done', done_at = now()
		WHERE id = $1 AND task_id = $2 AND status = 'running'`, id, taskID)
	return err
}

// FailOutboxIntent re-parks a claimed intent as pending with attempts+1 —
// the drainer's retry leg (OUT-07). Returns the new attempt count; 0 when
// the row raced out of 'running' (already completed or re-claimed).
func FailOutboxIntent(ctx context.Context, pool *pgxpool.Pool, id int64, taskID string) (int, error) {
	var attempts int
	err := pool.QueryRow(ctx, `
		UPDATE task_outbox
		SET attempts = attempts + 1, status = 'pending', claimed_at = NULL
		WHERE id = $1 AND task_id = $2 AND status = 'running'
		RETURNING attempts`, id, taskID).Scan(&attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil // raced out of 'running' — nothing to fail
	}
	if err != nil {
		return 0, fmt.Errorf("fail outbox intent: %w", err)
	}
	return attempts, nil
}

// ReadyToMergeWithoutIntent is the invariant probe (OUT invariant / T6):
// every 'ready_to_merge' task must carry an open_pr intent row. A non-empty
// result means legacy ghost rows (pre-migration backlog) or a broken
// producer — the drainer's stale-guard treats them as orphan obligations.
func ReadyToMergeWithoutIntent(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT t.id
		FROM tasks t
		WHERE t.status = 'ready_to_merge'
		  AND NOT EXISTS (
			SELECT 1 FROM task_outbox o
			WHERE o.task_id = t.id AND o.kind = 'open_pr'
		  )
		ORDER BY t.id`)
	if err != nil {
		return nil, fmt.Errorf("ready_to_merge without intent: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan orphan task id: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

var prURLNumberRe = regexp.MustCompile(`/pull/(-?\d+)(?:[/?#].*)?$`)

// ValidatePRURLNumber rejects the poisoned-PR shape (MAQ-485): a URL that
// names a pull request whose number is not positive (e.g. /pull/0). URLs
// without a /pull/<n> path segment are left untouched for backward
// compatibility with callers that record non-GitHub links; the guest and
// open-PR paths have their own stricter URL parsing. A trailing path,
// query, or fragment (e.g. /pull/0/files, /pull/0?x=1) is still checked.
func ValidatePRURLNumber(url string) error {
	m := prURLNumberRe.FindStringSubmatch(url)
	if m == nil {
		return nil
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return fmt.Errorf("invalid PR URL %q: %w", url, err)
	}
	if n <= 0 {
		return fmt.Errorf("invalid PR URL %q: PR number must be positive", url)
	}
	return nil
}

// RecordGuestPRURL records a PR url on a task WITHOUT touching its status
// (MAQ-303 guest completion channel). Unlike SetPRUrl/recordPRURL — whose
// review flip assumes the completion transition already happened — a guest
// pr_create (or a done envelope carrying a pr) must not complete a task the
// requesting agent still holds: flipping 'claimed'→'review' with a live
// claim would let the review-dispatch pass mint a reviewer against a
// working implementor. The guard records the url exactly once (never
// overwrites an existing pr_url — a task has one PR); the caller notifies
// through its own seam when fired=true.
//
// Returns fired=true when the url was written, false when a url was already
// recorded (idempotent re-delivery) or the task is gone.
func RecordGuestPRURL(ctx context.Context, pool *pgxpool.Pool, taskID, url string) (bool, error) {
	if err := ValidatePRURLNumber(url); err != nil {
		return false, fmt.Errorf("record guest pr url: %w", err)
	}
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    pr_url   = $2,
		       pr_state = 'open'
		WHERE  id = $1
		  AND  COALESCE(pr_url, '') = ''
	`, taskID, url)
	if err != nil {
		return false, fmt.Errorf("record guest pr url: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
