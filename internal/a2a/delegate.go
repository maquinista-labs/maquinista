package a2a

// Typed task delegation for the coordinator fleet router (ADR-0027).
//
// A coordinator turns an ask into exactly one task, then dispatches that task
// to a specialist over A2A. DelegateTask is that second half: it validates the
// sender's allow_delegation gate, makes the target the task's durable owner,
// and sends a message whose text carries the task id. Progress comes back to
// the origin thread through pipeline.RunOriginProjector; this package only
// owns the hand-off.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrTaskNotFound is returned when a delegation names an unknown task.
var ErrTaskNotFound = errors.New("a2a: task not found")

// ErrTaskOwned is returned when the task already has a different durable
// owner. Reassignment is an explicit task operation, never a side effect of
// a delegation retry.
var ErrTaskOwned = errors.New("a2a: task already has a different owner")

// ErrTaskTerminal is returned when a delegation names a task whose lifecycle
// is already over. Reopening is an explicit task/operator transition, never a
// side effect of a hand-off.
var ErrTaskTerminal = errors.New("a2a: task is in a terminal status")

// ErrTaskNotReady is returned when a delegation names a task that is not a
// fresh, unclaimed ready row. Delegation owns the hand-off; racing a claim or
// re-dispatching a task already in flight is refused instead of silently
// double-dispatching it.
var ErrTaskNotReady = errors.New("a2a: task is not ready for delegation")

// DelegationRequest is one coordinator -> specialist hand-off.
type DelegationRequest struct {
	From          string
	To            string
	TaskID        string
	Instruction   string
	ExternalMsgID string
}

// Delegation is the durable result of a hand-off.
type Delegation struct {
	TaskID         string
	AgentID        string
	ConversationID uuid.UUID
	InboxID        uuid.UUID
}

