package pipeline

// Backlog admission (ADR-0023 M0). The bridge tick claims Todo first, then
// refills Backlog through the same capacity accounting the sandbox motor
// enforces. Promotion is a board WRITE, so it is behind MAQUINISTA_PROMOTE
// (default off) and logged with actor=engine in the `promotions` table. With
// the flag off the pass still snapshots candidates/slots/hold reason on the
// bridge heartbeat — starvation is observable on day one without moving a
// single card. The starvation NOTE follows the board-write switch: it must
// not fire on a deployment that never opted into promotion (M0 behavior is
// identical; only the counters are new).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultPromoteInterval     = 60 * time.Second
	promoteIntervalFloor       = 30 * time.Second
	defaultPromoteBurstCap     = 3
	defaultPromoteRepeatWindow = 24 * time.Hour
	defaultPromoteIdleFill     = 30 * time.Minute
	defaultPromoteAlarm        = 2 * time.Hour
	defaultPromoteMaxLive      = 8
	// defaultPromoteHoldAnnounce is the ADR-0023 24h convention applied to
	// the leg-path hold: a persistent hold is re-announced, never silently
	// renewed.
	defaultPromoteHoldAnnounce = 24 * time.Hour

	// defaultInflightFallbackWindow is the deploy-transition window in which
	// admission may still use MAX(db, board) (G8/MAQ-483). Outside that short
	// window the DB is the single source; the old MAX guess is retired.
	defaultInflightFallbackWindow = 10 * time.Minute

	// TodoStateName is the board state intake claims (ADR-0005). Promotion
	// is Backlog -> Todo; the task row is minted by the next claimReady tick.
	TodoStateName = "Todo"
	// BacklogStateName is the parking/refill lane ADR-0023 reads.
	BacklogStateName = "Backlog"

	// Hold reasons recorded on bridge_heartbeat.promote_hold_reason. The set
	// is closed (ADR-0023 Layer 3) so a dashboard can render it without
	// guessing.
	PromoteHoldNoCandidates = "no_candidates"
	PromoteHoldLegPath      = "leg_path_hold"
	PromoteHoldRepeatWindow = "repeat_window"
	PromoteHoldNoCapacity   = "no_capacity"
	// PromoteHoldNotRunnable names the stalled-because-unfit case: the
	// Backlog has p1/p2 (or idle-eligible p3) cards, but every one failed the
	// engine's readiness validator. It is deliberately distinct from
	// no_candidates so a starved board is not confused with a board full of
	// title-only cards (MAQ-482).
	PromoteHoldNotRunnable = "not_runnable"
	// ADR-0033 G2 chain-edge holds. A card whose native `blocked by` set is
	// not satisfied never moves; an unreadable graph holds everything.
	PromoteHoldBlocked              = "blocked"
	PromoteHoldRelationsUnavailable = "relations_unavailable"
	PromoteHoldBlockerCanceled      = "blocker_canceled"
	PromoteHoldBlockedCycle         = "blocked_cycle"
	PromoteHoldBlockedUnknown       = "blocked_unknown"
)

// legPathParkCauses is the engine-native park-reason set the leg-path hold
// reads. These are causes written by the motor's own freeze/egress/prompt
// paths (task_context.cause), not words copied from a Linear card. A recent
// p1/p2 Needs Human task carrying one of these means the spawn substrate —
// prompt delivery, guest boot, the freeze watchdog, or upstream egress — is
// unhealthy, so admitting more work would only feed the failure.
var legPathParkCauses = []string{
	CauseFirstTokenStall, // prompt submitted, guest never started
	CausePromptParked,    // prompt text parked, submit never landed
	CauseTrueFreeze,      // freeze watchdog retired a silent leg
	CauseEgressLoss,      // upstream model egress lost
	CauseLLMError,        // terminal model/provider error
}

// PromoteConfig is the MAQUINISTA_PROMOTE_* contract (ADR-0023). Zero values
// are deliberately meaningful for BurstCap / IdleFill (no admission / idle
// fill off); FromEnv supplies the documented defaults.
type PromoteConfig struct {
	Enabled      bool
	Interval     time.Duration
	BurstCap     int
	RepeatWindow time.Duration
	DryRun       bool
	IdleFill     time.Duration
	Alarm        time.Duration
	MaxLive      int
	// ForceLegPath is the explicit operator override for the engine-native
	// leg-path hold (the script's --force equivalent). It is logged on every
	// pass in which it bypasses a hold; it never disables the other holds.
	ForceLegPath bool
	// InflightFallback is the deploy-transition window after process start in
	// which promotion still takes MAX(db, board) for inflight (G8/MAQ-483).
	// Zero disables the fallback. Normal operation always uses the engine's
	// tasks rows — a hand-moved ghost can never inflate the burst cap or
	// idle-fill again.
	InflightFallback time.Duration
}

// LegLister is the engine-native capacity source: the same live-leg
// enumeration vm_hibernate uses to enforce SANDBOX_MAX_VMS. The cmd layer
// wires the sandbox provider here. Nil falls back to the daemon's own agents
// table (never ps, never the board) so the pass still works on the tmux
// substrate and during a deploy transition.
type LegLister interface {
	LiveLegs() ([]string, error)
}

