package pipeline

// Origin-thread progress projector (ADR-0027 decision 5, MAQ-442).
//
// A task born in a chat thread (the Coordinator topic) keeps its fleet-wide
// Pipeline-topic audit copy, but its progress and outcome must also land in
// the thread that asked. This projector watches task lifecycle transitions
// and writes EXPLICIT channel_deliveries rows addressed to the task's origin
// (chat_id, thread_id). It never infers state from notifications and never
// becomes the record of truth: `tasks` is authoritative, the projection is a
// courtesy copy.
//
// Idempotency is the task_progress_events ledger. Every lifecycle event gets
// a deterministic key (created, or <status>@<status_since>); the ledger insert
// and the outbox/delivery inserts share one transaction, so a replay — a
// daemon restart, an overlapping projector, a missed NOTIFY — can deliver a
// transition at most once. Delivery retries stay on the stock
// channel_deliveries → dispatcher path; there is no second retry machinery.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// OriginProjectorConfig carries the projector loop's cadence. The loop also
// wakes on the task_events NOTIFY, so the interval is the poll fallback for a
// missed notification, not the primary latency bound.
type OriginProjectorConfig struct {
	Interval time.Duration
}

// DefaultOriginProjectorConfig returns the production default (same 10 s
// fallback family as the relay/dispatcher).
func DefaultOriginProjectorConfig() OriginProjectorConfig {
	return OriginProjectorConfig{Interval: 10 * time.Second}
}

// originProjectedStatuses is the ADR-0027 progress vocabulary. Intermediate
// board-only states (ready, ready_to_merge, ...) are deliberately absent:
// the origin thread hears about work, review, human gates, and terminal
// outcomes, not every internal step.
var originProjectedStatuses = map[string]bool{
	"claimed":           true,
	"review":            true,
	"pending_approval":  true,
	"changes_requested": true,
	"done":              true,
	"failed":            true,
}

// RunOriginProjector runs the projector until ctx is cancelled. It subscribes
// to task_events (the durable state-machine notification) with a poll
// fallback, so a missed NOTIFY — reconnect, restart — is caught next tick.
func RunOriginProjector(ctx context.Context, pool *pgxpool.Pool, cfg OriginProjectorConfig) error {
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Second
	}
	log.Printf("pipeline: origin projector starting (poll %s)", cfg.Interval)
	return db.NotifyLoop{
		ConnConfig: pool.Config().ConnConfig,
		Channels:   []string{"task_events"},
		Poll:       cfg.Interval,
		Drain: func(ctx context.Context) {
			if n, err := ProjectOriginOnce(ctx, pool); err != nil {
				log.Printf("pipeline: origin projector: %v", err)
			} else if n > 0 {
				log.Printf("pipeline: origin projector delivered %d transition(s)", n)
			}
		},
	}.Run(ctx)
}

// originTask is one candidate row read from Postgres. Everything the
// projector needs is in this snapshot; no later leg re-reads task state to
// decide what to say.
type originTask struct {
	ID              string
	Title           string
	Status          string
	StatusSince     time.Time
	CreatedAt       time.Time
	ChatID          int64
	ThreadID        string
	UserID          string
	OwnerAgentID    *string
	NotifierAgentID string
	IssueKey        *string
	TicketURL       string
	PRURL           string
}

// originEvent is one lifecycle event to project.
type originEvent struct {
	Key         string
	Status      string
	StatusSince time.Time
}

