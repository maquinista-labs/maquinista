package pipeline

// Operator-watcher leg (ADR-0017 §2/§4, OC-2). The ticket bridge's intake
// deliberately ignores `operator` cards — they are human debts — which made
// the MAQ-60 failure mode possible: an operator card could sit in Todo for a
// morning with no channel announcing it. This leg rides the same bridge tick
// and turns the board into a ledger on the dedicated Operator queue topic:
//
//	queue-entry   card becomes active (or gets `operator` while active)
//	aging re-ping active operator card unchanged for > 48h
//	closure       operator card reaches Done/Cancel
//	anomaly       untyped Todo card (neither operator nor machine queue label)
//	              past the grace window — MAQ-60 can never be silent again;
//	              also a no-priority machine card that REMAINS unclaimed (intake
//	              self-heals priority 0 since MAQ-434, so persistence = stall)
//
// State lives in operator_queue_state (migration 057), so every event is
// exactly-once per episode rather than replayed each tick. The watcher reads
// a provider-neutral snapshot (OperatorQueueSource) and never talks Linear.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OperatorWatchConfig carries the watcher's two grace windows. Zero values
// select the documented defaults, so a caller that only wires TeamID still
// gets ADR-0017 behavior.
type OperatorWatchConfig struct {
	Aging        time.Duration
	AnomalyGrace time.Duration
}

// OperatorWatchResult is a tick's event count — useful for logs and tests.
type OperatorWatchResult struct {
	Observed  int
	Entries   int
	Repings   int
	Closures  int
	Anomalies int
}

// operatorQueueState is the persisted previous observation of one card.
type operatorQueueState struct {
	IssueID            string
	IssueKey           string
	Title              string
	URL                string
	BoardState         string
	OperatorLabel      bool
	PipelineLabel      bool
	Active             bool
	QueuedAt           *time.Time
	EntryAnnouncedAt   *time.Time
	LastPingAt         *time.Time
	AnomalySince       *time.Time
	AnomalyAnnouncedAt *time.Time
	ClosedAt           *time.Time
}

// WatchOperatorQueue is one watcher tick. It snapshots the board, advances
// each card's local state machine, and posts the resulting events to the
// Operator queue topic through the synthetic operator notifier. A snapshot
// failure returns an error; per-card persistence/notification failures are
// logged and skipped so one bad card cannot wedge the ledger (same
// best-effort contract as the rest of the pipeline's notify surface).
func WatchOperatorQueue(ctx context.Context, pool *pgxpool.Pool, src OperatorQueueSource, teamID string, cfg OperatorWatchConfig) (OperatorWatchResult, error) {
	if cfg.Aging <= 0 {
		cfg.Aging = DefaultOperatorAging
	}
	if cfg.AnomalyGrace <= 0 {
		cfg.AnomalyGrace = DefaultOperatorAnomalyGrace
	}
	cards, err := src.OperatorQueueIssues(ctx, teamID)
	if err != nil {
		return OperatorWatchResult{}, fmt.Errorf("operator watcher: snapshot: %w", err)
	}

	now := time.Now()
	var res OperatorWatchResult
	var invalid []string
	for _, card := range cards {
		res.Observed++
		if reason := todoAuditViolation(card); reason != "" {
			invalid = append(invalid, fmt.Sprintf("%s (%s)", card.Key, reason))
		}
		event, err := applyOperatorCard(ctx, pool, card, cfg, now)
		if err != nil {
			log.Printf("pipeline: operator watcher %s: %v", card.Key, err)
			continue
		}
		switch event {
		case operatorEventEntry:
			res.Entries++
		case operatorEventReping:
			res.Repings++
		case operatorEventClosure:
			res.Closures++
		case operatorEventAnomaly:
			res.Anomalies++
		}
	}
	if len(invalid) > 0 {
		log.Printf("pipeline: intake audit: %d Todo card(s) not promotable: %s", len(invalid), strings.Join(invalid, ", "))
	}
	return res, nil
}

