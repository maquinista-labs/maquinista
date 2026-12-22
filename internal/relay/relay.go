// Package relay implements the outbox relay daemon from
// plans/reference/maquinista-v2.md §8.2. It claims rows from agent_outbox, fans them
// out to channel_deliveries (origin topic + owner/observer bindings), turns
// `[@agent_id: text]` mentions into follow-up agent_inbox rows, and marks
// the outbox row as routed — all inside one transaction so a crash leaves
// the row exactly as it was before the claim.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/a2a"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// Run starts the relay loop. It subscribes to NOTIFY agent_outbox_new and,
// on each wake (or a 10 s poll fallback), drains all pending outbox rows.
// The loop exits when ctx is cancelled.
func Run(ctx context.Context, pool *pgxpool.Pool, workerID string) error {
	return db.NotifyLoop{
		ConnConfig: pool.Config().ConnConfig,
		Channels:   []string{"agent_outbox_new"},
		Poll:       db.DefaultListenPoll,
		Drain: func(ctx context.Context) {
			// Drain anything queued up before blocking on the next notify.
			for {
				processed, err := ProcessOne(ctx, pool, workerID)
				if err != nil {
					log.Printf("relay: process: %v", err)
					break
				}
				if !processed {
					break
				}
			}
		},
	}.Run(ctx)
}