// originCandidateSQL selects only tasks that have an origin and still owe at
// least one undelivered event. The ledger probe is what keeps a poller tick
// from re-processing a task whose current transition is already projected.
const originCandidateSQL = `
SELECT t.id, t.title, t.status, t.status_since, t.created_at,
       t.origin_chat_id, t.origin_thread_id,
       COALESCE(NULLIF(i.origin_user_id, ''), NULLIF(t.owner_agent_id, ''), 'origin'),
       t.owner_agent_id, COALESCE(NULLIF(t.owner_agent_id, ''), NULLIF(i.agent_id, ''), 'origin-projector'),
       m.issue_key, COALESCE(t.metadata->>'ticket_url', ''), COALESCE(t.pr_url, '')
FROM   tasks t
LEFT JOIN agent_inbox i ON i.id = t.origin_inbox_id
LEFT JOIN ticket_issue_map m ON m.task_id = t.id
WHERE  t.origin_chat_id IS NOT NULL
  AND  t.origin_thread_id IS NOT NULL
  AND  t.origin_thread_id <> ''
  AND  COALESCE(NULLIF(t.origin_channel, ''), 'telegram') = 'telegram'
  -- MAQ-445 snooze: a deferred decision is not projected while its fixed-24h
  -- timestamp is in the future. The event stays owed in the ledger, so the
  -- next tick after expiry delivers the transition instead of dropping it.
  AND (t.operator_snoozed_until IS NULL OR t.operator_snoozed_until <= NOW())
  AND (
        NOT EXISTS (
            SELECT 1 FROM task_progress_events e
            WHERE e.task_id = t.id AND e.event_key = 'created'
        )
        OR (
            t.status IN ('claimed','review','pending_approval','changes_requested','done','failed')
            AND NOT EXISTS (
                SELECT 1 FROM task_progress_events e
                WHERE e.task_id = t.id
                  AND e.status = t.status
                  AND e.status_since = t.status_since
            )
        )
      )
ORDER BY t.created_at, t.id`

// ProjectOriginOnce projects every currently owed origin-thread event.
// Returns the number of deliveries created. Tasks without origin fields never
// enter the candidate set and are skipped silently.
func ProjectOriginOnce(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx, originCandidateSQL)
	if err != nil {
		return 0, fmt.Errorf("origin projector select: %w", err)
	}
	var tasks []originTask
	for rows.Next() {
		var t originTask
		if err := rows.Scan(&t.ID, &t.Title, &t.Status, &t.StatusSince,
			&t.CreatedAt, &t.ChatID, &t.ThreadID, &t.UserID,
			&t.OwnerAgentID, &t.NotifierAgentID, &t.IssueKey,
			&t.TicketURL, &t.PRURL); err != nil {
			rows.Close()
			return 0, fmt.Errorf("origin projector scan: %w", err)
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("origin projector rows: %w", err)
	}
	rows.Close()

	delivered := 0
	for _, t := range tasks {
		for _, ev := range originEventsFor(t) {
			ok, err := projectOriginEvent(ctx, pool, t, ev)
			if err != nil {
				return delivered, fmt.Errorf("origin projector task %s (%s): %w", t.ID, ev.Status, err)
			}
			if ok {
				delivered++
			}
		}
	}
	return delivered, nil
}

// originEventsFor returns the events this snapshot owes. Created is a
// once-per-task event; the current status is a transition event keyed by the
// trigger-maintained status_since, so returning to the same status later is a
// distinct event rather than a duplicate.
func originEventsFor(t originTask) []originEvent {
	events := []originEvent{{Key: "created", Status: "created", StatusSince: t.CreatedAt}}
	if originProjectedStatuses[t.Status] {
		events = append(events, originEvent{
			Key:         t.Status + "@" + t.StatusSince.UTC().Format(time.RFC3339Nano),
			Status:      t.Status,
			StatusSince: t.StatusSince,
		})
	}
	return events
}

