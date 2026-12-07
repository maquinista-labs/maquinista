// Package heal implements MAQ-273 doctor tier-1: the deterministic heal
// registry the doctor consults BEFORE filing a card. Findings the registry
// knows how to fix are fixed in place — no card, no agent spawn (the 07/12
// USAGE_LIMIT_EXCEEDED quota incident proved card filing is a scarce
// resource: retries every sweep while slots are exhausted). Only unknown or
// persistently recurring findings escalate to the heal queue (tier-2,
// MAQ-221), and the escalation card carries the auto-heal history so the
// healer starts from evidence instead of blind retry 0.
//
// # Typed findings
//
// A Finding is the doctor's observation, typed by Kind. Kinds are the
// registry's routing key — each kind maps to at most one fix. The doctor
// produces findings from its sweep; the registry matches them; fixes act.
//
// # The guard (r1-suicide class — binding)
//
// A fix may NEVER restart, stop, or redeploy the orchestrator hosting it,
// and never mutates anything outside the finding's own rows. The doctor's
// pane, the daemon's process lifecycle, deploy scripts, and daemon
// restarts are the r1-suicide class — the same boundary the pipeline-healer
// soul (migration 048) states for agents, stated here for code: a fix that
// needs a process action does not belong in this registry; it belongs in
// the heal queue (tier-2), where the attempt counter routes it after N
// failed in-place attempts. The guard is structural, not prose: this
// package has no exec/process surface at all (enforced by
// TestGuard_NoProcessSurface) — fixes are database-scoped remediations on
// finding-scoped rows, and every fix must be idempotent (re-applying on an
// already-remediated state touches nothing and reports that).
//
// # Attempt counter
//
// RecordAttempt upserts the per-(kind, dedup_key) counter, appending each
// attempt's outcome to a JSON history. The doctor escalates when a finding
// is STILL detected after DefaultMaxAttempts auto-heal attempts, filing
// exactly one card whose metadata embeds the history. The episode ends —
// the counter row is deleted — when the finding stops being detected
// (ResetQuiet), so a later recurrence of the same finding starts a fresh
// episode instead of inheriting a stale count.
package heal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Finding kinds the doctor produces (MAQ-273). Each names one cardClass of
// the doctor sweep; the registry routes on them. A kind with no registered
// fix escalates to the heal queue immediately — tier-1 never blocks tier-2.
const (
	// FindingEnvFailure: hook runner, SessionStart hook never fired — the
	// spawn env (AGENT_ID/DATABASE_URL) never reached the pane. No
	// deterministic in-place fix: the pane must be re-spawned through a
	// sanctioned path, which is the taskscheduler/reconcile's leg, not the
	// doctor's (state surgery on another leg is exactly what the state
	// machine bans) — escalates to the heal queue.
	FindingEnvFailure = "env_failure"
	// FindingPromptUndelivered: hookless runner whose agent_inbox rows
	// exhausted delivery attempts — the prompt never reached a live pane.
	// RequeueDeadInbox fixes it in place.
	FindingPromptUndelivered = "prompt_undelivered"
	// FindingPromptedNoSession: hookless runner, prompt delivered, no
	// transcript ever — the runner started and produced nothing (bad
	// model / missing API key / crash at first turn). Nothing deterministic
	// to do from the daemon side; escalates to the heal queue.
	FindingPromptedNoSession = "prompted_no_session"
)

// Finding is one typed doctor observation — the registry's input.
type Finding struct {
	Kind     string // registry routing key (one of the Finding* constants)
	DedupKey string // finding instance identity (handle, else agent id — the card dedup key)
	AgentID  string
	Handle   string
	Role     string
	Runner   string
	// Evidence carries the class-specific facts the finding was judged on
	// (dead_rows, dead_attempts, processed_rows, last_error, ...). Fixes
	// must derive every action from the finding's own evidence — a fix
	// that guesses is a one-off wearing a costume.
	Evidence map[string]string
}

// Outcome is what one fix application did — the evidence line that lands in
// the daemon log and the attempt history.
type Outcome struct {
	// Touched is how many rows/units the fix acted on. 0 on an
	// already-remediated state (the idempotent re-application).
	Touched int64
	// Detail is the human-readable evidence sentence.
	Detail string
}

// Fix is one deterministic remediation. Implementations must be idempotent
// and obey the package guard (no process lifecycle, finding-scoped rows
// only) — see the package comment; the guard is binding, not guidance.
type Fix interface {
	// ID names the fix in logs and attempt history ("requeue_dead_inbox").
	ID() string
	// Apply performs the in-place remediation for finding f. It must
	// tolerate being applied to an already-remediated state (report a
	// zero-touch outcome) and to a state where its premise vanished.
	Apply(ctx context.Context, f Finding) (Outcome, error)
}

// Registry routes finding kinds to their deterministic fix. Nil at the
// doctor seam = tier-1 off (every finding cards directly — pre-MAQ-273
// behavior). One fix per kind: a second Register for the same kind replaces
// the first and says so — silent shadowing is how guards rot.
type Registry struct {
	fixes map[string]Fix
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{fixes: map[string]Fix{}}
}

