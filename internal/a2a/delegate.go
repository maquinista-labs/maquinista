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
// template does). An unowned task becomes owned by the target; a task already
// owned by a different agent is refused so two specialists cannot silently
// contend for one ask. Terminal tasks are refused instead of being reopened
// through this side channel. The A2A text always carries the task id, and a
// task_context row records the hand-off for the task's audit trail.
//
// Ownership, delivery, and audit are one transaction: a failed send (loop
// guard, insert, commit) rolls the owner claim back, so a task can never be
// stamped as owned by an agent that never received the hand-off. The task row
// is locked FOR UPDATE, which serializes concurrent delegations; the loser
// re-reads the committed owner and returns ErrTaskOwned.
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

	canonical, err := resolveAgentToken(ctx, pool, req.To)
	if err != nil {
		return nil, fmt.Errorf("resolve target: %w", err)
	}
	if canonical == "" {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAgent, req.To)
	}
	if canonical == req.From {
		return nil, errors.New("a2a: refusing to delegate a task to self")
	}

	allowed, _, err := delegationGate(ctx, pool, req.From)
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

	var title, body, status, owner, prState, originChannel, originThread string
	var originChat *int64
	err = tx.QueryRow(ctx, `
		SELECT title, body, status, COALESCE(owner_agent_id, ''),
		       COALESCE(pr_state, ''),
		       COALESCE(origin_channel, ''), origin_chat_id,
		       COALESCE(origin_thread_id, '')
		FROM tasks WHERE id = $1
		FOR UPDATE
	`, req.TaskID).Scan(&title, &body, &status, &owner, &prState,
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
	if owner != "" && owner != canonical {
		return nil, fmt.Errorf("%w: %s is owned by %s", ErrTaskOwned, req.TaskID, owner)
	}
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
	sent, tripped, err := sendToAgentTx(ctx, tx, req.From, canonical, text, msgID)
	if err != nil {
		return nil, err
	}
	if tripped {
		// Returning here rolls the owner stamp back with the delivery. The
		// loop-guard system event is rolled back too: there is no hand-off
		// to keep visible, and the task remains exactly as it was.
		return nil, fmt.Errorf("%w: %s -> %s consecutive cap reached",
			ErrLoopGuardTripped, req.From, canonical)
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
	`, req.TaskID, req.From, note); err != nil {
		return nil, fmt.Errorf("record delegation audit: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit delegation: %w", err)
	}
	return &Delegation{
		TaskID:         req.TaskID,
		AgentID:        canonical,
		ConversationID: sent.ConversationID,
		InboxID:        sent.InboxID,
	}, nil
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
