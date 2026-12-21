package pipeline

// Daemon-native human-decision loop (MAQ-432). The pipeline's pending_approval
// tickets used to depend on external crons on playa (maq-decisao-humana and
// its vigia siblings) polling Linear/Telegram. This file absorbs the two
// duties into the orchestrator daemon's native job runner:
//
//   - poll ticket comments for approve/reject/reround decisions on
//     ready_to_merge and pending_approval tasks (CommentApprovalsOnce —
//     extended with reject and reround by MAQ-432); and
//   - watch pending_approval tasks that have waited past the aging window with
//     no human decision, emitting one reminder per waiting episode on the
//     Pipeline topic (the in-daemon replacement for the external vigia).
//
// The external cron remains a graceful fallback only: the native job writes a
// heartbeat row (internal/nativejobs) and the fallback should act only when
// that heartbeat is stale or MAQUINISTA_NATIVE_CRONS=off. Every transition
// here is still guarded by its own single-writer transaction. The aging
// reminder's claim is additionally backed by a partial unique index, so
// overlapping fallback ticks cannot both notify.

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DecisionPollEnv overrides the decision poll cadence.
	DecisionPollEnv = "MAQUINISTA_DECISION_POLL"
	// DecisionPollEnvPlural is accepted as an alias for operators who name
	// the family of decision crons rather than the single job.
	DecisionPollEnvPlural = "MAQUINISTA_DECISIONS_POLL"
	// DecisionAgingEnv overrides how long a pending_approval task waits
	// before the one-per-episode human-decision reminder fires.
	DecisionAgingEnv = "MAQUINISTA_DECISION_AGING"

	// DefaultDecisionPollInterval is the internal decision poll cadence.
	DefaultDecisionPollInterval = 10 * time.Second
	// DefaultDecisionAging is deliberately wide: a parked task is the
	// designed resting state while a human is deciding; the reminder exists
	// so a forgotten park cannot sit silently forever.
	DefaultDecisionAging = 24 * time.Hour

	// decisionReminderKind stamps the task_context dedup marker for the
	// pending-approval aging reminder (same anchor pattern as readynopr).
	decisionReminderKind = "decisionreminder"
)

// DecisionPollIntervalFromEnv resolves the decision loop cadence. An invalid
// value logs loudly and falls back to the default rather than wedging.
func DecisionPollIntervalFromEnv() time.Duration {
	for _, name := range []string{DecisionPollEnv, DecisionPollEnvPlural} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d > 0 {
				return d
			}
			log.Printf("pipeline: invalid %s %q — using %s", name, v, DefaultDecisionPollInterval)
			return DefaultDecisionPollInterval
		}
	}
	return DefaultDecisionPollInterval
}

// DecisionAgingFromEnv resolves the pending-approval aging window.
func DecisionAgingFromEnv() time.Duration {
	v := strings.TrimSpace(os.Getenv(DecisionAgingEnv))
	if v == "" {
		return DefaultDecisionAging
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("pipeline: invalid %s %q — using %s", DecisionAgingEnv, v, DefaultDecisionAging)
		return DefaultDecisionAging
	}
	return d
}

// DecisionPollResult is one decision-loop tick's observable outcome.
type DecisionPollResult struct {
	Processed int // decision comments consumed (approve/reject/reround)
	Reminded  int // pending_approval tasks reminded this tick
}

// PendingApprovalAgingPass emits exactly one reminder per pending_approval
// waiting episode once the task has waited longer than aging without a human
// decision. The anchor is the task's status_since (the wait episode start);
// the marker INSERT of the anchor text is the exactly-once claim, made atomic
// by uq_context_decisionreminder (task_id, content) — matching the ready-no-pr
// belt. Notify-only: the human decision itself is still recorded via
// approve/reject.
func PendingApprovalAgingPass(ctx context.Context, pool *pgxpool.Pool, aging time.Duration) (int, error) {
	if aging <= 0 {
		aging = DefaultDecisionAging
	}
	rows, err := pool.Query(ctx, `
		WITH waiting AS (
			SELECT t.id, COALESCE(t.status_since, t.created_at) AS anchor
			FROM   tasks t
			WHERE  t.status = 'pending_approval'
		)
		SELECT id, anchor::text
		FROM   waiting
		WHERE  NOW() - anchor > make_interval(secs => $1)
		  AND  NOT EXISTS (
		         SELECT 1 FROM task_context m
		         WHERE m.task_id = waiting.id
		           AND m.kind = $2
		           AND m.content = waiting.anchor::text)
	`, aging.Seconds(), decisionReminderKind)
	if err != nil {
		return 0, err
	}
	type candidate struct{ id, anchor string }
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.anchor); err != nil {
			rows.Close()
			return 0, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	reminded := 0
	for _, c := range cands {
		tag, err := pool.Exec(ctx, `
			INSERT INTO task_context (task_id, kind, content)
			VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING
		`, c.id, decisionReminderKind, c.anchor)
		if err != nil {
			return reminded, err
		}
		if tag.RowsAffected() == 0 {
			continue // another tick/pass claimed this episode's reminder
		}
		reminded++
		NotifyTaskf(ctx, pool, c.id,
			"⏳ Human decision pending — %s: waiting %s for approve/reject with no decision recorded. Reply `approve <task-id>` / `reject <task-id> <reason>` in Telegram, comment `approve` or `reject` on the ticket/PR, or run `./maquinista approve %s` / `./maquinista reject %s`. This reminder fires once per waiting episode.",
			TaskTitle(ctx, pool, c.id), DurHuman(aging), shortTaskID(c.id), shortTaskID(c.id))
		log.Printf("pipeline: decision reminder: task %s waiting since %s", c.id, c.anchor)
	}
	return reminded, nil
}

// DecisionPollOnce is one tick of the daemon-native decision job: consume
// human approve/reject/reround comments from the ticket provider, then remind
// any pending_approval task that has waited past the aging window. A missing
// provider (or one without CommentFetcher) simply skips the comment leg — the
// aging reminder still runs.
func DecisionPollOnce(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, ca CommentApprover, aging time.Duration) (DecisionPollResult, error) {
	var res DecisionPollResult
	var commentErr error
	if prov != nil {
		n, err := CommentApprovalsOnce(ctx, pool, prov, teamID, ca)
		if err != nil {
			// A ticket/comment outage must not silence the independent aging
			// reminder: run it below, then return both outcomes to the caller.
			commentErr = err
		} else {
			res.Processed = n
		}
	}
	reminded, agingErr := PendingApprovalAgingPass(ctx, pool, aging)
	res.Reminded = reminded
	return res, errors.Join(commentErr, agingErr)
}

// RunDecisionPoll is the standalone loop form (kept for CLIs/tests and for
// callers that do not use the native job runner). The daemon uses
// internal/nativejobs so its heartbeat is recorded per tick.
func RunDecisionPoll(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, ca CommentApprover, interval, aging time.Duration) error {
	if interval <= 0 {
		interval = DefaultDecisionPollInterval
	}
	if aging <= 0 {
		aging = DefaultDecisionAging
	}
	tick := func() {
		res, err := DecisionPollOnce(ctx, pool, prov, teamID, ca, aging)
		if err != nil {
			log.Printf("pipeline: decision poll tick: %v", err)
			return
		}
		if res.Processed > 0 || res.Reminded > 0 {
			log.Printf("pipeline: decision poll: processed %d decision comment(s), reminded %d waiting task(s)",
				res.Processed, res.Reminded)
		}
	}
	tick()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			tick()
		}
	}
}