// PromoteResult is one pass's counters for the bridge heartbeat. It is
// returned even when the flag is off (Promoted stays 0).
type PromoteResult struct {
	Candidates        int
	Promoted          int
	Planned           int // dry-run decisions (never written)
	FreeSlots         int
	HoldReason        string
	HoldOverridden    bool // leg-path hold detected and explicitly bypassed
	IntakeEmptySince  *time.Time
	NoCandidatesSince *time.Time

	// ADR-0033 chain-edge counters (migration 075). They are overwritten
	// every pass like the ADR-0023 counters; a nonzero RelationsUnavailable
	// means the pass failed closed and promoted nothing.
	Blocked              int
	RelationsUnavailable int
	BlockerCanceled      int
	BlockedCycle         int
	BlockedUnknown       int
}

// PromoteConfigFromEnv reads the ADR-0023 knob set. An invalid value is
// logged and replaced with its default; a present-but-false flag is off.
func PromoteConfigFromEnv() PromoteConfig {
	c := PromoteConfig{
		Enabled:          envTruthy("MAQUINISTA_PROMOTE"),
		Interval:         promoteDurationEnv("MAQUINISTA_PROMOTE_INTERVAL", defaultPromoteInterval, promoteIntervalFloor),
		BurstCap:         promoteIntEnv("MAQUINISTA_PROMOTE_BURST_CAP", defaultPromoteBurstCap),
		RepeatWindow:     promoteDurationEnv("MAQUINISTA_PROMOTE_REPEAT_WINDOW", defaultPromoteRepeatWindow, 0),
		DryRun:           envTruthy("MAQUINISTA_PROMOTE_DRY_RUN"),
		IdleFill:         promoteDurationEnvAllowZero("MAQUINISTA_PROMOTE_IDLE_FILL", defaultPromoteIdleFill),
		Alarm:            promoteDurationEnvAllowZero("MAQUINISTA_PROMOTE_ALARM", defaultPromoteAlarm),
		MaxLive:          promoteMaxLiveEnv(),
		ForceLegPath:     envTruthy("MAQUINISTA_PROMOTE_FORCE_LEG_PATH") || envTruthy("MAQUINISTA_PROMOTE_FORCE"),
		InflightFallback: promoteDurationEnvAllowZero("MAQUINISTA_INFLIGHT_FALLBACK_WINDOW", defaultInflightFallbackWindow),
	}
	return c
}

func envTruthy(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func promoteDurationEnv(name string, def, floor time.Duration) time.Duration {
	d := durationEnv(name, def)
	if floor > 0 && d < floor {
		log.Printf("pipeline: %s %s is below the %s floor — using %s", name, d, floor, floor)
		return floor
	}
	return d
}

// promoteDurationEnvAllowZero is durationEnv but treats an explicit "0" as
// "disabled" rather than a typo (MAQUINISTA_PROMOTE_IDLE_FILL=0 is the
// documented off switch).
func promoteDurationEnvAllowZero(name string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		log.Printf("pipeline: invalid %s %q — using %s", name, raw, def)
		return def
	}
	return d
}

func promoteIntEnv(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		log.Printf("pipeline: invalid %s %q — using %d", name, raw, def)
		return def
	}
	return n
}

func promoteMaxLiveEnv() int {
	for _, name := range []string{"SANDBOX_MAX_VMS", "MAQUINISTA_SANDBOX_MAX_LIVE_VMS"} {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			log.Printf("pipeline: invalid %s %q — ignoring", name, raw)
			continue
		}
		return n
	}
	return defaultPromoteMaxLive
}

func (c PromoteConfig) effectiveInterval() time.Duration {
	if c.Interval <= 0 {
		return defaultPromoteInterval
	}
	if c.Interval < promoteIntervalFloor {
		return promoteIntervalFloor
	}
	return c.Interval
}

// BacklogSpecReady is the boolean form of the engine-owned readiness gate.
// ValidateBacklogIssue owns the policy (MAQ-482): Problem / Acceptance
// criteria / Out of scope plus the ~500-character floor, identical to the
// retired external promoter gate. Kept as a boolean for callers/tests that
// only need the decision.
func BacklogSpecReady(iss Issue) bool {
	return ValidateBacklogIssue(iss) == nil
}

// promoteLockKey is the singleton advisory-lock key for the admission pass
// (ADR-0026 ST-02's single-writer rule, already needed by ADR-0023 M0). The
// lock is session-scoped and released explicitly; a dead daemon drops it with
// its connection.
const promoteLockKey int64 = 0x4d41512d50524f4d // "MAQ-PROM"

