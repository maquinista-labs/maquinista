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
// contend for one ask. The A2A text always carries the task id, and a
// task_context row records the hand-off for the task's audit trail.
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

	var title, body, status, owner, originChannel, originThread string
	var originChat *int64
	err = pool.QueryRow(ctx, `
		SELECT title, body, status, COALESCE(owner_agent_id, ''),
		       COALESCE(origin_channel, ''), origin_chat_id,
		       COALESCE(origin_thread_id, '')
		FROM tasks WHERE id = $1
	`, req.TaskID).Scan(&title, &body, &status, &owner,
		&originChannel, &originChat, &originThread)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", ErrTaskNotFound, req.TaskID)
	}
	if err != nil {
		return nil, fmt.Errorf("read task: %w", err)
	}
	if owner != "" && owner != canonical {
		return nil, fmt.Errorf("%w: %s is owned by %s", ErrTaskOwned, req.TaskID, owner)
	}
	if owner == "" {
		if _, err := pool.Exec(ctx, `
			UPDATE tasks SET owner_agent_id = $2
			WHERE id = $1 AND (owner_agent_id IS NULL OR owner_agent_id = '')
		`, req.TaskID, canonical); err != nil {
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
	sent, err := SendToAgent(ctx, pool, req.From, canonical, text, msgID)
	if err != nil {
		return nil, err
	}

	note := fmt.Sprintf("delegated to %s over A2A (conversation %s, inbox %s)",
		canonical, sent.ConversationID, sent.InboxID)
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, $2, 'delegation', $3
		WHERE NOT EXISTS (
		    SELECT 1 FROM task_context
		    WHERE task_id = $1 AND kind = 'delegation' AND content = $3
		)
	`, req.TaskID, req.From, note); err != nil {
		// The hand-off already landed; the audit note is best-effort.
		_ = err
	}

	return &Delegation{
		TaskID:         req.TaskID,
		AgentID:        canonical,
		ConversationID: sent.ConversationID,
		InboxID:        sent.InboxID,
	}, nil
}