// Register installs f under its own kind — the kind a fix serves is
// declared by registering per kind, so routing stays one-directional.
func (r *Registry) Register(kind string, f Fix) {
	if prev, dup := r.fixes[kind]; dup {
		log.Printf("heal: fix %q replaces %q for kind %q — one fix per kind, check the registry wiring", f.ID(), prev.ID(), kind)
	}
	r.fixes[kind] = f
}

// Match returns the fix for kind, if the registry has one.
func (r *Registry) Match(kind string) (Fix, bool) {
	f, ok := r.fixes[kind]
	return f, ok
}

// DefaultRegistry returns the production registry: every deterministic fix
// shipped with the daemon, wired to pool. The doctor seam runs it when
// Config.Registry is set (cmd_start.go wires it).
func DefaultRegistry(pool *pgxpool.Pool) *Registry {
	r := NewRegistry()
	r.Register(FindingPromptUndelivered, NewRequeueDeadInbox(pool))
	return r
}

// RegistryOn renders a registry's wiring state for startup logs.
func RegistryOn(r *Registry) string {
	if r == nil {
		return "off"
	}
	return fmt.Sprintf("on (%d fix(es))", len(r.fixes))
}

// ---- attempt counter (migration 050) ---------------------------------------

// DefaultMaxAttempts is the auto-heal budget per finding kind: a finding
// still detected after this many registry attempts escalates to exactly one
// heal card carrying the history. Overridable per deployment via
// MAQUINISTA_DOCTOR_MAX_AUTO_HEALS (doctor.Config.MaxAutoHeals).
const DefaultMaxAttempts = 3

// Attempt is one entry of the counter's JSON history.
type Attempt struct {
	At      time.Time `json:"at"`
	Fix     string    `json:"fix"`
	Outcome string    `json:"outcome"`
}

const recordAttemptSQL = `
	INSERT INTO heal_attempts (kind, dedup_key, attempts, history, updated_at)
	VALUES ($1, $2, 1, $3::jsonb, NOW())
	ON CONFLICT (kind, dedup_key) DO UPDATE SET
		attempts   = heal_attempts.attempts + 1,
		history    = heal_attempts.history || $3::jsonb,
		updated_at = NOW()
	RETURNING attempts`

// RecordAttempt counts one auto-heal attempt for the finding and appends
// (fixID, outcome) to its history. applyErr folds a failed application into
// the outcome text — a failed attempt is still an attempt; the budget
// exists precisely so failures accumulate into escalation instead of
// looping silently. Returns the post-increment attempt count.
func RecordAttempt(ctx context.Context, pool *pgxpool.Pool, f Finding, fixID string, o Outcome, applyErr error) (int, error) {
	outcome := o.Detail
	if applyErr != nil {
		outcome = fmt.Sprintf("ERROR: %v", applyErr)
		if o.Detail != "" {
			outcome = fmt.Sprintf("%s (error: %v)", o.Detail, applyErr)
		}
	}
	if outcome == "" {
		outcome = "(no detail)"
	}
	history, err := json.Marshal([]Attempt{{At: time.Now().UTC(), Fix: fixID, Outcome: outcome}})
	if err != nil {
		return 0, fmt.Errorf("heal: marshal attempt: %w", err)
	}
	var attempts int
	if err := pool.QueryRow(ctx, recordAttemptSQL, f.Kind, f.DedupKey, string(history)).Scan(&attempts); err != nil {
		return 0, fmt.Errorf("heal: record attempt %s/%s: %w", f.Kind, f.DedupKey, err)
	}
	return attempts, nil
}

const attemptsForSQL = `
	SELECT attempts, history FROM heal_attempts WHERE kind = $1 AND dedup_key = $2`

// AttemptsFor reads a finding's counter: the attempt count and its history
// (empty when no episode is open — the counter never pre-exists a finding).
func AttemptsFor(ctx context.Context, pool *pgxpool.Pool, kind, dedupKey string) (int, []Attempt, error) {
	var attempts int
	var history []byte
	err := pool.QueryRow(ctx, attemptsForSQL, kind, dedupKey).Scan(&attempts, &history)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil, nil // no episode open — a fresh finding
		}
		return 0, nil, fmt.Errorf("heal: read attempts %s/%s: %w", kind, dedupKey, err)
	}
	var out []Attempt
	if len(history) > 0 {
		if err := json.Unmarshal(history, &out); err != nil {
			return attempts, nil, fmt.Errorf("heal: unmarshal history %s/%s: %w", kind, dedupKey, err)
		}
	}
	return attempts, out, nil
}

// ResetQuiet ends every episode of kind whose dedupKey is NOT in seen: the
// finding stopped being detected (the fix worked, the healer healed it, or
// the premise vanished) — a stale count would make a later recurrence
// escalate on inherited attempts. The doctor calls this once per sweep per
// kind with the keys it actually detected.
func ResetQuiet(ctx context.Context, pool *pgxpool.Pool, kind string, seen map[string]bool) (int64, error) {
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	tag, err := pool.Exec(ctx, `
		DELETE FROM heal_attempts
		WHERE kind = $1 AND NOT (dedup_key = ANY($2::text[]))`,
		kind, keys)
	if err != nil {
		return 0, fmt.Errorf("heal: reset quiet %s: %w", kind, err)
	}
	return tag.RowsAffected(), nil
}