// DelegateTask dispatches an existing task to a specialist over A2A.
//
// It requires the sender's soul to have allow_delegation=true (the coordinator
// template does). Only a fresh, unclaimed ready task can be delegated. An
// unowned task becomes owned by the target; a task already owned by a different
// agent is refused so two specialists cannot silently contend for one ask.
// Terminal tasks are refused instead of being reopened through this side
// channel. The A2A text always carries the task id, and a task_context row
// records the hand-off for the task's audit trail.
//
// Ownership and delivery are one transaction: the owner stamp lands only after
// the inbox row exists, so a failed send can never leave a task reserved for an
// agent that never received the hand-off. A task the coordinator pre-stamped
// with `--owner-agent` has that stamp released when the first send fails and no
// prior delivery exists. The task row is locked FOR UPDATE, which serializes
// concurrent delegations; the loser re-reads the committed owner and returns
// ErrTaskOwned.
func DelegateTask(ctx context.Context, pool *pgxpool.Pool, req DelegationRequest) (*Delegation, error) {
	if pool == nil {
		return nil, errors.New("a2a: nil pool")
	}
	req.From = strings.TrimSpace(req.From)
	req.To = strings.TrimSpace(req.To)
	req.TaskID = strings.TrimSpace(req.TaskID)
	if req.From == "" || req.To == "" || req.TaskID == "" {
		return nil, errors.New("a2a: from, to, and task_id are required")
	}

	// Canonicalize both endpoints: a handle must key the gate, conversation,
	// self-send refusal, audit row, and loop guard exactly like the id relay
	// writes. Leaving `from` raw split conversation/guard history by spelling.
	from, err := resolveAgentToken(ctx, pool, req.From)
	if err != nil {
		return nil, fmt.Errorf("resolve sender: %w", err)
	}
	if from == "" {
		from = req.From
	}
	canonical, err := resolveAgentToken(ctx, pool, req.To)
	if err != nil {
		return nil, fmt.Errorf("resolve target: %w", err)
	}
	if canonical == "" {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAgent, req.To)
	}
	if canonical == from {
		return nil, errors.New("a2a: refusing to delegate a task to self")
	}

	allowed, _, err := delegationGate(ctx, pool, from)
	if err != nil {
		return nil, fmt.Errorf("delegation gate: %w", err)
	}
	if !allowed {
		return nil, ErrDelegationDenied
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var title, body, status, owner, claimedBy, prState, originChannel, originThread string
	var originChat *int64
	err = tx.QueryRow(ctx, `
		SELECT title, body, status, COALESCE(owner_agent_id, ''),
		       COALESCE(claimed_by, ''), COALESCE(pr_state, ''),
		       COALESCE(origin_channel, ''), origin_chat_id,
		       COALESCE(origin_thread_id, '')
		FROM tasks WHERE id = $1
		FOR UPDATE
	`, req.TaskID).Scan(&title, &body, &status, &owner, &claimedBy, &prState,
		&originChannel, &originChat, &originThread)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", ErrTaskNotFound, req.TaskID)
	}
	if err != nil {
		return nil, fmt.Errorf("read task: %w", err)
	}
	if isTerminalTaskStatus(status, prState) {
		return nil, fmt.Errorf("%w: %s is %s", ErrTaskTerminal, req.TaskID, status)
	}
	if !strings.EqualFold(strings.TrimSpace(status), "ready") || claimedBy != "" {
		return nil, fmt.Errorf("%w: %s is %s (claimed_by %q)", ErrTaskNotReady, req.TaskID, status, claimedBy)
	}
	if owner != "" && owner != canonical {
		return nil, fmt.Errorf("%w: %s is owned by %s", ErrTaskOwned, req.TaskID, owner)
	}

	instruction := strings.TrimSpace(req.Instruction)
	if instruction == "" {
		instruction = strings.TrimSpace(body)
	}
	if instruction == "" {
		instruction = "Work the task to completion and report back with the task id."
	}
	origin := originChannel
	if originChat != nil {
		origin = fmt.Sprintf("%s chat=%d", origin, *originChat)
	}
	if originThread != "" {
		origin = fmt.Sprintf("%s thread=%s", origin, originThread)
	}
	if strings.TrimSpace(origin) == "" {
		origin = "task"
	}

	text := fmt.Sprintf(
		"[delegated task %s] %s\n\nOwner: %s\nStatus: %s\nOrigin: %s\n\n%s\n\nInspect the task with: maquinista show %s",
		req.TaskID, title, canonical, status, origin, instruction, req.TaskID,
	)
	msgID := strings.TrimSpace(req.ExternalMsgID)
	if msgID == "" {
		// A retry of the same task -> specialist hand-off is idempotent.
		msgID = "delegate:" + req.TaskID + ":" + canonical
	}
	sent, tripped, err := sendToAgentTx(ctx, tx, from, canonical, text, msgID)
	if err != nil {
		// The delivery insert did not land. Roll the tx back first so the
		// task row lock is released before the cleanup write; then release a
		// task pre-stamped by `tasks create --owner-agent` when no earlier
		// delivery for this key exists (the scheduler must be able to reach
		// a hand-off that never happened).
		_ = tx.Rollback(ctx)
		if rerr := releaseOwnerIfNoDelivery(ctx, pool, req.TaskID, owner, msgID, canonical); rerr != nil {
			return nil, fmt.Errorf("%w (release pre-set owner: %v)", err, rerr)
		}
		return nil, err
	}
	if tripped {
		// Keep the loop-guard system event so the blocked hand-off is visible
		// in the dashboard timeline exactly when it strands the task. Commit
		// it, then release a pre-existing owner if this attempt never
		// delivered; an unowned task is not stamped until after the send.
		if cerr := tx.Commit(ctx); cerr != nil {
			return nil, fmt.Errorf("commit loop guard: %w", cerr)
		}
		if rerr := releaseOwnerIfNoDelivery(ctx, pool, req.TaskID, owner, msgID, canonical); rerr != nil {
			return nil, fmt.Errorf("%w: %s -> %s consecutive cap reached (release pre-set owner: %v)",
				ErrLoopGuardTripped, from, canonical, rerr)
		}
		return nil, fmt.Errorf("%w: %s -> %s consecutive cap reached",
			ErrLoopGuardTripped, from, canonical)
	}

	// The delivery has landed. Only now stamp ownership: a failed send can
	// never leave a reserved task behind, and an already-owned row keeps its
	// owner (the pre-delegation create path).
	if owner == "" {
		var claimedOwner string
		err = tx.QueryRow(ctx, `
			UPDATE tasks SET owner_agent_id = $2
			WHERE id = $1 AND (owner_agent_id IS NULL OR owner_agent_id = '')
			RETURNING owner_agent_id
		`, req.TaskID, canonical).Scan(&claimedOwner)
		if errors.Is(err, pgx.ErrNoRows) {
			// The row lock should make this unreachable, but a write from an
			// older/foreign path must still lose cleanly rather than claim.
			var current string
			if qerr := tx.QueryRow(ctx,
				`SELECT COALESCE(owner_agent_id, '') FROM tasks WHERE id = $1`,
				req.TaskID).Scan(&current); qerr != nil {
				return nil, fmt.Errorf("re-read task owner: %w", qerr)
			}
			if current != canonical {
				return nil, fmt.Errorf("%w: %s is owned by %s", ErrTaskOwned, req.TaskID, current)
			}
		} else if err != nil {
			return nil, fmt.Errorf("stamp task owner: %w", err)
		}
	}

	// Record the actual delivery key on the task. The default key is derivable
	// from task id + owner, but a caller-supplied --external-msg-id is not:
	// without this stamp the liveness belt would look up the derived key, find
	// nothing, and misreport a real hand-off as "never recorded".
	if _, err := tx.Exec(ctx, `
		UPDATE tasks
		SET metadata = COALESCE(metadata, '{}'::jsonb) ||
		               jsonb_build_object('delegation_msg_id', $2::text)
		WHERE id = $1
	`, req.TaskID, msgID); err != nil {
		_ = tx.Rollback(ctx)
		if rerr := releaseOwnerIfNoDelivery(ctx, pool, req.TaskID, owner, msgID, canonical); rerr != nil {
			return nil, fmt.Errorf("record delegation key: %w (release pre-set owner: %v)", err, rerr)
		}
		return nil, fmt.Errorf("record delegation key: %w", err)
	}

	note := fmt.Sprintf("delegated to %s over A2A (conversation %s, inbox %s)",
		canonical, sent.ConversationID, sent.InboxID)
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, $2, 'delegation', $3
		WHERE NOT EXISTS (
		    SELECT 1 FROM task_context
		    WHERE task_id = $1 AND kind = 'delegation' AND content = $3
		)
	`, req.TaskID, from, note); err != nil {
		_ = tx.Rollback(ctx)
		if rerr := releaseOwnerIfNoDelivery(ctx, pool, req.TaskID, owner, msgID, canonical); rerr != nil {
			return nil, fmt.Errorf("record delegation audit: %w (release pre-set owner: %v)", err, rerr)
		}
		return nil, fmt.Errorf("record delegation audit: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		_ = tx.Rollback(ctx)
		if rerr := releaseOwnerIfNoDelivery(ctx, pool, req.TaskID, owner, msgID, canonical); rerr != nil {
			return nil, fmt.Errorf("commit delegation: %w (release pre-set owner: %v)", err, rerr)
		}
		return nil, fmt.Errorf("commit delegation: %w", err)
	}
	return &Delegation{
		TaskID:         req.TaskID,
		AgentID:        canonical,
		ConversationID: sent.ConversationID,
		InboxID:        sent.InboxID,
	}, nil
}

// releaseOwnerIfNoDelivery releases a pre-existing owner after a failed
// hand-off, but only when the task has no earlier committed delegation and no
// A2A delivery with this idempotency key targeted this agent. A create-time
// `--owner-agent` stamp whose first send never landed (or whose key collided
// with another target's delivery) must be released so the scheduler can
// recover it instead of silently skipping a reserved task forever.
func releaseOwnerIfNoDelivery(ctx context.Context, pool *pgxpool.Pool, taskID, owner, msgID, target string) error {
	if owner == "" {
		return nil
	}

	// A committed delegation stamps its idempotency key on the task. If that
	// key differs from the failing attempt, the task already has a real
	// hand-off: releasing the owner would let the scheduler steal work that a
	// specialist may still be doing. Only a task whose first hand-off never
	// landed (no recorded key) or whose recorded key is this same failed
	// attempt may be released.
	var recordedKey string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(metadata->>'delegation_msg_id', '')
		FROM tasks WHERE id = $1
	`, taskID).Scan(&recordedKey); err != nil {
		return err
	}
	if recordedKey != "" && recordedKey != msgID {
		return nil
	}

	var delivered bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM agent_inbox
			WHERE origin_channel = 'a2a' AND external_msg_id = $1 AND agent_id = $2
		)
	`, msgID, target).Scan(&delivered); err != nil {
		return err
	}
	if delivered {
		return nil
	}

	// Re-check the recorded key in the UPDATE so a concurrent delegation that
	// commits while this cleanup waits on the row lock keeps its owner.
	_, err := pool.Exec(ctx, `
		UPDATE tasks SET owner_agent_id = NULL
		WHERE id = $1 AND owner_agent_id = $2
		  AND COALESCE(metadata->>'delegation_msg_id', '') = $3
	`, taskID, owner, recordedKey)
	return err
}

// isTerminalTaskStatus reports whether a task is past the point where a
// delegation may reopen it. pr_state is checked too because a merged or
// closed PR is terminal even if a caller has not flipped the task status yet.
func isTerminalTaskStatus(status, prState string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "failed", "cancelled", "canceled", "closed", "merged", "archived":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(prState)) {
	case "merged", "closed":
		return true
	}
	return false
}