// todoAuditViolation is the periodic intake audit's per-card verdict. A Todo
// card is valid when it is typed for the human queue (`operator`) or carries
// a machine queue label. Untyped cards are the MAQ-60 parking class. A
// machine card with priority 0 is also reported: since MAQ-434 intake
// self-heals the missing priority at claim time, a card that remains in Todo
// with priority 0 is evidence the intake/sync leg is stalled. Operator cards
// are exempt from the machine-label rule by design.
func todoAuditViolation(card OperatorIssue) string {
	if !strings.EqualFold(strings.TrimSpace(card.State), "Todo") {
		return ""
	}
	operatorLabel := card.HasLabel(OperatorLabelName)
	machineLabel := card.HasLabel(PipelineLabelName) || card.HasLabel(HealLabelName)
	switch {
	case !operatorLabel && !machineLabel:
		return "untyped"
	case machineLabel && card.Priority <= 0:
		return "no-priority"
	default:
		return ""
	}
}

type operatorEvent string

const (
	operatorEventNone    operatorEvent = ""
	operatorEventEntry   operatorEvent = "entry"
	operatorEventReping  operatorEvent = "reping"
	operatorEventClosure operatorEvent = "closure"
	operatorEventAnomaly operatorEvent = "anomaly"
)

// applyOperatorCard executes the state machine for one card and emits at most
// one event. The persisted row is updated before the note is posted; the row
// is the system of record and the ledger mark, exactly like the guarded
// transitions elsewhere in the pipeline.
func applyOperatorCard(ctx context.Context, pool *pgxpool.Pool, card OperatorIssue, cfg OperatorWatchConfig, now time.Time) (operatorEvent, error) {
	prev, err := loadOperatorState(ctx, pool, card.ID)
	if err != nil {
		return operatorEventNone, err
	}

	operatorLabel := card.HasLabel(OperatorLabelName)
	// heal is machine-claimable too (MAQ-221 amendment); treating it as typed
	// keeps the anomaly guard from crying wolf over doctor cards waiting for
	// their healer. The ADR's wording predates the heal queue.
	pipelineLabel := card.HasLabel(PipelineLabelName) || card.HasLabel(HealLabelName)
	state := strings.TrimSpace(card.State)
	terminal := operatorStateTerminal(state)
	active := !terminal

	// Anomaly guard (ADR-0017 §4, extended by MAQ-366/MAQ-434): a Todo card
	// must be typed for the human queue or carry a machine queue label.
	// Untyped cards are invisible to both. A machine card with priority 0
	// (Linear "No priority") is self-healed by intake at claim time, so one
	// that persists in Todo means the intake/sync leg is not moving it.
	// Operator cards deliberately carry no pipeline label and are exempt.
	anomalyReason := todoAuditViolation(card)

	// A machine-only card is not this watcher's business. Persist it only
	// when a previous row exists (an anomaly that just got typed must clear)
	// or when it is an invalid Todo card (the anomaly guard's subject).
	anomaly := anomalyReason != ""
	if !operatorLabel && !anomaly && prev == nil {
		return operatorEventNone, nil
	}

	next := operatorQueueState{
		IssueID:       card.ID,
		IssueKey:      card.Key,
		Title:         card.Title,
		URL:           card.URL,
		BoardState:    state,
		OperatorLabel: operatorLabel,
		PipelineLabel: pipelineLabel,
		Active:        operatorLabel && active,
	}
	var event operatorEvent

	if operatorLabel {
		// Queue entry: the card was absent, inactive/closed, or active
		// without the operator label (label applied while active).
		entry := active && (prev == nil || !prev.OperatorLabel || !prev.Active || prev.ClosedAt != nil)
		switch {
		case entry:
			event = operatorEventEntry
			next.EntryAnnouncedAt = timePtr(now)
			next.LastPingAt = timePtr(now)
			// First sight of an old Todo card anchors aging on its last
			// provider update (a state move stamps updatedAt); a label
			// applied while already active starts a fresh window now.
			if prev == nil && !card.UpdatedAt.IsZero() && !card.UpdatedAt.After(now) {
				next.QueuedAt = timePtr(card.UpdatedAt)
			} else {
				next.QueuedAt = timePtr(now)
			}
		case active && prev != nil:
			next.EntryAnnouncedAt = prev.EntryAnnouncedAt
			next.LastPingAt = prev.LastPingAt
			next.QueuedAt = prev.QueuedAt
			if prev.QueuedAt == nil {
				next.QueuedAt = timePtr(now)
			}
			if prev.BoardState != state {
				// The aging clock is "without a state change" — a move
				// resets it, and pings after the new window.
				next.QueuedAt = timePtr(now)
			}
		case !active && prev != nil:
			next.EntryAnnouncedAt = prev.EntryAnnouncedAt
			next.LastPingAt = prev.LastPingAt
			next.QueuedAt = prev.QueuedAt
			next.ClosedAt = prev.ClosedAt
			if prev.Active && prev.ClosedAt == nil {
				event = operatorEventClosure
				next.ClosedAt = timePtr(now)
			}
		case !active && prev == nil:
			// A card that was already Done/Cancel before the watcher first
			// saw it is history, not a fresh closure. Record its terminal
			// state so a later re-open is a new entry episode.
			next.ClosedAt = timePtr(now)
		}

		if event == operatorEventNone && active && prev != nil && prev.EntryAnnouncedAt != nil {
			aging := next.QueuedAt
			lastPing := next.LastPingAt
			if aging != nil && now.Sub(*aging) >= cfg.Aging &&
				(lastPing == nil || now.Sub(*lastPing) >= cfg.Aging) {
				event = operatorEventReping
				next.LastPingAt = timePtr(now)
			}
		}
	}

	if anomaly {
		// Keep the original anchor across ticks; a typed/closed card clears
		// both fields below, so a later regression is a fresh episode.
		if prev != nil && prev.AnomalySince != nil {
			next.AnomalySince = prev.AnomalySince
			next.AnomalyAnnouncedAt = prev.AnomalyAnnouncedAt
		} else if !card.UpdatedAt.IsZero() && !card.UpdatedAt.After(now) {
			next.AnomalySince = timePtr(card.UpdatedAt)
		} else {
			next.AnomalySince = timePtr(now)
		}
		if next.AnomalyAnnouncedAt == nil && next.AnomalySince != nil && now.Sub(*next.AnomalySince) >= cfg.AnomalyGrace {
			event = operatorEventAnomaly
			next.AnomalyAnnouncedAt = timePtr(now)
		}
	}

	if err := saveOperatorState(ctx, pool, next, now); err != nil {
		return operatorEventNone, err
	}

	switch event {
	case operatorEventEntry:
		notifyOperatorf(ctx, pool, "🆕 New operator card — %s\nAsk: %s\n🎫 Ticket: %s",
			operatorCardLabel(card), operatorAsk(card), card.URL)
	case operatorEventReping:
		waited := "a while"
		if next.QueuedAt != nil {
			waited = DurHuman(now.Sub(*next.QueuedAt))
		}
		notifyOperatorf(ctx, pool, "⏳ Operator card waiting — %s: waited %s without a state change — still needs you.\nAsk: %s\n🎫 Ticket: %s",
			operatorCardLabel(card), waited, operatorAsk(card), card.URL)
	case operatorEventClosure:
		notifyOperatorf(ctx, pool, "✅ Operator card closed — %s (%s)\n🎫 Ticket: %s",
			operatorCardLabel(card), state, card.URL)
	case operatorEventAnomaly:
		if anomalyReason == "no-priority" {
			notifyOperatorf(ctx, pool, "⚠️ Operator card anomaly — %s: still in Todo with no priority (Linear priority 0/No priority) — intake normally self-heals this by claiming at the default priority, so the card still sitting here means the intake/sync leg is stalled. Set a priority and check the bridge heartbeat.\n🎫 Ticket: %s",
				operatorCardLabel(card), card.URL)
		} else {
			notifyOperatorf(ctx, pool, "⚠️ Operator card anomaly — %s: in Todo with no queue label (neither `operator` nor `pipeline`/`heal`) — unclaimed and untyped. File it as `operator` or a machine queue label.\n🎫 Ticket: %s",
				operatorCardLabel(card), card.URL)
		}
	}
	return event, nil
}

