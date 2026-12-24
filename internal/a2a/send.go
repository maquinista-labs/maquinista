package a2a

// Async agent-to-agent send. The relay's mention fanout already turns an
// outbox `[@handle: text]` into a peer inbox row, but an agent that wants to
// dispatch immediately (the coordinator's fleet router) needs a typed send
// that does not wait for its own turn to end. This is the Phase-1
// `send_to_agent` surface from plans/active/agent-to-agent-communication.md,
// using the same conversation, loop guard, and idempotency machinery as the
// relay and AskAgent.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SentMessage identifies the durable delivery produced by SendToAgent.
type SentMessage struct {
	InboxID        uuid.UUID
	ConversationID uuid.UUID
}

// ErrExternalMsgIDConflict means the idempotency key is already bound to a
// different target. Reusing it would replay another agent's delivery while the
// caller stamps ownership/audit state for the new target, so the send is
// refused instead of silently converging on the wrong inbox row.
var ErrExternalMsgIDConflict = errors.New("a2a: external message id already bound to a different target")

// SendToAgent enqueues one fire-and-forget A2A message from `from` to `to`
// (agent id or handle). The delivery is an agent_inbox row on a kind='a2a'
// conversation with origin_channel='a2a', so the sidecar drives it and the
// reply threads back through the normal relay path.
//
// externalMsgID is the idempotency key. Empty generates a fresh one; callers
// that retry a logical delegation should pass a stable value (for example
// "delegate:<task-id>:<target>") so a replay converges on one inbox row. The
// key is global per origin channel, so reusing one for a different target is
// refused with ErrExternalMsgIDConflict rather than replaying that row.
func SendToAgent(ctx context.Context, pool *pgxpool.Pool, from, to, text, externalMsgID string) (*SentMessage, error) {
	if pool == nil {
		return nil, errors.New("a2a: nil pool")
	}
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" || to == "" {
		return nil, errors.New("a2a: from and to are required")
	}
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("a2a: message text is required")
	}

	// Canonicalize the sender too: a handle must key the self-send refusal,
	// conversation, and loop guard the same way the id-keyed relay rows do.
	canonicalFrom, err := resolveAgentToken(ctx, pool, from)
	if err != nil {
		return nil, fmt.Errorf("resolve sender: %w", err)
	}
	if canonicalFrom == "" {
		canonicalFrom = from
	}
	canonical, err := resolveAgentToken(ctx, pool, to)
	if err != nil {
		return nil, fmt.Errorf("resolve target: %w", err)
	}
	if canonical == "" {
		return nil, fmt.Errorf("%w: %q", ErrUnknownAgent, to)
	}
	if canonical == canonicalFrom {
		return nil, errors.New("a2a: refusing to send to self")
	}
	if externalMsgID == "" {
		externalMsgID = "send:" + uuid.NewString()
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	sent, tripped, err := sendToAgentTx(ctx, tx, canonicalFrom, canonical, text, externalMsgID)
	if err != nil {
		return nil, err
	}
	if tripped {
		// Keep the loop-guard system event: it is the visible record that
		// blocked the delivery. There is no delivery row to keep.
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("commit loop guard: %w", err)
		}
		return nil, fmt.Errorf("%w: %s -> %s consecutive cap reached", ErrLoopGuardTripped, from, canonical)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return sent, nil
}

// sendToAgentTx performs the idempotent A2A delivery inside an existing
// transaction. It never commits: the caller decides whether the surrounding
// outcome (for example a task-owner claim plus its audit row) may land.
//
// A true return means GuardDelivery blocked the delivery and wrote its system
// event; the caller must not insert an inbox row.
func sendToAgentTx(ctx context.Context, tx pgx.Tx, from, canonical, text, externalMsgID string) (*SentMessage, bool, error) {
	convoID, err := ensureA2AConversation(ctx, tx, from, canonical)
	if err != nil {
		return nil, false, err
	}

	tripped, err := GuardDelivery(ctx, tx, "a2a", externalMsgID, from, canonical, convoID)
	if err != nil {
		return nil, false, fmt.Errorf("loop guard: %w", err)
	}
	if tripped {
		return nil, true, nil
	}

	content, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	var inboxID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO agent_inbox
			(agent_id, conversation_id, from_kind, from_id,
			 origin_channel, external_msg_id, content)
		VALUES ($1, $2, 'agent', $3, 'a2a', $4, $5::jsonb)
		ON CONFLICT (origin_channel, external_msg_id) DO NOTHING
		RETURNING id
	`, canonical, convoID, from, externalMsgID, content).Scan(&inboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Idempotent replay: return the row the first attempt created, but
		// only when that row targeted this same agent. The UNIQUE key is
		// global per origin channel, so a caller-supplied key can collide
		// with another target's delivery.
		if err := tx.QueryRow(ctx, `
			SELECT id, conversation_id FROM agent_inbox
			WHERE origin_channel = 'a2a' AND external_msg_id = $1 AND agent_id = $2
		`, externalMsgID, canonical).Scan(&inboxID, &convoID); errors.Is(err, pgx.ErrNoRows) {
			return nil, false, fmt.Errorf("%w: %q", ErrExternalMsgIDConflict, externalMsgID)
		} else if err != nil {
			return nil, false, fmt.Errorf("lookup replay inbox: %w", err)
		}
	} else if err != nil {
		return nil, false, fmt.Errorf("insert inbox: %w", err)
	} else if _, err := tx.Exec(ctx, `
		UPDATE conversations SET pending_count = pending_count + 1 WHERE id = $1
	`, convoID); err != nil {
		return nil, false, fmt.Errorf("conversation bump: %w", err)
	}

	return &SentMessage{InboxID: inboxID, ConversationID: convoID}, false, nil
}
