package pipeline

// Bridge intake heartbeat (MAQ-93, root cause D). The intake bridge used to
// leave no queryable trace — claims went to stdout logs only — so every
// validator had to infer bridge health from the board, and any ticket sitting
// in Todo without a task read as a "bridge stall". MAQ-60 (an ADR-0017
// operator card, deliberately without the `pipeline` label) sat in Todo for
// a morning and got reported as an outage; it was the designed resting state.
//
// The heartbeat is the observability half of that fix: RunBridge upserts one
// singleton row per poll (attempt + outcome), and a dispatch-tick pass turns
// staleness into exactly one 🆘 per stall episode on the Pipeline topic.
// A real stall (dead bridge goroutine, Linear outage, claim tx loop) and the
// designed skip (operator card in Todo) become distinguishable in one query.

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BridgeHeartbeat is the read model of the singleton heartbeat row — what
// a stall diagnosis (and a future dashboard view) needs.
type BridgeHeartbeat struct {
	Provider        string
	PollInterval    time.Duration
	LastPollAt      *time.Time
	BornAt          *time.Time
	LastOKAt        *time.Time
	IssuesSeen      int
	ClaimsTotal     int64
	LastError       *string
	LastErrorAt     *time.Time
	StallNotifiedAt *time.Time
	// ADR-0023 admission counters: written every promoteBacklog pass even
	// when MAQUINISTA_PROMOTE is off, so starvation is a fact not an
	// observation. HoldReason is one of the PromoteHold* constants;
	// not_runnable separates an unfit Backlog from genuine starvation
	// (MAQ-482).
	PromoteCandidates         int
	PromotePromoted           int
	PromoteFreeSlots          int
	PromoteHoldReason         string
	PromoteAlarmAt            *time.Time
	PromoteNoCandidatesSince  *time.Time
}

// BridgeStallBound is the staleness bound for a bridge polling every
// interval: three missed polls with a 10m floor. Three polls ride out a
// transient provider blip; the floor keeps a fast-polling bridge from
// alarming on one bad minute. Exported: the alarm pass re-derives it from
// the heartbeat row's own recorded interval (the claim SQL computes the
// same GREATEST inline), so the bound always matches the bridge's running
// config — a documented MAQUINISTA_TICKETS_POLL of 5m gets 15m, never the
// 10m default floor.
func BridgeStallBound(interval time.Duration) time.Duration {
	bound := 3 * interval
	if bound < 10*time.Minute {
		bound = 10 * time.Minute
	}
	return bound
}

// bridgePollStart records that a tick was ATTEMPTED. Runs before the claim,
// so an outcome write that never lands (tick hangs, process dies) still
// advances the attempt signal — the row says a poller is alive even when the
// outcome write never lands. The attempt signal is diagnostic only: the
// stall anchor is last_ok_at / born_at, never the refreshed last_poll_at
// (see bridgeStallClaimSQL — anchoring staleness on a value that advances
// every attempt would keep a live, always-failing bridge forever fresh).
// On first insert it stamps born_at, the row's birth; the ON CONFLICT arm
// deliberately leaves born_at alone so it stays immutable.
func bridgePollStart(ctx context.Context, pool *pgxpool.Pool) {
	_, err := pool.Exec(ctx, `
		INSERT INTO bridge_heartbeat (id, born_at, last_poll_at, updated_at)
		VALUES (1, NOW(), NOW(), NOW())
		ON CONFLICT (id) DO UPDATE
		SET last_poll_at = NOW(), updated_at = NOW()`)
	if err != nil {
		log.Printf("pipeline: heartbeat: poll start: %v", err)
	}
}