// ProcessOne claims a single pending outbox row and routes it. Returns
// (true, nil) if a row was processed, (false, nil) if the outbox was empty.
func ProcessOne(ctx context.Context, pool *pgxpool.Pool, workerID string) (bool, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var (
		id             uuid.UUID
		agentID        string
		conversationID *uuid.UUID
		inReplyTo      *uuid.UUID
		channelID      *uuid.UUID
		content        []byte
		mentionsJSON   []byte
	)
	err = tx.QueryRow(ctx, `
		SELECT id, agent_id, conversation_id, in_reply_to, channel_id, content, mentions
		FROM agent_outbox
		WHERE status = 'pending'
		ORDER BY created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1
	`).Scan(&id, &agentID, &conversationID, &inReplyTo, &channelID, &content, &mentionsJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim outbox: %w", err)
	}

	_, err = tx.Exec(ctx, `UPDATE agent_outbox SET status='routing' WHERE id=$1`, id)
	if err != nil {
		return false, fmt.Errorf("mark routing: %w", err)
	}

	if err := fanoutDeliveries(ctx, tx, id, agentID, inReplyTo, channelID); err != nil {
		return false, fmt.Errorf("fanout: %w", err)
	}

	mentions := mergeMentions(mentionsJSON, content)
	inserted, err := enqueueMentions(ctx, tx, id, agentID, conversationID, channelID, mentions)
	if err != nil {
		return false, fmt.Errorf("enqueue mentions: %w", err)
	}
	if inserted > 0 && conversationID != nil {
		_, err = tx.Exec(ctx, `
			UPDATE conversations SET pending_count = pending_count + $2 WHERE id = $1
		`, *conversationID, inserted)
		if err != nil {
			return false, fmt.Errorf("conversation bump: %w", err)
		}
	}

	_, err = tx.Exec(ctx, `
		UPDATE agent_outbox SET status='routed', routed_at=NOW() WHERE id=$1
	`, id)
	if err != nil {
		return false, fmt.Errorf("mark routed: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// fanoutDeliveries implements §8.2: one row for the origin topic of the
// triggering inbox message (if any), plus one row per owner/observer
// binding. The UNIQUE (outbox_id, channel, user_id, thread_id) constraint
// collapses duplicates when the origin is also a subscriber.
func fanoutDeliveries(ctx context.Context, tx pgx.Tx, outboxID uuid.UUID, agentID string, inReplyTo *uuid.UUID, channelID *uuid.UUID) error {
	// Web-channel replies stay on the web surface: the dashboard reads
	// stamped outbox rows directly, and mirroring them through topic
	// bindings would leak the room into Telegram. A2A mentions still fan
	// out below (and inherit the channel stamp).
	if channelID != nil {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO channel_deliveries
			(outbox_id, channel, user_id, thread_id, chat_id, binding_type)
		SELECT $1::uuid, 'telegram', i.origin_user_id, i.origin_thread_id,
		       i.origin_chat_id, 'origin'
		FROM agent_inbox i
		WHERE i.id = $2::uuid
		  AND i.origin_channel = 'telegram'
		  AND i.origin_user_id  IS NOT NULL
		  AND i.origin_thread_id IS NOT NULL
		  AND i.origin_chat_id  IS NOT NULL
		UNION
		SELECT $1::uuid, 'telegram', b.user_id, b.thread_id, b.chat_id, b.binding_type
		FROM topic_agent_bindings b
		WHERE b.agent_id = $3
		  AND b.binding_type IN ('owner','observer')
		  AND b.user_id  IS NOT NULL
		  AND b.chat_id  IS NOT NULL
		ON CONFLICT (outbox_id, channel, user_id, thread_id) DO NOTHING
	`, outboxID, inReplyTo, agentID)
	return err
}

func mergeMentions(mentionsJSON, content []byte) []Mention {
	var out []Mention
	// Stored mentions take precedence (the sidecar may have parsed them
	// with richer context than this simple bracket matcher).
	if len(mentionsJSON) > 0 && string(mentionsJSON) != "[]" && string(mentionsJSON) != "null" {
		var raw []struct {
			AgentID string `json:"agent_id"`
			Text    string `json:"text"`
		}
		if err := json.Unmarshal(mentionsJSON, &raw); err == nil {
			for _, m := range raw {
				if m.AgentID != "" {
					out = append(out, Mention{AgentID: m.AgentID, Text: m.Text})
				}
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	// Fall back to parsing the content text.
	var body struct {
		Text  string `json:"text"`
		Parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(content, &body); err != nil {
		return nil
	}
	if body.Text != "" {
		out = append(out, ParseMentions(body.Text)...)
	}
	for _, p := range body.Parts {
		if p.Type == "text" && p.Text != "" {
			out = append(out, ParseMentions(p.Text)...)
		}
	}
	return out
}

// enqueueMentions resolves each mention token to a canonical agent id
// (agents.id OR agents.handle, case-insensitive), drops self-mentions and
// tokens that don't match any agent, then inserts one agent_inbox row per
// target. Idempotent via the (origin_channel, external_msg_id) unique
// index: origin_channel='a2a' + external_msg_id='<outbox_id>:<target>' so
// a crash-restart of the relay doesn't double-deliver.
//
// Each mention is placed on an a2a conversation: when an open
// conversation already exists with the same {from, to} participants it's
// reused (so a multi-turn exchange stays threaded); otherwise a fresh
// conversations row with kind='a2a' is inserted and used.
//
// Phase 1 + Phase 2 of plans/active/agent-to-agent-communication.md.
func enqueueMentions(
	ctx context.Context,
	tx pgx.Tx,
	outboxID uuid.UUID,
	fromAgent string,
	conversationID *uuid.UUID,
	channelID *uuid.UUID,
	mentions []Mention,
) (int, error) {
	inserted := 0
	for _, m := range mentions {
		canonical, err := resolveAgentToken(ctx, tx, m.AgentID)
		if err != nil {
			return inserted, fmt.Errorf("resolve mention %q: %w", m.AgentID, err)
		}
		if canonical == "" {
			// Silently skip — mention of a non-existent agent (typo,
			// agent archived/deleted) should not FK-fail the whole relay.
			continue
		}
		if canonical == fromAgent {
			// Skip self-mention; keeps replies from looping back to the
			// producer.
			continue
		}
		// Pick the a2a conversation id. Prefer the outbox's own
		// conversation (threads replies back); otherwise find-or-create
		// one keyed on the participant set.
		convoID, err := ensureA2AConversation(ctx, tx, fromAgent, canonical, conversationID)
		if err != nil {
			return inserted, fmt.Errorf("ensure a2a conversation for %s→%s: %w", fromAgent, canonical, err)
		}

		content, _ := json.Marshal(map[string]string{"type": "text", "text": m.Text})
		externalMsgID := outboxID.String() + ":" + canonical
		// Idempotent replay: if this mention was already delivered, leave it
		// alone (and skip the loop guard so a replay can't trip it).
		var alreadyDelivered bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM agent_inbox
				WHERE origin_channel = 'a2a' AND external_msg_id = $1
			)
		`, externalMsgID).Scan(&alreadyDelivered); err != nil {
			return inserted, fmt.Errorf("check mention replay for %s: %w", canonical, err)
		}
		if alreadyDelivered {
			continue
		}
		tripped, err := a2a.GuardDelivery(ctx, tx, "a2a", externalMsgID, fromAgent, canonical, convoID)
		if err != nil {
			return inserted, fmt.Errorf("a2a loop guard for %s→%s: %w", fromAgent, canonical, err)
		}
		if tripped {
			// Guard wrote a visible system event; drop this delivery.
			continue
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO agent_inbox
				(agent_id, conversation_id, from_kind, from_id,
				 origin_channel, external_msg_id, content, channel_id)
			VALUES ($1, $2, 'agent', $3, 'a2a', $4, $5::jsonb, $6)
			ON CONFLICT (origin_channel, external_msg_id) DO NOTHING
		`, canonical, convoID, fromAgent, externalMsgID, content, channelID)
		if err != nil {
			return inserted, fmt.Errorf("insert mention for %s: %w", canonical, err)
		}
		if tag.RowsAffected() > 0 {
			inserted++
		}
	}
	return inserted, nil
}

// ensureA2AConversation returns a conversation id to thread this
// mention under. If caller's conversation_id is already set, we reuse it
// (replies thread back into the originating human-driven conversation).
// Otherwise look for an open conversations row with kind='a2a' whose
// participants contain {from, to}; reuse it if found. Else insert a
// fresh one and return its id.
func ensureA2AConversation(ctx context.Context, tx pgx.Tx, from, to string, inherit *uuid.UUID) (uuid.UUID, error) {
	if inherit != nil {
		return *inherit, nil
	}
	var existing uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM conversations
		WHERE kind = 'a2a'
		  AND closed_at IS NULL
		  AND participants @> ARRAY[$1, $2]::text[]
		  AND participants <@ ARRAY[$1, $2]::text[]
		ORDER BY created_at DESC
		LIMIT 1
	`, from, to).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("lookup a2a convo: %w", err)
	}

	var newID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO conversations
			(kind, participants, pending_count)
		VALUES ('a2a', ARRAY[$1, $2]::text[], 0)
		RETURNING id
	`, from, to).Scan(&newID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert a2a convo: %w", err)
	}
	return newID, nil
}

// resolveAgentToken returns the canonical agents.id for a token that may
// be an id or a handle (case-insensitive). Returns ("", nil) if no match.
// Local copy of internal/routing.ResolveAgentByToken so the relay avoids
// taking a dependency on the routing package.
func resolveAgentToken(ctx context.Context, tx pgx.Tx, token string) (string, error) {
	if token == "" {
		return "", nil
	}
	var id string
	err := tx.QueryRow(ctx, `
		SELECT id FROM agents
		WHERE id = $1 OR LOWER(handle) = LOWER($1)
		LIMIT 1
	`, token).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}