// promoteBacklog is one admission pass. It runs immediately after claimReady
// in the bridge tick. intakeSeen is the claimable queue size claimReady just
// observed (the cost guard: a non-empty intake means this tick has nothing to
// refill). Even with the flag off it snapshots counters and returns them for
// the heartbeat.
func promoteBacklog(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, cfg TicketsConfig, intakeSeen int, now time.Time) (PromoteResult, error) {
	p := cfg.Promote
	res := PromoteResult{}

	// The idle-fill anchor and the starvation episode anchor live on the
	// heartbeat row. Read them before deciding whether this pass can promote.
	var priorEmpty, priorNoCandidates *time.Time
	_ = pool.QueryRow(ctx, `
		SELECT promote_intake_empty_since, promote_no_candidates_since
		FROM   bridge_heartbeat WHERE id = 1`).Scan(&priorEmpty, &priorNoCandidates)

	if intakeSeen > 0 {
		priorEmpty = nil
	} else if priorEmpty == nil {
		t := now
		priorEmpty = &t
	}
	res.IntakeEmptySince = priorEmpty

	free, err := engineFreeSlots(ctx, pool, cfg, now)
	if err != nil {
		return res, fmt.Errorf("promotion capacity: %w", err)
	}
	res.FreeSlots = free

	// The leg-path guard reads the motor's own park ledger (task_context
	// causes written by the freeze/egress/prompt paths), never Linear prose.
	// A recent p1/p2 Needs Human task parked by one of those paths means the
	// spawn substrate is unhealthy, so admitting more work would only feed
	// the failure. The hold clears automatically when the parked task leaves
	// Needs Human; the explicit env override is logged, never silent.
	evidence, err := legPathHoldEvidence(ctx, pool)
	if err != nil {
		log.Printf("pipeline: promotion: leg-path hold probe: %v", err)
	} else if evidence.Held {
		res.HoldReason = PromoteHoldLegPath
		if !p.ForceLegPath {
			return res, nil
		}
		res.HoldOverridden = true
		res.HoldReason = ""
		log.Printf("pipeline: promotion: leg-path hold OVERRIDDEN by MAQUINISTA_PROMOTE_FORCE_LEG_PATH — %s", evidence.summary())
	}

	// Cost guard (ADR-0023 Layer 1.4): claim first, refill later. A tick with
	// claimable intake already has work; do not pay for a Backlog read.
	if intakeSeen > 0 {
		return res, nil
	}

	if p.MaxLive <= 0 || free <= 0 || p.BurstCap <= 0 {
		res.HoldReason = PromoteHoldNoCapacity
		return res, nil
	}

	// ADR-0023 Layer 1.5 / G8: free is the motor's raw slot count; work
	// queued for a leg that is not live yet is inflight and must be
	// subtracted before this pass can spend the same slot. Inflight is an
	// engine DB fact (tasks rows), never a board card count; the old
	// MAX(db, board) survived only inside the deploy-transition fallback
	// below.
	inflight, err := admissionInflight(ctx, pool)
	if err != nil {
		return res, fmt.Errorf("promotion inflight: %w", err)
	}
	if fb, ok := deployInflightFallback(ctx, prov, cfg.TeamID, inflight, p.InflightFallback, processStartedAt, now); ok {
		inflight = fb
	}
	limit := free - inflight
	if limit <= 0 {
		res.HoldReason = PromoteHoldNoCapacity
		return res, nil
	}
	if p.BurstCap < limit {
		limit = p.BurstCap
	}

	// One writer at a time across bridge replicas. Counters-only (flag off)
	// passes read without the lock; a writer acquires it before the candidate
	// snapshot so two replicas cannot both spend the same slot.
	if p.Enabled && !p.DryRun {
		conn, ok, lerr := tryPromoteLock(ctx, pool)
		if lerr != nil {
			return res, fmt.Errorf("promotion lock: %w", lerr)
		}
		if !ok {
			log.Printf("pipeline: promotion: another pass holds the admission lock — skipping this tick")
			return res, nil
		}
		// Advisory locks are session-scoped: keep the acquired connection for
		// the whole write decision and unlock on THAT session. A pooled
		// QueryRow/Exec pair can land on different connections and leak the
		// lock until the process exits.
		defer unlockPromote(context.Background(), conn)
	}

	all, err := prov.BacklogIssues(ctx, cfg.TeamID)
	if err != nil {
		return res, fmt.Errorf("fetching Backlog issues: %w", err)
	}

	var primary, p3 []Issue
	notRunnablePrimary, notRunnableP3 := 0, 0
	eligible := make([]Issue, 0, len(all))
	for _, iss := range all {
		if !iss.HasLabel(PipelineLabelName) {
			continue
		}
		// p1/p2 are always in the lane; p3 enters only under idle fill, but
		// validate it now so the hold reason can name unfit p3 work too.
		if iss.Priority != 1 && iss.Priority != 2 && iss.Priority != 3 {
			continue
		}
		if err := ValidateBacklogIssue(iss); err != nil {
			log.Printf("pipeline: promotion: backlog validator rejected %s (%s): %v", iss.Key, iss.Title, err)
			if iss.Priority == 3 {
				notRunnableP3++
			} else {
				notRunnablePrimary++
			}
			continue
		}
		eligible = append(eligible, iss)
	}

	// ADR-0033 G2: the chain edge is read before any card is chosen. The
	// gate fails closed — an unreadable relation graph promotes NOTHING and
	// says so explicitly, never interpreting a failed read as "unblocked".
	verdicts, blockCounts, berr := blockedVerdicts(ctx, pool, prov, eligible)
	res.Blocked = blockCounts.Blocked
	res.RelationsUnavailable = blockCounts.RelationsUnavailable
	res.BlockerCanceled = blockCounts.BlockerCanceled
	res.BlockedCycle = blockCounts.BlockedCycle
	res.BlockedUnknown = blockCounts.BlockedUnknown
	if berr != nil {
		res.HoldReason = PromoteHoldRelationsUnavailable
		res.Candidates = len(eligible)
		log.Printf("pipeline: promotion: chain guard failed CLOSED — no card is promotable this tick: %v", berr)
		return res, nil
	}

	var primary, p3 []Issue
	for _, iss := range eligible {
		if verdicts[iss.ID] != "" {
			continue
		}
		switch iss.Priority {
		case 1, 2:
			primary = append(primary, iss)
		case 3:
			p3 = append(p3, iss)
		}
	}
	sortBacklog(primary)
	sortBacklog(p3)
	rawPrimary, rawP3 := len(primary), len(p3)

	repeated, err := recentlyPromoted(ctx, pool, now.Add(-p.RepeatWindow))
	if err != nil {
		return res, fmt.Errorf("reading promotion repeat window: %w", err)
	}
	primary = withoutPromoted(primary, repeated)
	p3 = withoutPromoted(p3, repeated)

	res.Candidates = rawPrimary
	idleFill := p.IdleFill > 0 && priorEmpty != nil && now.Sub(*priorEmpty) >= p.IdleFill
	if idleFill {
		res.Candidates += rawP3
	}

	chosen := make([]Issue, 0, limit)
	for _, iss := range primary {
		if len(chosen) >= limit {
			break
		}
		chosen = append(chosen, iss)
	}
	// Layer 2: idle-fill admits exactly the OLDEST p3 into a slot left
	// after the p1/p2 pass, and only after the claimable intake has been
	// empty long enough. One per pass keeps the p3 shelf from being dumped
	// at once; the next idle tick can take the next oldest. p4/p0 never
	// enter this lane; p3 is the floor.
	if idleFill && len(p3) > 0 && len(chosen) < limit {
		chosen = append(chosen, p3[0])
	}

	if len(chosen) == 0 {
		repeatHeld := rawPrimary > 0 || (idleFill && rawP3 > 0)
		notRunnable := notRunnablePrimary > 0 || (idleFill && notRunnableP3 > 0)
		switch {
		case repeatHeld:
			res.HoldReason = PromoteHoldRepeatWindow
		case notRunnable:
			// There was work in the lane, but none of it carried a runnable
			// spec. This is a board-quality stall, not starvation.
			res.HoldReason = PromoteHoldNotRunnable
		case rawPrimary == 0 && rawP3 == 0 && blockCounts.any():
			// Every otherwise-eligible card was held by its chain edge. Name
			// the loudest blocked reason so the heartbeat is actionable.
			res.HoldReason = blockCounts.holdReason()
		default:
			// Nothing in the p1/p2 lane (and no idle-eligible p3): genuine
			// starvation. A p3 still inside the idle window is the same fact.
			res.HoldReason = PromoteHoldNoCandidates
		}
	}

	if res.HoldReason == PromoteHoldNoCandidates && free > 0 {
		if priorNoCandidates == nil {
			t := now
			priorNoCandidates = &t
		}
		res.NoCandidatesSince = priorNoCandidates
	}

	if len(chosen) == 0 {
		return res, nil
	}

	if !p.Enabled || p.DryRun {
		ids := make([]string, 0, len(chosen))
		for _, iss := range chosen {
			ids = append(ids, iss.Key)
		}
		if p.DryRun {
			res.Planned = len(chosen)
			log.Printf("pipeline: promotion: DRY RUN would promote %d/%d candidate(s) [%s] — free_slots=%d burst_cap=%d idle_fill=%v",
				len(chosen), res.Candidates, strings.Join(ids, ", "), free, p.BurstCap, idleFill)
		}
		return res, nil
	}

	for _, iss := range chosen {
		reason := fmt.Sprintf("priority p%d, ready spec, free_slots=%d", iss.Priority, free)
		if idleFill && iss.Priority == 3 {
			reason = fmt.Sprintf("idle-fill p3 after %s empty intake, ready spec, free_slots=%d", p.IdleFill, free)
		}
		if err := prov.PromoteIssue(ctx, iss.ID, TodoStateName); err != nil {
			log.Printf("pipeline: promotion: %s (%s) Backlog→Todo failed: %v", iss.Key, iss.ID, err)
			if errors.Is(err, ErrUnsupported) {
				return res, err
			}
			continue
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO promotions (issue_id, issue_key, from_state, to_state, priority, reason, actor)
			VALUES ($1, $2, $3, $4, $5, $6, 'engine')`,
			iss.ID, iss.Key, BacklogStateName, TodoStateName, iss.Priority, reason,
		); err != nil {
			log.Printf("pipeline: promotion: %s (%s) moved but audit insert failed: %v", iss.Key, iss.ID, err)
		}
		res.Promoted++
		log.Printf("pipeline: promotion: %s (%s) Backlog→Todo — %s", iss.Key, iss.Title, reason)
	}
	return res, nil
}

func sortBacklog(issues []Issue) {
	sort.SliceStable(issues, func(i, j int) bool {
		a, b := issues[i], issues[j]
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		at, bt := a.CreatedAt, b.CreatedAt
		if at.IsZero() {
			at = a.UpdatedAt
		}
		if bt.IsZero() {
			bt = b.UpdatedAt
		}
		if !at.Equal(bt) {
			return at.Before(bt)
		}
		return a.Key < b.Key
	})
}

func withoutPromoted(issues []Issue, promoted map[string]bool) []Issue {
	if len(promoted) == 0 {
		return issues
	}
	out := issues[:0]
	for _, iss := range issues {
		if !promoted[iss.ID] {
			out = append(out, iss)
		}
	}
	return out
}

// recentlyPromoted returns every issue id promoted inside window. The table
// is small (a handful of rows per day); the map keeps the decision in Go where
// the hold reason is computed.
func recentlyPromoted(ctx context.Context, pool *pgxpool.Pool, since time.Time) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT issue_id FROM promotions WHERE promoted_at > $1`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func tryPromoteLock(ctx context.Context, pool *pgxpool.Pool) (*pgxpool.Conn, bool, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, promoteLockKey).Scan(&ok); err != nil {
		conn.Release()
		return nil, false, err
	}
	if !ok {
		conn.Release()
		return nil, false, nil
	}
	return conn, true, nil
}

func unlockPromote(ctx context.Context, conn *pgxpool.Conn) {
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, promoteLockKey); err != nil {
		log.Printf("pipeline: promotion: release admission lock: %v", err)
	}
	conn.Release()
}

// engineFreeSlots computes free = max live VMs - live legs. Live legs come
// from the sandbox provider's own enumeration (the same source vm_hibernate
// evicts against). If the backend cannot enumerate (tmux, or a deploy
// transition where the provider handle is not wired), fall back to the
// daemon's agents table — an engine-owned fact, never ps or the board.
// Ready-but-not-yet-running work is inflight and is subtracted separately by
// the admission decision (admissionInflight), not from this reported slot count.
func engineFreeSlots(ctx context.Context, pool *pgxpool.Pool, cfg TicketsConfig, now time.Time) (int, error) {
	maxLive := cfg.Promote.MaxLive
	if maxLive <= 0 {
		return 0, nil
	}

	live := -1
	if cfg.LiveLegs != nil {
		legs, err := cfg.LiveLegs.LiveLegs()
		if err != nil {
			log.Printf("pipeline: promotion: live-leg enumeration failed (%v) — using the agents-table fallback", err)
		} else {
			live = len(legs)
		}
	}
	if live < 0 {
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM agents
			WHERE status IN ('running','idle','working','spawning','provisioning')`).Scan(&live); err != nil {
			return 0, err
		}
	}

	free := maxLive - live
	if free < 0 {
		free = 0
	}
	_ = now
	return free, nil
}

// admissionInflight is the number of engine task rows that are queued for a
// leg but do not own one yet. It is the ADR-0023 Layer 1.5 subtraction between
// the motor's free-slot count and the number of admissions one pass may make.
// G8/MAQ-483 makes this a DB fact: ready (queued), claimed (the scheduler
// commits the claim before EnsureAgent boots the VM), review,
// changes_requested and ready_to_merge all count while they have no live
// task-scoped agent. A live leg is already part of engineFreeSlots' live
// count, so subtracting it again through this function would under-admit.
// pending_approval is parked with no leg and is deliberately excluded.
// Counting tasks rows rather than board cards is what stops a hand-moved ghost
// "In Progress" card from inflating the burst cap or idle-fill.
func admissionInflight(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	var inflight int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM tasks t
		WHERE t.status IN ('ready', 'claimed', 'review', 'changes_requested', 'ready_to_merge')
		  AND NOT EXISTS (
		      SELECT 1 FROM agents a
		      WHERE a.task_id = t.id
		        AND a.status IN ('running','idle','working','spawning','provisioning')
		  )`).
		Scan(&inflight); err != nil {
		return 0, err
	}
	return inflight, nil
}

// boardInflightDB is the DB side of the G8 divergence metric. It covers the
// same population as the board snapshot: ticket-mapped tasks in statuses that
// derive an active board lane. ready is included because DerivedStateFor maps
// it to In Progress, not Todo/Backlog. Unmapped engine tasks have no board
// card, so counting them would manufacture divergence.
func boardInflightDB(ctx context.Context, pool *pgxpool.Pool, teamID string) (int, error) {
	var inflight int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM   tasks t
		JOIN   ticket_issue_map m ON m.task_id = t.id
		WHERE  m.team_id = $1
		  AND  t.status IN ('ready', 'claimed', 'review', 'changes_requested', 'ready_to_merge')`,
		teamID).
		Scan(&inflight); err != nil {
		return 0, err
	}
	return inflight, nil
}

// processStartedAt is the deploy-transition anchor for the legacy MAX
// fallback. It is the daemon process's boot time, not the bridge heartbeat's
// immutable born_at: an existing deployment upgrades in place without a new
// heartbeat row, so the fallback must expire on its own clock.
var processStartedAt = time.Now()

// deployInflightFallback returns MAX(db, board) only inside the documented
// deploy-transition window after process start, and only when the provider
// can enumerate open board lanes. It never changes normal admission: after
// the window, with the window disabled, or without a board source the DB
// value is returned untouched.
func deployInflightFallback(ctx context.Context, prov TicketProvider, teamID string, db int, window time.Duration, since, now time.Time) (int, bool) {
	src, ok := prov.(BoardStateSource)
	if !ok || src == nil || window <= 0 {
		return db, false
	}
	if now.Sub(since) > window {
		return db, false
	}
	issues, err := src.BoardIssues(ctx, teamID)
	if err != nil {
		log.Printf("pipeline: promotion inflight fallback: board read: %v", err)
		return db, false
	}
	board := boardActiveCount(issues)
	if board > db {
		log.Printf("pipeline: promotion inflight fallback (deploy transition): db=%d board=%d — using MAX for admission", db, board)
		return board, true
	}
	return db, false
}

// LegPathHoldEvidence is the engine-native explanation for a leg-path hold:
// the parked task ids/keys and the motor causes that made them evidence.
// The hold DECISION never reads title/body prose; keys are carried only for
// the human notification.
type LegPathHoldEvidence struct {
	Held    bool
	TaskIDs []string
	Keys    []string
	Causes  []string
}

func (e LegPathHoldEvidence) summary() string {
	if !e.Held {
		return "no leg-path evidence"
	}
	parts := make([]string, 0, len(e.TaskIDs))
	for i, id := range e.TaskIDs {
		key := id
		if i < len(e.Keys) && e.Keys[i] != "" {
			key = e.Keys[i]
		}
		cause := "leg-path"
		if i < len(e.Causes) && e.Causes[i] != "" {
			cause = e.Causes[i]
		}
		parts = append(parts, key+" ("+cause+")")
	}
	return "parked Needs Human: " + strings.Join(parts, ", ")
}

// legPathHoldSQL is the engine-native leg-path predicate. It joins the tasks
// parked in Needs Human against the motor's own park ledger:
//
//   - task_context.cause written by the freeze watchdog / egress / prompt
//     drive (legPathParkCauses), or
//   - metadata stop_reason=infra (an explicit infrastructure stop), or
//   - a dispatch-liveness marker / watchdog verdict the engine itself wrote,
//   - an open doctor "stalled without artifact" card for the same task.
//
// It deliberately never matches titles or bodies: those are the board's
// prose, the exact reconstruction ADR-0023 removes from admission. The
// board priority is still read from the claim-time metadata because
// tasks.priority is the engine queue class, not the Linear priority.
const legPathHoldSQL = `
WITH parked AS (
    SELECT t.id, t.status_since,
           COALESCE(t.metadata->>'issue_key', '') AS issue_key,
           COALESCE(t.metadata->>'infra_cause', '') AS infra_cause,
           COALESCE(t.metadata->>'stop_reason', '') AS stop_reason,
           COALESCE((
             SELECT oc.kind FROM operator_cards oc
             WHERE oc.task_id = t.id AND oc.status = 'open'
               AND oc.kind = 'doctor_stalled_no_artifact'
               AND oc.created_at > NOW() - INTERVAL '24 hours'
             ORDER BY oc.created_at DESC, oc.id DESC LIMIT 1), '') AS doctor_kind,
           COALESCE((
             SELECT tc.cause FROM task_context tc
             WHERE tc.task_id = t.id AND tc.kind = 'observation'
               AND tc.cause = ANY($1)
               AND tc.created_at > NOW() - INTERVAL '24 hours'
             ORDER BY tc.created_at DESC, tc.id DESC LIMIT 1), '') AS cause,
           COALESCE((
             SELECT tc.content FROM task_context tc
             WHERE tc.task_id = t.id
               AND tc.created_at > NOW() - INTERVAL '24 hours'
               AND (tc.cause = ANY($1) OR tc.kind = 'liveness' OR tc.content LIKE 'watchdog:%')
             ORDER BY tc.created_at DESC, tc.id DESC LIMIT 1), '') AS evidence
    FROM tasks t
    WHERE t.status = 'pending_approval'
      AND t.status_since > NOW() - INTERVAL '24 hours'
      AND (CASE WHEN t.metadata ? 'board_priority'
                THEN (t.metadata->>'board_priority')::int
                ELSE t.priority END) IN (1, 2)
)
SELECT id, issue_key, cause,
       COALESCE(NULLIF(infra_cause, ''), NULLIF(doctor_kind, ''), stop_reason)
FROM parked
WHERE cause = ANY($1)
   OR infra_cause = ANY($1)
   OR stop_reason = 'infra'
   OR doctor_kind <> ''
   OR evidence <> ''
ORDER BY status_since DESC, id
LIMIT 20`

// legPathHoldEvidence reads the native evidence behind the hold. The SQL
// only selects tasks that are STILL in Needs Human, so leaving the state
// clears the hold automatically on the next pass.
func legPathHoldEvidence(ctx context.Context, pool *pgxpool.Pool) (LegPathHoldEvidence, error) {
	rows, err := pool.Query(ctx, legPathHoldSQL, legPathParkCauses)
	if err != nil {
		return LegPathHoldEvidence{}, err
	}
	defer rows.Close()
	var ev LegPathHoldEvidence
	for rows.Next() {
		var id, key, cause, fallback string
		if err := rows.Scan(&id, &key, &cause, &fallback); err != nil {
			return LegPathHoldEvidence{}, err
		}
		if cause == "" {
			cause = fallback
		}
		ev.Held = true
		ev.TaskIDs = append(ev.TaskIDs, id)
		ev.Keys = append(ev.Keys, key)
		ev.Causes = append(ev.Causes, cause)
	}
	return ev, rows.Err()
}

// legPathHold is kept as the boolean façade used by callers/tests that only
// need the decision; legPathHoldEvidence carries the explanation.
func legPathHold(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	ev, err := legPathHoldEvidence(ctx, pool)
	return ev.Held, err
}

// recordPromotionTick writes the pass counters and maintains the episode
// anchors (starvation plus the ADR-0033 chain-hold episodes). It is idempotent
// and safe before the first claim tick: the upsert creates the singleton row
// if the poll-start insert has not landed yet.
func recordPromotionTick(ctx context.Context, pool *pgxpool.Pool, res PromoteResult) {
	_, err := pool.Exec(ctx, `
		INSERT INTO bridge_heartbeat
			(id, promote_candidates, promote_promoted, promote_free_slots, promote_hold_reason,
			 promote_intake_empty_since, promote_no_candidates_since,
			 promote_blocked, promote_relations_unavailable, promote_blocker_canceled,
			 promote_blocked_cycle, promote_blocked_unknown,
			 promote_relations_unavailable_since, promote_blocked_cycle_since)
		VALUES (1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11,
		        CASE WHEN $8::integer > 0 THEN NOW() END,
		        CASE WHEN $10::integer > 0 THEN NOW() END)
		ON CONFLICT (id) DO UPDATE
		SET promote_candidates         = EXCLUDED.promote_candidates,
		    promote_promoted           = EXCLUDED.promote_promoted,
		    promote_free_slots         = EXCLUDED.promote_free_slots,
		    promote_hold_reason        = EXCLUDED.promote_hold_reason,
		    promote_intake_empty_since = EXCLUDED.promote_intake_empty_since,
		    promote_no_candidates_since = EXCLUDED.promote_no_candidates_since,
		    promote_blocked            = EXCLUDED.promote_blocked,
		    promote_relations_unavailable = EXCLUDED.promote_relations_unavailable,
		    promote_blocker_canceled    = EXCLUDED.promote_blocker_canceled,
		    promote_blocked_cycle       = EXCLUDED.promote_blocked_cycle,
		    promote_blocked_unknown     = EXCLUDED.promote_blocked_unknown,
		    promote_relations_unavailable_since = CASE
		        WHEN EXCLUDED.promote_relations_unavailable > 0
		        THEN COALESCE(bridge_heartbeat.promote_relations_unavailable_since, NOW())
		        ELSE NULL END,
		    promote_blocked_cycle_since = CASE
		        WHEN EXCLUDED.promote_blocked_cycle > 0
		        THEN COALESCE(bridge_heartbeat.promote_blocked_cycle_since, NOW())
		        ELSE NULL END,
		    updated_at                 = NOW()`,
		res.Candidates, res.Promoted, res.FreeSlots, res.HoldReason,
		res.IntakeEmptySince, res.NoCandidatesSince,
		res.Blocked, res.RelationsUnavailable, res.BlockerCanceled,
		res.BlockedCycle, res.BlockedUnknown)
	if err != nil {
		log.Printf("pipeline: heartbeat: promotion outcome: %v", err)
	}
}

// promoteStarvationPass is the ADR-0023 Layer 3 alarm: one note per episode
// in which there are no eligible p1/p2 candidates while sandbox slots are
// free. The guarded UPDATE is the exactly-once claim; the episode re-arms only
// when the no-candidates anchor advances past the last notification.
func promoteStarvationPass(ctx context.Context, pool *pgxpool.Pool, alarm time.Duration) error {
	if alarm <= 0 {
		return nil
	}
	var candidates, free int
	var since *time.Time
	err := pool.QueryRow(ctx, `
		UPDATE bridge_heartbeat
		SET    promote_alarm_at = NOW()
		WHERE  id = 1
		  AND  promote_hold_reason = $2
		  AND  promote_free_slots > 0
		  AND  promote_no_candidates_since IS NOT NULL
		  AND  NOW() - promote_no_candidates_since > make_interval(secs => $1)
		  AND  (promote_alarm_at IS NULL OR promote_alarm_at < promote_no_candidates_since)
		RETURNING promote_candidates, promote_free_slots, promote_no_candidates_since`,
		alarm.Seconds(), PromoteHoldNoCandidates).Scan(&candidates, &free, &since)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	log.Printf("pipeline: promotion: starvation alarm — no p1/p2 candidate for over %s with %d free slot(s) (since %v)", alarm, free, since)
	Notifyf(ctx, pool,
		"🆘 Backlog promotion starved — no eligible p1/p2 `pipeline` card for over %s while %d sandbox slot(s) are free. Intake is idle because the board has nothing admissible, not because work is running. Triage a p1/p2 into Backlog (or lower `MAQUINISTA_PROMOTE_IDLE_FILL` if p3 work should fill).",
		DurHuman(alarm), free)
	return nil
}

// promoteHoldPass announces the engine-native leg-path hold. The hold itself
// is decided (and enforced) by promoteBacklog; this pass is the human-visible
// half ADR-0023 Layer 3 requires: a persistent hold is re-announced at most
// once per 24h, never silently renewed, and the heartbeat carries the reason
// as promote_hold_reason=leg_path_hold. The guarded UPDATE on
// promote_hold_notified_at is the exactly-once-per-window claim, so bridge
// replicas cannot double-post. Leaving Needs Human clears the hold
// automatically on the next promoteBacklog pass; this pass records that the
// episode ended and logs it.
func promoteHoldPass(ctx context.Context, pool *pgxpool.Pool, cfg PromoteConfig) error {
	ev, err := legPathHoldEvidence(ctx, pool)
	if err != nil {
		return err
	}
	if !ev.Held {
		var cleared *time.Time
		err := pool.QueryRow(ctx, `
			UPDATE bridge_heartbeat
			SET    promote_hold_since = NULL,
			       promote_hold_notified_at = NULL,
			       updated_at = NOW()
			WHERE  id = 1
			  AND  (promote_hold_since IS NOT NULL OR promote_hold_notified_at IS NOT NULL)
			RETURNING promote_hold_since`).Scan(&cleared)
		switch {
		case err == nil:
			log.Printf("pipeline: promotion: leg-path hold cleared — no p1/p2 Needs Human task carries an engine leg-path park reason")
		case errors.Is(err, pgx.ErrNoRows):
			// no active episode (or no heartbeat row yet)
		default:
			return err
		}
		return nil
	}

	if cfg.ForceLegPath {
		log.Printf("pipeline: promotion: leg-path hold OVERRIDDEN by MAQUINISTA_PROMOTE_FORCE_LEG_PATH — %s", ev.summary())
		return nil
	}

	// Stamp the episode anchor if this is the first pass that saw it. The
	// ON CONFLICT arm creates the singleton if promotion start has not yet
	// written the row (tests and a deploy transition both reach this).
	if _, err := pool.Exec(ctx, `
		INSERT INTO bridge_heartbeat (id, promote_hold_since, updated_at)
		VALUES (1, NOW(), NOW())
		ON CONFLICT (id) DO UPDATE
		SET promote_hold_since = COALESCE(bridge_heartbeat.promote_hold_since, NOW()),
		    updated_at = NOW()`); err != nil {
		return err
	}

	var since *time.Time
	err = pool.QueryRow(ctx, `
		UPDATE bridge_heartbeat
		SET    promote_hold_notified_at = NOW(), updated_at = NOW()
		WHERE  id = 1
		  AND  (promote_hold_notified_at IS NULL
		        OR promote_hold_notified_at <= NOW() - make_interval(secs => $1))
		RETURNING promote_hold_since`, defaultPromoteHoldAnnounce.Seconds()).Scan(&since)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already announced inside the window
		}
		return err
	}
	log.Printf("pipeline: promotion: leg-path hold active since %v — %s; announced (24h window)", since, ev.summary())
	Notifyf(ctx, pool,
		"⏸ Backlog admission held — %d recent p1/p2 Needs Human task(s) were parked by the engine with a leg-path failure (%s). No Backlog card will be admitted until those cards leave Needs Human. This is engine-native evidence (freeze/egress/prompt park reasons), not board prose. The hold is re-announced at most once per 24h; explicit override: `MAQUINISTA_PROMOTE_FORCE_LEG_PATH=1` (logged).",
		len(ev.TaskIDs), ev.summary())
	return nil
}

// promoteChainAlarmPass is the ADR-0033 D2.5/D2.6 alarm: an unreadable
// relation graph and a blocker cycle each emit one Pipeline-topic note per
// episode. The guarded UPDATE is the exactly-once claim; recordPromotionTick
// maintains the episode anchors, and an anchor newer than the last alarm
// re-arms after a recovery. Local logging stays in blockedVerdicts so every
// held card remains diagnosable tick by tick.
func promoteChainAlarmPass(ctx context.Context, pool *pgxpool.Pool) error {
	var relations int
	var relationsSince *time.Time
	err := pool.QueryRow(ctx, `
		UPDATE bridge_heartbeat
		SET    promote_relations_alarm_at = NOW()
		WHERE  id = 1
		  AND  promote_relations_unavailable > 0
		  AND  promote_relations_unavailable_since IS NOT NULL
		  AND  (promote_relations_alarm_at IS NULL
		        OR promote_relations_alarm_at < promote_relations_unavailable_since)
		RETURNING promote_relations_unavailable, promote_relations_unavailable_since`).
		Scan(&relations, &relationsSince)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	} else if err == nil {
		log.Printf("pipeline: chain alarm: relation graph unavailable — %d issue(s) held since %v", relations, relationsSince)
		Notifyf(ctx, pool,
			"🆘 Backlog promotion cannot read chain edges — %d Backlog issue(s) held with `relations_unavailable` since %v. Nothing is promoted until the Linear relation read succeeds again. Chain order is authoritative: an unreadable graph is never treated as unblocked.",
			relations, relationsSince)
	}

	var cycle int
	var cycleSince *time.Time
	err = pool.QueryRow(ctx, `
		UPDATE bridge_heartbeat
		SET    promote_cycle_alarm_at = NOW()
		WHERE  id = 1
		  AND  promote_blocked_cycle > 0
		  AND  promote_blocked_cycle_since IS NOT NULL
		  AND  (promote_cycle_alarm_at IS NULL
		        OR promote_cycle_alarm_at < promote_blocked_cycle_since)
		RETURNING promote_blocked_cycle, promote_blocked_cycle_since`).
		Scan(&cycle, &cycleSince)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	} else if err == nil {
		log.Printf("pipeline: chain alarm: blocker cycle — %d issue(s) held since %v", cycle, cycleSince)
		Notifyf(ctx, pool,
			"🔁 Backlog promotion blocked by a chain cycle — %d Backlog issue(s) held with `blocked_cycle` since %v. Remove or re-draw the `blocks` relations; a cycle never auto-promotes.",
			cycle, cycleSince)
	}
	return nil
}