// recordBridgeTick writes one tick's outcome. provider/interval ride every
// record so the row always reflects the running bridge's config; claimed
// accumulates; a failed tick keeps the previous last_ok_at (that staleness
// is the point) and overwrites the error diagnosis.
func recordBridgeTick(ctx context.Context, pool *pgxpool.Pool, provider string, interval time.Duration, seen, claimed int, tickErr error) {
	var lastErr *string
	if tickErr != nil {
		s := tickErr.Error()
		if len(s) > 500 {
			s = s[:500]
		}
		lastErr = &s
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO bridge_heartbeat
			(id, provider, poll_interval, born_at, last_poll_at, last_ok_at, issues_seen,
				 claims_total, last_error, last_error_at, updated_at)
		VALUES
			(1, $1, $2, NOW(), NOW(),
			 CASE WHEN $5::boolean THEN NOW() END,
			 $3,
			 $4,
			 CASE WHEN $5::boolean THEN NULL ELSE $6 END,
			 CASE WHEN $5::boolean THEN NULL ELSE NOW() END,
			 NOW())
		ON CONFLICT (id) DO UPDATE
		SET provider      = $1,
		    poll_interval = $2,
		    last_ok_at    = CASE WHEN $5::boolean THEN NOW() ELSE bridge_heartbeat.last_ok_at END,
		    issues_seen   = CASE WHEN $5::boolean THEN $3 ELSE bridge_heartbeat.issues_seen END,
		    claims_total  = bridge_heartbeat.claims_total + $4,
		    last_error    = CASE WHEN $5::boolean THEN NULL ELSE $6 END,
		    last_error_at = CASE WHEN $5::boolean THEN NULL ELSE NOW() END,
		    updated_at    = NOW()`,
		provider, int64(interval/time.Second), seen, claimed, tickErr == nil, lastErr)
	if err != nil {
		log.Printf("pipeline: heartbeat: tick outcome: %v", err)
	}
}

// readBridgeHeartbeat is intentionally absent: the alarm pass reads the
// row through the guarded claim below (staleness decided in SQL), and the
// future dashboard/OC-3 read can select the singleton directly.

// bridgeStallClaimSQL claims the stall alarm in one guarded statement: only
// a heartbeat stale past the bound whose anchor is NEWER than the last
// notification returns a row (and stamps stall_notified_at) — the single
// winner of the race posts the 🆘. The bound is derived IN SQL from the row's
// own poll_interval — GREATEST(3× interval, 600s floor), the same formula as
// BridgeStallBound — so the alarm tracks the bridge's actual running config
// (MAQUINISTA_TICKETS_POLL), not a compile-time default.
//
// The staleness anchor is COALESCE(last_ok_at, born_at), never the refreshed
// last_poll_at: last_poll_at advances on every attempted tick, so anchoring
// on it would keep a live bridge that fails every fetch (bad token from
// boot, egress blocked) perpetually fresh — up and blind, never alarming,
// contradicting the migration's written contract. born_at is stamped once at
// row birth, so the never-succeeded bridge goes stale per the bound measured
// from birth (TestBridgeStallAlarm_NeverOK pins the live-failing shape); a
// bridge with at least one success anchors on last_ok_at, which failing
// ticks leave untouched. Re-arm is the anchor advancing past the
// notification: a fresh successful poll ends the episode, so a continuing
// outage — never-ok included, whose anchor is the immutable birth — stays
// one note, while recover→stall-along fires fresh.
const bridgeStallClaimSQL = `
UPDATE bridge_heartbeat
SET    stall_notified_at = NOW()
WHERE  id = 1
  AND  NOW() - COALESCE(last_ok_at, born_at) > make_interval(secs => GREATEST(3 * poll_interval, 600))
  AND  (stall_notified_at IS NULL
        OR stall_notified_at < COALESCE(last_ok_at, born_at))
RETURNING provider, poll_interval, born_at, last_poll_at, last_ok_at, issues_seen,
          claims_total, last_error, last_error_at`

// bridgeLivenessPass is the bridge's stall belt: one 🆘 per stall episode on
// the Pipeline topic, exactly once (the claim UPDATE above is the guard).
// Runs on every dispatch tick like the other belts; a disabled bridge (no
// heartbeat row) is a no-op. Notify-only by design — restarting the
// orchestrator is operator work, the belt exists so a dead bridge is LOUD
// instead of a Todo column that "looks stalled".
func bridgeLivenessPass(ctx context.Context, pool *pgxpool.Pool) error {
	var h BridgeHeartbeat
	var interval int64
	err := pool.QueryRow(ctx, bridgeStallClaimSQL).Scan(
		&h.Provider, &interval, &h.BornAt, &h.LastPollAt, &h.LastOKAt, &h.IssuesSeen,
		&h.ClaimsTotal, &h.LastError, &h.LastErrorAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // healthy, or the bridge is disabled (no heartbeat row)
		}
		return err
	}
	h.PollInterval = time.Duration(interval) * time.Second
	bound := BridgeStallBound(h.PollInterval)
	log.Printf("pipeline: bridge: stall alarm: provider %s stale past %s (born %v, last ok %v, last poll %v, last error %v at %v)",
		h.Provider, bound, h.BornAt, h.LastOKAt, h.LastPollAt, h.LastError, h.LastErrorAt)
	detail := ""
	if h.LastError != nil {
		detail = ", last error " + *h.LastError
	}
	lastOKs := "never"
	if h.LastOKAt != nil {
		lastOKs = h.LastOKAt.UTC().Format(time.RFC3339)
	}
	Notifyf(ctx, pool,
		"🆘 Ticket bridge stalled — no successful intake poll in over %s (provider %s, last ok %s%s). Pipeline tickets are not being claimed — check the orchestrator logs. Note: intake claims `Todo`+`pipeline` issues only; an `operator` card sitting in Todo is the designed resting state, never a stall.",
		DurHuman(bound), h.Provider, lastOKs, detail)
	return nil
}