func loadOperatorState(ctx context.Context, pool *pgxpool.Pool, issueID string) (*operatorQueueState, error) {
	var s operatorQueueState
	err := pool.QueryRow(ctx, `
		SELECT issue_id, issue_key, title, url, board_state,
		       operator_label, pipeline_label, active,
		       queued_at, entry_announced_at, last_ping_at,
		       anomaly_since, anomaly_announced_at, closed_at
		FROM   operator_queue_state
		WHERE  issue_id = $1
	`, issueID).Scan(
		&s.IssueID, &s.IssueKey, &s.Title, &s.URL, &s.BoardState,
		&s.OperatorLabel, &s.PipelineLabel, &s.Active,
		&s.QueuedAt, &s.EntryAnnouncedAt, &s.LastPingAt,
		&s.AnomalySince, &s.AnomalyAnnouncedAt, &s.ClosedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load operator state: %w", err)
	}
	return &s, nil
}

func saveOperatorState(ctx context.Context, pool *pgxpool.Pool, s operatorQueueState, now time.Time) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO operator_queue_state
			(issue_id, issue_key, title, url, board_state,
			 operator_label, pipeline_label, active,
			 queued_at, entry_announced_at, last_ping_at,
			 anomaly_since, anomaly_announced_at, closed_at,
			 last_seen_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $15)
		ON CONFLICT (issue_id) DO UPDATE
		SET issue_key            = EXCLUDED.issue_key,
		    title                = EXCLUDED.title,
		    url                  = EXCLUDED.url,
		    board_state          = EXCLUDED.board_state,
		    operator_label       = EXCLUDED.operator_label,
		    pipeline_label       = EXCLUDED.pipeline_label,
		    active               = EXCLUDED.active,
		    queued_at            = EXCLUDED.queued_at,
		    entry_announced_at   = EXCLUDED.entry_announced_at,
		    last_ping_at         = EXCLUDED.last_ping_at,
		    anomaly_since        = EXCLUDED.anomaly_since,
		    anomaly_announced_at = EXCLUDED.anomaly_announced_at,
		    closed_at            = EXCLUDED.closed_at,
		    last_seen_at         = EXCLUDED.last_seen_at,
		    updated_at           = EXCLUDED.updated_at
	`, s.IssueID, s.IssueKey, s.Title, s.URL, s.BoardState,
		s.OperatorLabel, s.PipelineLabel, s.Active,
		s.QueuedAt, s.EntryAnnouncedAt, s.LastPingAt,
		s.AnomalySince, s.AnomalyAnnouncedAt, s.ClosedAt, now)
	if err != nil {
		return fmt.Errorf("save operator state: %w", err)
	}
	return nil
}

// operatorStateTerminal reports whether a provider workflow state closes the
// human debt. Linear's default vocabulary is Done/Canceled; Cancel is the
// British spelling used by some workspaces, and Duplicate is completion of
// sorts. Everything else is active.
func operatorStateTerminal(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "canceled", "cancelled", "cancel", "duplicate":
		return true
	default:
		return false
	}
}

// operatorCardLabel renders `[MAQ-n] title` without doubling the bracket when
// the board title already carries its identifier.
func operatorCardLabel(card OperatorIssue) string {
	title := strings.TrimSpace(card.Title)
	if strings.HasPrefix(title, "[") {
		return title
	}
	if card.Key != "" {
		return "[" + card.Key + "] " + title
	}
	return title
}

// operatorAsk extracts the card's one-line ask: the first non-empty body
// line (docs/operator-cards.md requires it there), stripped of markdown
// emphasis and an optional `Ask:` label, collapsed to one line and capped.
func operatorAsk(card OperatorIssue) string {
	for _, line := range strings.Split(card.Description, "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		s = strings.TrimSpace(strings.TrimLeft(s, "#>-*_ "))
		if len(s) >= 4 && strings.EqualFold(s[:4], "ask:") {
			s = s[4:]
		}
		s = strings.TrimSpace(strings.Trim(s, "*_ "))
		s = strings.Join(strings.Fields(s), " ")
		if s == "" {
			continue
		}
		if r := []rune(s); len(r) > 200 {
			s = string(r[:197]) + "..."
		}
		return s
	}
	if card.Title != "" {
		return card.Title
	}
	return "see the card"
}

func timePtr(t time.Time) *time.Time { return &t }