// projectOriginEvent writes one event exactly once. The ledger marker, the
// routed outbox row and the origin delivery all commit together; a crash
// before commit leaves the event owed, a replay finds the marker and does
// nothing.
func projectOriginEvent(ctx context.Context, pool *pgxpool.Pool, t originTask, ev originEvent) (bool, error) {
	headline := originTaskHeadline(t.Title, t.IssueKey)
	text := originProgressText(headline, ev.Status)
	// Link decoration is best-effort and reads the authoritative row at
	// projection time (ticket/PR links may have landed since creation).
	text = decorateTaskNote(ctx, pool, t.ID, text)
	payload := map[string]any{
		"type":    "text",
		"text":    text,
		"task_id": t.ID,
	}
	// MAQ-445: human-actionable transitions carry the operator quick-action
	// keyboard. The buttons are parameterless by contract; the executor
	// re-reads task state, so any stale card remains safe to tap.
	if buttons := originActionButtons(t.ID, ev.Status, ev.StatusSince, t.TicketURL, t.PRURL); len(buttons) > 0 {
		payload["buttons"] = buttons
	}
	content, err := json.Marshal(payload)
	if err != nil {
		return false, fmt.Errorf("encode content: %w", err)
	}

	agentID := t.NotifierAgentID
	if agentID == "" {
		agentID = NotifyAgentID
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	var marked string
	err = tx.QueryRow(ctx, `
		INSERT INTO task_progress_events (task_id, event_key, status, status_since)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (task_id, event_key) DO NOTHING
		RETURNING event_key`,
		t.ID, ev.Key, ev.Status, ev.StatusSince).Scan(&marked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // already projected by an earlier/parallel pass
	}
	if err != nil {
		return false, fmt.Errorf("mark projected: %w", err)
	}

	// The outbox row is created already routed: the relay must not fan this
	// projection to the owner/observer bindings (the Pipeline topic already
	// gets its own audit copy from the existing notify seam). The dispatcher
	// picks up the explicit delivery below and owns retries.
	var outboxID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO agent_outbox (id, agent_id, content, status, routed_at)
		VALUES ($1, $2, $3::jsonb, 'routed', NOW())
		RETURNING id`,
		uuid.New(), agentID, content).Scan(&outboxID)
	if err != nil {
		return false, fmt.Errorf("append origin outbox: %w", err)
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO channel_deliveries
			(outbox_id, channel, user_id, thread_id, chat_id, binding_type)
		VALUES ($1, 'telegram', $2, $3, $4, 'origin')
		ON CONFLICT (outbox_id, channel, user_id, thread_id) DO NOTHING`,
		outboxID, t.UserID, t.ThreadID, t.ChatID)
	if err != nil {
		return false, fmt.Errorf("insert origin delivery: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// originTaskHeadline mirrors the human headline every other surface uses
// (`[MAQ-n] <title>`), falling back to the raw title when the task has no
// issue mapping.
func originTaskHeadline(title string, issueKey *string) string {
	t := strings.TrimSpace(title)
	if issueKey != nil && *issueKey != "" {
		if rest, ok := strings.CutPrefix(t, "["); ok {
			if _, body, found := strings.Cut(rest, "]"); found {
				t = strings.TrimSpace(body)
			}
		}
		return "[" + *issueKey + "] " + t
	}
	if t == "" {
		return "task"
	}
	return t
}

// originProgressText is the human sentence for one lifecycle event.
func originProgressText(headline, status string) string {
	switch status {
	case "created":
		return fmt.Sprintf("🆕 %s was created.", headline)
	case "claimed":
		return fmt.Sprintf("🔧 %s is claimed and being worked on.", headline)
	case "review":
		return fmt.Sprintf("👀 %s is in review.", headline)
	case "pending_approval":
		return fmt.Sprintf("🆘 %s needs a human decision (pending approval).", headline)
	case "changes_requested":
		return fmt.Sprintf("🙋 %s has changes requested — a human decision is waiting.", headline)
	case "done":
		return fmt.Sprintf("✅ %s is done.", headline)
	case "failed":
		return fmt.Sprintf("❌ %s failed.", headline)
	default:
		return fmt.Sprintf("%s: %s", status, headline)
	}
}

// originActionButtons renders the one-tap operator keyboard for a
// human-actionable origin card (MAQ-445). The catalog is shared with the
// dashboard task view; callback data carries the task id, status token and a
// short status_since episode token so the executor can reject a card from an
// earlier episode with the same status. The Linear/PR link is a URL button (it
// never executes anything).
func originActionButtons(taskID, status string, statusSince time.Time, ticketURL, prURL string) []map[string]string {
	defs := OperatorActionsForStatus(status)
	if len(defs) == 0 {
		return nil
	}
	out := make([]map[string]string, 0, len(defs))
	for _, d := range defs {
		if d.Verb == OperatorActionLink {
			link := ticketURL
			if link == "" {
				link = prURL
			}
			if link == "" {
				continue
			}
			out = append(out, map[string]string{"text": d.Label, "url": link})
			continue
		}
		callback := "opact:" + d.Verb + ":" + taskID
		if token := operatorStatusToken(status); token != "" {
			callback += ":" + token + operatorActionEpisodeToken(statusSince)
		}
		out = append(out, map[string]string{
			"text":          d.Label,
			"callback_data": callback,
		})
	}
	return out
}
