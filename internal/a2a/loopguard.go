package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// A2A loop guard defaults (ADR-0012 F-3 / S-2a).
//
// The guard caps consecutive messages from one agent to the same pair
// partner. The flag and cap are read from the environment on every
// delivery (not cached in Config), so an operator can flip them on a
// running test/daemon path without rebuilding the binary.
const (
	// DefaultLoopMax is Laze's pair cap: the 12th consecutive message
	// from the same sender in a pair is treated as a loop and blocked.
	DefaultLoopMax = 12

	// LoopGuardEnv is the on/off flag. Default on; falsy spellings
	// (0/false/off/no) disable enforcement.
	LoopGuardEnv = "MAQUINISTA_A2A_LOOP_GUARD"

	// LoopMaxEnv overrides DefaultLoopMax. Must be an integer >= 1.
	LoopMaxEnv = "MAQUINISTA_A2A_LOOP_MAX"
)

// ErrLoopGuardTripped is returned by AskAgent when the pair's
// consecutive-message cap blocks the request before it reaches the target.
var ErrLoopGuardTripped = errors.New("a2a: loop guard tripped")

// LoopGuardConfig is the effective guard configuration for one delivery.
type LoopGuardConfig struct {
	Enabled bool
	Max     int
}

// LoopGuardConfigFromEnv resolves the flag + cap at delivery time.
// Invalid values are logged loudly and fall back to the safe defaults
// (on, 12) rather than silently disabling the guard.
func LoopGuardConfigFromEnv() LoopGuardConfig {
	cfg := LoopGuardConfig{Enabled: true, Max: DefaultLoopMax}

	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(LoopGuardEnv))); v {
	case "", "1", "true", "on", "yes":
		// default on
	case "0", "false", "off", "no":
		cfg.Enabled = false
	default:
		log.Printf("a2a: invalid %s=%q — using default (on)", LoopGuardEnv, v)
	}

	if v := strings.TrimSpace(os.Getenv(LoopMaxEnv)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			log.Printf("a2a: invalid %s=%q — using default %d", LoopMaxEnv, v, DefaultLoopMax)
		} else {
			cfg.Max = n
		}
	}
	return cfg
}

// GuardDelivery enforces the per-pair consecutive-message cap for a
// candidate a2a delivery from -> to (on conversation convoID). It must be
// called inside the same transaction that inserts the delivery, before
// the insert.
//
// Behavior:
//   - Flag off: returns (false, nil).
//   - Idempotent replay (originChannel, externalMsgID already in
//     agent_inbox): returns (false, nil) without counting.
//   - Otherwise counts trailing consecutive in-pair deliveries by `from`.
//     A send/reply by `to` resets the run to zero. If this candidate
//     would make the run length >= Max, the delivery is blocked: a
//     visible system event row (from_kind='system', status='processed')
//     is written to agent_inbox under the pair's conversation so the
//     dashboard timeline shows the trip, and a log line is emitted.
//     Returns (true, nil).
//   - Under the cap: returns (false, nil); caller inserts the delivery.
//
// Argument externalMsgID is the delivery's idempotency key (for example
// "<outbox_id>:<target>" or "ask:<uuid>"). The system event's key is
// derived from it, so retries collapse onto one visible event.
func GuardDelivery(ctx context.Context, tx pgx.Tx, originChannel, externalMsgID, from, to string, convoID uuid.UUID) (bool, error) {
	cfg := LoopGuardConfigFromEnv()
	if !cfg.Enabled {
		return false, nil
	}

	// Serialize pair decisions inside the delivery transaction so two
	// concurrent deliveries cannot both observe count = Max-1 and pass.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, pairLockKey(from, to)); err != nil {
		return false, fmt.Errorf("a2a loop guard lock: %w", err)
	}

	if originChannel != "" && externalMsgID != "" {
		var exists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM agent_inbox
				WHERE origin_channel = $1 AND external_msg_id = $2
			)
		`, originChannel, externalMsgID).Scan(&exists); err != nil {
			return false, fmt.Errorf("a2a loop guard idempotency check: %w", err)
		}
		if exists {
			return false, nil
		}
	}

	rows, err := tx.Query(ctx, `
		SELECT from_id, enqueued_at
		FROM agent_inbox
		WHERE from_kind = 'agent'
		  AND origin_channel LIKE 'a2a%'
		  AND ((agent_id = $1 AND from_id = $2) OR (agent_id = $2 AND from_id = $1))
		ORDER BY enqueued_at DESC, id DESC
		LIMIT $3
	`, from, to, cfg.Max)
	if err != nil {
		return false, fmt.Errorf("a2a loop guard history: %w", err)
	}
	defer rows.Close()

	consecutive := 0
	var latestSendAt time.Time
	for rows.Next() {
		var sender string
		var at time.Time
		if err := rows.Scan(&sender, &at); err != nil {
			return false, fmt.Errorf("a2a loop guard scan: %w", err)
		}
		if sender != from {
			// The other party spoke: the consecutive run is over.
			break
		}
		if consecutive == 0 {
			latestSendAt = at
		}
		consecutive++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("a2a loop guard rows: %w", err)
	}

	// A sync AskAgent request produces an inbox row but its reply is an
	// agent_outbox row (not an inbox row from the other party). Treat
	// that reply as the other party sending so repeated Q&A resets the
	// counter instead of tripping after 12 legitimate questions. Match
	// threaded replies (in_reply_to) and, as AskAgent's own pollReply
	// does, any outbox row from the peer on the same conversation
	// because some runners emit replies without threading.
	if consecutive > 0 && !latestSendAt.IsZero() {
		var replied bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM agent_outbox o
				LEFT JOIN agent_inbox i ON i.id = o.in_reply_to
				WHERE o.agent_id = $1
				  AND o.created_at > $3
				  AND (
				      (i.agent_id = $1
				       AND i.from_id = $2
				       AND i.from_kind = 'agent'
				       AND i.origin_channel LIKE 'a2a%')
				      OR o.conversation_id = $4
				  )
			)
		`, to, from, latestSendAt, convoID).Scan(&replied); err != nil {
			return false, fmt.Errorf("a2a loop guard reply check: %w", err)
		}
		if replied {
			consecutive = 0
		}
	}

	// A human message to either party after the latest sender turn breaks
	// the loop too: the operator can pull the pair out of a pause just by
	// talking to either agent.
	if consecutive > 0 && !latestSendAt.IsZero() {
		var humanSpoke bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM agent_inbox
				WHERE from_kind = 'user'
				  AND agent_id IN ($1, $2)
				  AND enqueued_at > $3
			)
		`, from, to, latestSendAt).Scan(&humanSpoke); err != nil {
			return false, fmt.Errorf("a2a loop guard human reset check: %w", err)
		}
		if humanSpoke {
			consecutive = 0
		}
	}

	next := consecutive + 1
	if next < cfg.Max {
		return false, nil
	}

	eventKey := "loopguard:" + externalMsgID
	if externalMsgID == "" {
		eventKey = "loopguard:" + uuid.New().String()
	}
	text := fmt.Sprintf(
		"A2A loop guard tripped: blocked message from %s to %s after %d consecutive messages in the pair (cap %d). The pair is paused until the other party or a human sends a message.",
		from, to, next, cfg.Max,
	)
	content, _ := json.Marshal(map[string]any{
		"type":        "system",
		"event":       "a2a_loop_guard",
		"reason":      "consecutive_pair_cap",
		"from":        from,
		"to":          to,
		"consecutive": next,
		"max":         cfg.Max,
		"text":        text,
	})
	var convoArg any
	if convoID != uuid.Nil {
		convoArg = convoID
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO agent_inbox
			(agent_id, conversation_id, from_kind, from_id,
			 origin_channel, external_msg_id, content, status, processed_at)
		VALUES ($1, $2, 'system', 'a2a-loop-guard',
		        'a2a', $3, $4::jsonb, 'processed', NOW())
		ON CONFLICT (origin_channel, external_msg_id) DO NOTHING
	`, to, convoArg, eventKey, content); err != nil {
		return false, fmt.Errorf("a2a loop guard system event: %w", err)
	}

	log.Printf("a2a loop guard tripped: %s -> %s (%d consecutive, cap %d) — message blocked, system event %s",
		from, to, next, cfg.Max, eventKey)
	return true, nil
}

func pairLockKey(a, b string) int64 {
	if a > b {
		a, b = b, a
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(a))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(b))
	return int64(h.Sum64())
}

