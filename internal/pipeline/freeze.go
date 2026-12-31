// Freeze watchdog (MAQ-31): retires live pipeline agents whose agent_outbox
// went silent — the ground-truth activity signal — and re-dispatches the
// work per role instead of parking the task needs-human.
//
// The failure this replaces (2026-10-06 night): two agents froze silently —
// an implementor pre-PR and a reviewer mid-review — and sat `running` for
// 60+ minutes with live tmux panes and ZERO outbox rows while the old stall
// watchdog never fired. Two defects:
//
//  1. the newborn exemption was `started_at < NOW() - timeout` — the FULL
//     stall bound (2h) — so any agent under two hours old was untouchable;
//  2. implementors on `claimed` tasks had no watchdog arm at all (the only
//     self-heal, retireStuckImplementor, fires lazily on a reviewer-spawn
//     uq_agents_task_live failure — which never happens pre-PR, because the
//     task never reaches review).
//
// The freeze rule (both bounds tunable, see FreezeBoundsFromEnv):
//
//	frozen := started_at < NOW() - SpawnGrace          // newborn grace, 10m
//	       AND no agent_outbox row within IdleAfter    // silence, 30m
//	       AND no transcript growth within IdleAfter   // MAQ-9 channel
//
// Transcript growth stays a liveness veto (MAQ-9, verified live): a healthy
// agent mid-command streams tool events into the JSONL but writes no outbox
// text — killing on outbox silence alone would murder long legitimate turns.
// A frozen agent is silent on BOTH channels; tonight's victims were.
// Pane existence and agents.last_seen are explicitly NOT signals.
//
// On freeze: retire the row (the guarded UPDATE is the exactly-once 🆘
// dedup), kill the pane, re-dispatch per role — reviewer → fresh -rN
// reviewer in-round (task stays 'review'; dispatchPass mints), fixer →
// straight to review when its branch moved (MAQ-92) or an episode re-arm
// (fix row released; fixerPass mints — or, for episodes the fixer pass
// cannot re-derive, a ready requeue; MAQ-54), implementor →
// claim requeued to 'ready' (taskscheduler.RetireFrozenClaims + the
// stale-claim reaper). Mergers keep their needs-human park: the money path
// keeps a human gate. Every auto-retire notifies; a heal is never silent.
//
// The in-round re-dispatch is bounded (FreezeRespawnCapFromEnv, default 3):
// the true-freeze observation rows each guarded retire writes are the budget
// ledger, and once an episode has spent it, the next freeze parks the task
// needs-human instead of respawning — the old 2h stall watchdog was an
// accidental circuit breaker against systemic outages (model API down →
// freeze→respawn→freeze forever, one 🆘 every ~31m); this is the
// deliberate one. Infrastructure retries (first_token_stall) do not spend
// this budget (MAQ-343): a guest that never started is not a silent worker.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Freeze bounds (MAQ-31).
const (
	// DefaultFreezeIdle is the silence bound: a live pipeline agent with no
	// outbox row AND no transcript growth for this long — past SpawnGrace —
	// is frozen and auto-retired (MAQUINISTA_WATCHDOG_IDLE).
	DefaultFreezeIdle = 30 * time.Minute
	// DefaultFreezeSpawn is the newborn grace: agents younger than this are
	// never frozen (prompt delivery races pi cold boot — a fresh spawn has
	// no signal on either channel yet). MAQUINISTA_WATCHDOG_SPAWN.
	DefaultFreezeSpawn = 10 * time.Minute
)

// FreezeBoundsFromEnv resolves the shared freeze bounds from
// MAQUINISTA_WATCHDOG_IDLE / MAQUINISTA_WATCHDOG_SPAWN, falling back to the
// documented defaults on absent or malformed values. Both the dispatch
// watchdog and the task scheduler's claim arm read the same pair, so one
// env pair tunes every freeze arm.
func FreezeBoundsFromEnv() (idle, spawn time.Duration) {
	idle, spawn = DefaultFreezeIdle, DefaultFreezeSpawn
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_WATCHDOG_IDLE")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			idle = d
		} else {
			log.Printf("pipeline: freeze: invalid MAQUINISTA_WATCHDOG_IDLE %q, using %s", v, idle)
		}
	}
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_WATCHDOG_SPAWN")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			spawn = d
		} else {
			log.Printf("pipeline: freeze: invalid MAQUINISTA_WATCHDOG_SPAWN %q, using %s", v, spawn)
		}
	}
	return idle, spawn
}

// FreezeFilterSQL is the shared freeze predicate, appended to a query whose
// FROM row is `agents a` (joined to tasks as needed). Params: $1 = idle
// bound in seconds, $2 = spawn grace in seconds. An agent row matching this
// filter is frozen: past the newborn grace, silent on the outbox channel
// (no row within idle) AND on the transcript channel (no growth within
// idle, MAQ-9) — never a fresh signal on either.
const FreezeFilterSQL = `
  AND a.started_at < NOW() - make_interval(secs => $2)
  AND NOT EXISTS (
        SELECT 1 FROM agent_outbox o
        WHERE o.agent_id = a.id AND o.created_at > NOW() - make_interval(secs => $1))
  AND (a.last_transcript_at IS NULL
       OR a.last_transcript_at < NOW() - make_interval(secs => $1))`

// Freeze causes (ADR-0008, extended MAQ-324/MAQ-343): why a frozen agent
// froze. The classifier is FreezeCauseOf; the cause rides every freeze
// observation row (task_context.cause) and gates the respawn budget —
// CountFreezeRetires counts only true freezes, so silent successes AND
// first-token stalls (infrastructure retries) retire for free.
const (
	// CauseSilentSuccess: a turn end was observed and nothing streamed
	// after it — the agent finished speaking and never called
	// `maquinista-done` (the 08/10 MAQ-37 r8 incident shape). Retires
	// WITHOUT burning respawn budget; the implementor phase goes straight
	// to review when the artifacts allow (open PR + branch up to date),
	// and a fixer that actually pushed commits is sent straight to review
	// (MAQ-92) instead of re-fixing resolved findings.
	CauseSilentSuccess = "silent_success"
	// CauseSilentSuccessNoWork: a silent-success FIXER whose branch did not
	// move during the episode — the turn ended without the done verb and
	// without the work the episode exists to do. Unlike a real silent
	// success this is a churn failure: re-arming it for free (MAQ-92's PR
	// #77 loop) never advances the round or reaches the terminal park. The
	// retire DOES spend the respawn budget, so a commit-less re-arm loop
	// ends in pending_approval + the operator card after the cap.
	CauseSilentSuccessNoWork = "silent_success_no_work"
	// CauseTrueFreeze: no turn end observed (crash, hang mid-turn — the
	// transcript grew after the last turn end, or never showed one).
	// Counts against the respawn cap.
	CauseTrueFreeze = "true_freeze"
	// CauseFirstTokenStall: a true freeze where the leg NEVER streamed —
	// no outbox row ever and no transcript growth during its life. The
	// LLM-boundary hang (MAQ-324): the model never emitted a first token,
	// so nothing under review exists and the freeze is an infra retry,
	// not lost work. MAQ-343: it does NOT consume the respawn budget
	// (CountFreezeRetires excludes it) — three guest-side stalls must
	// requeue, never park needs-human with zero work — and the reviewer
	// respawn RE-ISSUES the same review round (dispatch's
	// reviewerStallReuseRound): rounds measure reviewer iteration, not
	// infra retries. The sidecar's first-token watch
	// (internal/sidecar/firsttoken.go) writes the same cause on its
	// in-place stall observations, so one value labels the whole
	// hang-before-first-token class everywhere.
	CauseFirstTokenStall = "first_token_stall"
	// CausePromptParked: the drive never got the prompt out of the input
	// box — text visibly parked, every submit Enter (including the clean
	// MAQ-342 retries) swallowed. Unlike first_token_stall this failure is
	// known at drive time, not after a transcript window, so the sidecar
	// writes the observation immediately and the inbox row owns the retry.
	CausePromptParked = "prompt_parked"
	// CauseEgressLoss: the monitor observed a sustained assistant
	// connection-error run in the transcript tail (MAQ-357/MAQ-427) — the
	// guest's upstream LLM egress is unreachable and the leg is burning
	// retries without progress. Unlike first_token_stall this is known WHILE
	// the leg is still alive, so the egress pass retires it immediately
	// instead of waiting out the freeze bound. Reviewer/fixer/merger default
	// to one egress re-drive (same round/episode); the implementor/healer arm
	// defaults to ImplementorEgressRetryCap, both overridable via
	// MAQUINISTA_INFRA_REDRIVE_CAP. Once that role's budget is exhausted the
	// task stops as an explicit infrastructure failure. Egress retires never
	// consume the true-freeze respawn budget.
	CauseEgressLoss = "egress_loss"
	// CauseLLMError: the monitor observed a sustained run of assistant
	// entries with stopReason=error that are NOT connection errors (MAQ-447) —
	// a 429 quota/rate-limit, provider rejection, or another terminal model
	// failure. The parser drops these zero-content entries, so without this
	// cause the round looked like a clean turn end: a completion nudge went
	// to an already-dead session and the freeze arm re-armed it as a silent
	// success. Like egress loss this is known while the leg is alive; the
	// same infra-error pass re-drives it on the same round/episode and stops
	// the task as an infrastructure failure once the role's budget is spent.
	// Never consumes the true-freeze respawn budget.
	CauseLLMError = "llm_error"
	// CauseInfraRecovery is a budget checkpoint, not a leg failure: the
	// failed→ready recovery pass stamps it when it re-arms an implementor
	// infra stop (MAQ-466). The infra-error counters only look at rows newer
	// than the newest checkpoint, so a recovered task gets a fresh retry
	// ladder instead of immediately re-exhausting an old episode's budget.
	CauseInfraRecovery = "infra_recovery"
)

// FreezeCauseOf classifies a frozen agent from its monitor-written
// signals (ADR-0008): the last observable event being a clean turn end
// (a turn end at/after the last transcript growth) is a silent success —
// the agent ended its turn and sat silent; transcript growth after the
// last turn end (a later turn started and died mid-way), or no turn end
// at all, is a true freeze — the agent crashed or hung mid-turn. NULL
// transcript timestamps mean "never observed", not "old".
func FreezeCauseOf(turnEnd, transcriptAt *time.Time) string {
	if turnEnd != nil && (transcriptAt == nil || !turnEnd.Before(*transcriptAt)) {
		return CauseSilentSuccess
	}
	return CauseTrueFreeze
}

// FreezeCauseSelectSQL is FreezeCauseOf as a SELECT expression over an
// `agents a` row, so freeze-arm queries can carry the classified cause
// alongside the victim columns.
const FreezeCauseSelectSQL = `CASE
	WHEN a.last_turn_end_at IS NOT NULL
	     AND (a.last_transcript_at IS NULL OR a.last_turn_end_at >= a.last_transcript_at)
	THEN '` + CauseSilentSuccess + `'
	ELSE '` + CauseTrueFreeze + `' END`

// FreezeRespawnCapEnv tunes the freeze→respawn circuit breaker
// (MAQUINISTA_WATCHDOG_RESPAWN_CAP).
const FreezeRespawnCapEnv = "MAQUINISTA_WATCHDOG_RESPAWN_CAP"

// DefaultFreezeRespawnCap bounds the in-round re-dispatch: after this many
// watchdog retires of the same episode (task+round for reviewer/fixer,
// task for the implementor arm) the NEXT freeze parks the task needs-human
// instead of respawning. At the default bounds 3 respawns + the final park
// spans ~2h — the old stall watchdog's accidental circuit-breaker window.
const DefaultFreezeRespawnCap = 3

// FreezeRespawnCapFromEnv resolves the respawn cap from
// MAQUINISTA_WATCHDOG_RESPAWN_CAP, falling back to the documented default
// on absent or malformed values. Every freeze arm reads the same cap, so
// one var tunes the whole circuit breaker.
func FreezeRespawnCapFromEnv() int {
	respawnCap := DefaultFreezeRespawnCap
	if v := strings.TrimSpace(os.Getenv(FreezeRespawnCapEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			respawnCap = n
		} else {
			log.Printf("pipeline: freeze: invalid %s %q, using %d", FreezeRespawnCapEnv, v, respawnCap)
		}
	}
	return respawnCap
}

// CountFreezeRetires counts one arm's prior respawn-burning retirements for
// a task — the observation rows each guarded retire writes are the respawn
// budget's ledger. 'true_freeze' burns budget: a leg that streamed and
// then hung (the MAQ-31 silent-worker class) may have lost work, so its
// retries are bounded by the cap. Since MAQ-92 a fixer silent success that
// produced NO new commit ('silent_success_no_work') burns budget too: the
// turn ended without work and without the done verb, and a free re-arm is
// exactly the churn loop that never reaches the terminal park. A silent
// success WITH work and 'first_token_stall' retires stay free: completed
// work is not a freeze failure, and a leg that never streamed did no work.
// The prefix is arm- and round-scoped ('watchdog: reviewer frozen (round
// 2)'), so each new round starts with a fresh budget. Rows from before the
// cause column existed carry NULL and stop counting — a deploy-time budget
// reset per task+round, bounded and harmless. Like the infra-error counters,
// only retires after the newest CauseInfraRecovery checkpoint count: the
// MAQ-466 failed→ready recovery gives a re-armed task a fresh episode, not
// the old episode's spent respawn budget.
func CountFreezeRetires(ctx context.Context, pool *pgxpool.Pool, taskID, prefix string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context tc
		WHERE tc.task_id = $1 AND tc.kind = 'observation'
		  AND tc.content LIKE $2 || '%' AND tc.cause IN ($3, $4)
		  AND tc.created_at > COALESCE((
		        SELECT MAX(rc.created_at) FROM task_context rc
		        WHERE rc.task_id = $1 AND rc.kind = 'observation' AND rc.cause = $5
		      ), '-infinity'::timestamptz)
	`, taskID, prefix, CauseTrueFreeze, CauseSilentSuccessNoWork, CauseInfraRecovery).Scan(&n)
	return n, err
}

// AgentProducedOutput reports whether the agent EVER streamed: at least one
// outbox row, or transcript growth during its life (last_transcript_at
// after started_at — growth before the row existed belongs to a previous
// pane). The MAQ-324 stall classifier: a frozen leg that never produced
// output hung before its first token — an infra retry, not lost work.
// Best-effort at the call sites: an unreadable row (vanished mid-pass)
// reads as no-output, harmless because the caller's guarded retire then
// no-ops on the raced row.
func AgentProducedOutput(ctx context.Context, pool *pgxpool.Pool, agentID string) (bool, error) {
	var out bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM agent_outbox WHERE agent_id = $1)
		    OR COALESCE(a.last_transcript_at > a.started_at, FALSE)
		FROM agents a WHERE a.id = $1
	`, agentID).Scan(&out)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return out, err
}

// AgentStalledBeforeFirstToken classifies a frozen leg as a first-token
// stall using the sidecar's explicit per-leg observations when available
// (MAQ-361). The sidecar records cause=first_token_stall as soon as a watch
// window expires with no transcript growth; that observation is stronger
// evidence than the agent's lifetime watermark, because transcript growth
// can happen between spawn and drive (boot banner, prompt echo) and used to
// misclassify a never-started leg as true_freeze — burning the respawn budget
// and parking a false Needs Human with no VERDICT. If no sidecar observation
// exists, fall back to the MAQ-324 lifetime classifier (no output ever).
func AgentStalledBeforeFirstToken(ctx context.Context, pool *pgxpool.Pool, agentID string) (bool, error) {
	var lastStall, lastTranscript *time.Time
	var hasOutbox bool
	err := pool.QueryRow(ctx, `
		SELECT (SELECT MAX(tc.created_at) FROM task_context tc
		        WHERE tc.agent_id = a.id AND tc.kind = 'observation' AND tc.cause = $2),
		       a.last_transcript_at,
		       EXISTS (SELECT 1 FROM agent_outbox o WHERE o.agent_id = a.id)
		FROM agents a WHERE a.id = $1
	`, agentID, CauseFirstTokenStall).Scan(&lastStall, &lastTranscript, &hasOutbox)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil // vanished row: harmless no-output (caller's retire no-ops)
	}
	if err != nil {
		return false, err
	}
	// A sidecar give-up is terminal evidence even when a late token/outbox
	// row landed afterwards: the leg was already abandoned as infra and its
	// output must not be re-classified as lost review work.
	if lastStall != nil {
		var stallContent string
		if err := pool.QueryRow(ctx, `
			SELECT content FROM task_context
			WHERE agent_id = $1 AND kind = 'observation' AND cause = $2
			ORDER BY created_at DESC, id DESC LIMIT 1
		`, agentID, CauseFirstTokenStall).Scan(&stallContent); err == nil &&
			strings.Contains(stallContent, FirstTokenStallGiveUpClause) {
			return true, nil
		}
	}
	if hasOutbox {
		return false, nil // the leg produced assistant output — not a pre-first-token stall
	}
	if lastStall != nil {
		// A later transcript advance means a token finally landed after the
		// stall window; growth BEFORE the stall observation is boot/prompt
		// noise and does not unmake the stall.
		return lastTranscript == nil || !lastTranscript.After(*lastStall), nil
	}
	output, err := AgentProducedOutput(ctx, pool, agentID)
	if err != nil {
		return false, err
	}
	return !output, nil
}

// CountStallRetries counts prior first_token_stall watchdog retires for one
// arm episode (round-scoped prefix for reviewer/fixer, task for implementor).
// The cap bounds infrastructure retries per round; unlike CountFreezeRetires
// (true-freeze budget), it counts ONLY first_token_stall observations. Rows
// at or before the newest CauseInfraRecovery checkpoint do not count: the
// MAQ-466 recovery re-arms a stalled implementor with a fresh stall budget,
// otherwise the old episode's cap-exhausting observations stop the very first
// leg of the fresh life.
func CountStallRetries(ctx context.Context, pool *pgxpool.Pool, taskID, prefix string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context tc
		WHERE tc.task_id = $1 AND tc.kind = 'observation'
		  AND tc.content LIKE $2 || '%' AND tc.cause = $3
		  AND tc.created_at > COALESCE((
		        SELECT MAX(rc.created_at) FROM task_context rc
		        WHERE rc.task_id = $1 AND rc.kind = 'observation' AND rc.cause = $4
		      ), '-infinity'::timestamptz)
	`, taskID, prefix, CauseFirstTokenStall, CauseInfraRecovery).Scan(&n)
	return n, err
}

// InfraRedriveCapEnv tunes the infra-error re-drive budget (MAQ-489).
// The same knob governs every role's infra re-drive: reviewer/fixer/merger
// default to one re-drive, implementor/healer to five. A prolonged
// provider/network flap can be ridden out by raising it without a code
// change; malformed values and anything below the floor of 1 fall back to
// the role default and are logged.
const InfraRedriveCapEnv = "MAQUINISTA_INFRA_REDRIVE_CAP"

// DefaultInfraRedriveCap preserves the pre-MAQ-489 review-leg budget: one
// fresh leg gets one chance to recover; a second infra loss in the same
// episode is a terminal infrastructure failure. One is enough because the
// loss is per-leg and intermittent (other legs on the same host kept
// completing verdicts), so a re-drive exercises a new leg while a second
// identical loss names a persistent leg/route failure rather than a
// transient slice.
const DefaultInfraRedriveCap = 1

// DefaultImplementorInfraRedriveCap preserves the pre-MAQ-489 implementor
// budget. It is deliberately larger than the review-leg cap: an implementor
// outage is an admission/VM problem before it is a task problem, and one or
// two lost legs should not strand a card. Each retry re-enters the ready
// queue behind the same exponential spawn backoff the spawn-failure ladder
// uses; only after this many losses does the task stop as an infra failure
// (whose card the sync loop parks in Backlog, MAQ-466).
const DefaultImplementorInfraRedriveCap = 5

// EgressRetryCap / ImplementorEgressRetryCap remain the documented role
// defaults for callers that only need the static value. Runtime budgeting
// must use the FromEnv functions below.
const EgressRetryCap = DefaultInfraRedriveCap
const ImplementorEgressRetryCap = DefaultImplementorInfraRedriveCap

// InfraRedriveCapFromEnv resolves the reviewer/fixer/merger infra budget.
func InfraRedriveCapFromEnv() int {
	return infraRedriveCapFromEnv(DefaultInfraRedriveCap)
}

// ImplementorInfraRedriveCapFromEnv resolves the implementor/healer budget
// from the same env var, falling back to its own default.
func ImplementorInfraRedriveCapFromEnv() int {
	return infraRedriveCapFromEnv(DefaultImplementorInfraRedriveCap)
}

func infraRedriveCapFromEnv(def int) int {
	if v := strings.TrimSpace(os.Getenv(InfraRedriveCapEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			return n
		}
		log.Printf("pipeline: infra: invalid %s %q (floor 1), using %d", InfraRedriveCapEnv, v, def)
	}
	return def
}

// CountEgressRetries counts prior egress-loss watchdog retires for one arm
// episode (round-scoped prefix for reviewer/fixer, task for implementor).
// The cap is separate from both the true-freeze budget and the first-token
// stall budget: an egress loss is neither lost work nor a silent model.
func CountEgressRetries(ctx context.Context, pool *pgxpool.Pool, taskID, prefix string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context tc
		WHERE tc.task_id = $1 AND tc.kind = 'observation'
		  AND tc.content LIKE $2 || '%' AND tc.cause = $3
		  AND tc.created_at > COALESCE((
		        SELECT MAX(rc.created_at) FROM task_context rc
		        WHERE rc.task_id = $1 AND rc.kind = 'observation' AND rc.cause = $4
		      ), '-infinity'::timestamptz)
	`, taskID, prefix, CauseEgressLoss, CauseInfraRecovery).Scan(&n)
	return n, err
}

// CountInfraErrorRetries counts the shared infra-error budget: egress losses
// and general terminal LLM errors are both "the leg died before the verdict"
// and share one re-drive. Counting them together stops a leg that alternates
// failure classes from minting an unbounded chain of fresh agents.
func CountInfraErrorRetries(ctx context.Context, pool *pgxpool.Pool, taskID, prefix string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context tc
		WHERE tc.task_id = $1 AND tc.kind = 'observation'
		  AND tc.content LIKE $2 || '%' AND tc.cause IN ($3, $4)
		  AND tc.created_at > COALESCE((
		        SELECT MAX(rc.created_at) FROM task_context rc
		        WHERE rc.task_id = $1 AND rc.kind = 'observation' AND rc.cause = $5
		      ), '-infinity'::timestamptz)
	`, taskID, prefix, CauseEgressLoss, CauseLLMError, CauseInfraRecovery).Scan(&n)
	return n, err
}

// StopInfraTx terminates a task for an exhausted infrastructure retry budget
// inside a freeze retire's tx (MAQ-361): status failed (never pending_approval
// / Needs Human), the explicit infra reason in task_context, and metadata
// stop_reason=infra so the board mirror does not fabricate Needs Human. The
// task stopped without a VERDICT — the verdict row says so explicitly.
func StopInfraTx(ctx context.Context, tx pgx.Tx, taskID, fromStatus, why string) error {
	return StopInfraCauseTx(ctx, tx, taskID, fromStatus, CauseFirstTokenStall, why)
}

// StopInfraCauseTx is StopInfraTx with the infrastructure class named in
// metadata (egress_loss vs first_token_stall), so the board mirror and
// diagnostics can tell an upstream-egress failure from a model-boundary
// hang. The stop is still status failed, never a reviewer verdict.
func StopInfraCauseTx(ctx context.Context, tx pgx.Tx, taskID, fromStatus, cause, why string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'failed',
		    claimed_by = NULL,
		    claimed_at = NULL,
		    metadata = COALESCE(metadata, '{}'::jsonb) ||
		               jsonb_build_object('stop_reason', 'infra', 'infra_cause', $3::text,
		                                  'infra_from_status', $2::text)
		WHERE id = $1 AND status = $2
	`, taskID, fromStatus, cause)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // raced out of the episode status — nothing to stop
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content)
		VALUES ($1, 'verdict', $2)
	`, taskID, why)
	return err
}

// NeverStreamedSuffix is the note clause the stall classification adds:
// the honest name for a freeze with zero output (MAQ-324/MAQ-343). Exported
// — the taskscheduler's implementor arm composes the same ledger note, and
// the doctor card reads the same class from task_context.cause.
const NeverStreamedSuffix = "; never streamed any output (first_token_stall: the model never responded; infrastructure retry — no respawn budget burned)"

// StallCardKind is the ADR-0017 operator-card kind the first-token stall
// class files (sidecar give-up path, MAQ-324). It lives here — beside the
// cause ledger — so the filing side (internal/sidecar, which imports this
// package) and every resolving side share one value and one meaning:
// "this leg hung before the model's first token".
const StallCardKind = "first_token_stall"

// FirstTokenStallGiveUpClause is the stable marker carried by the sidecar's
// FINAL first-token-stall observation (the give-up, as opposed to an in-place
// retry window). Once this lands the leg has been declared an infrastructure
// failure: anything it emits later is from a request the system already
// abandoned. Keep the sidecar content and this consumer on one constant.
const FirstTokenStallGiveUpClause = "leg left to the freeze watchdog"

// FirstTokenStallGaveUp reports whether the agent's NEWEST first-token-stall
// observation is the sidecar's give-up. Unlike AgentStalledBeforeFirstToken
// this deliberately ignores later transcript growth/outbox rows: a token
// that finally arrives after give-up cannot retroactively make the abandoned
// leg's verdict a review round. false when the newest observation is an
// in-place retry (the leg may still recover) or there is none.
func FirstTokenStallGaveUp(ctx context.Context, pool *pgxpool.Pool, agentID string) (bool, error) {
	var content string
	err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE agent_id = $1 AND kind = 'observation' AND cause = $2
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, agentID, CauseFirstTokenStall).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.Contains(content, FirstTokenStallGiveUpClause), nil
}

// ParkVerdictDiagnosis answers the parked-card diagnosis contract (MAQ-361):
// which VERDICT line parked this task, or an explicit statement that no
// VERDICT ever landed. It inspects the task's NEWEST verdict-kind row only:
// park/infra/stop notes live on the same ledger kind without a VERDICT
// marker, and scanning past one would resurrect an older verdict from a
// previous episode as the cause of this park.
func ParkVerdictDiagnosis(ctx context.Context, pool *pgxpool.Pool, taskID string) string {
	var content string
	err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'verdict'
		ORDER BY created_at DESC, id DESC LIMIT 1
	`, taskID).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "no VERDICT landed (the park was not caused by a reviewer verdict)"
	}
	if err != nil {
		return "no VERDICT landed (verdict ledger unreadable)"
	}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "VERDICT:") {
			return line
		}
	}
	return "no VERDICT landed (the park was not caused by a reviewer verdict)"
}

// ParkEpisodeTx parks a task needs-human inside a freeze retire's tx —
// guarded on the episode status so a raced transition writes nothing — and
// records the verdict row naming the park reason. The caller's guarded
// retire is the exactly-once gate: only its single winner runs this hook,
// so the park (like the retire's 🆘) fires exactly once.
func ParkEpisodeTx(ctx context.Context, tx pgx.Tx, taskID, fromStatus, why string) error {
	tag, err := tx.Exec(ctx,
		`UPDATE tasks SET status = 'pending_approval' WHERE id = $1 AND status = $2`, taskID, fromStatus)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // raced out of the episode status — nothing to park
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO task_context (task_id, kind, content) VALUES ($1, 'verdict', $2)`, taskID, why)
	return err
}

// fixerTurnEndCandidatesSQL is the turn-end trigger for MAQ-92: a live
// fixer whose clean turn end has not been checked yet. The pass runs before
// nudgePass, so a fixer that pushed its commits is re-reviewed immediately
// instead of waiting out the freeze bound. The fix_turn_check marker dedups
// per turn end (and, unlike turn_end_nudged, does not miss a second turn
// end after the one-shot nudge: the evidence's nudge-then-commit sequence).
const fixerTurnEndCandidatesSQL = liveFixersSQL + `
  AND a.last_turn_end_at IS NOT NULL
  AND NOT EXISTS (
        SELECT 1 FROM task_context c
        WHERE c.task_id = t.id AND c.kind = 'fix_turn_check'
          AND c.created_at >= a.last_turn_end_at)`

// fixerTurnEndReReviewPass turns a pushed-but-undone fixer's turn end into
// a re-review transition (MAQ-92). It never completes on the fixer's
// behalf: when the branch did not move, the normal nudge/watchdog path
// still owns the episode.
func fixerTurnEndReReviewPass(ctx context.Context, pool *pgxpool.Pool, sessionName string, killWindow func(session, windowID string) error) error {
	var fixers []liveReviewer
	if err := scanReviewers(ctx, pool, fixerTurnEndCandidatesSQL, nil, &fixers); err != nil {
		return err
	}
	for _, r := range fixers {
		if !fixEpisodeAdvanced(ctx, pool, r.taskID, r.round, r.worktree) {
			// Remember that this turn end was checked without a new commit;
			// a later turn end (the nudge-then-commit shape) is a fresh
			// candidate and may still re-review.
			if _, err := pool.Exec(ctx, `
				INSERT INTO task_context (task_id, agent_id, kind, content)
				VALUES ($1, $2, 'fix_turn_check', 'turn end checked: no new commit yet')
			`, r.taskID, r.agentID); err != nil {
				log.Printf("pipeline: dispatch: fixer turn-end check %s: %v", r.agentID, err)
			}
			continue
		}
		note := fmt.Sprintf("watchdog: fixer turn-ended without done (round %d) — new commits landed on the branch; auto-retired, task sent straight to review (no respawn budget burned)", r.round)
		human := "the fixer finished its work and pushed it without signalling done — retired it and sent the changes straight to review. No action needed."
		applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; sent to review", note, human, CauseSilentSuccess, func(tx pgx.Tx) error {
			if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
				return err
			}
			return reReviewFixerTx(ctx, tx, r.taskID, r.agentID, r.round)
		})
		if err != nil {
			return err
		}
		if applied {
			log.Printf("pipeline: dispatch: fixer %s on %s ended its turn with new commits — sent straight to review", r.agentID, r.taskID)
			killReviewerPane(sessionName, r.session, r.window, killWindow)
		}
	}
	return nil
}

// watchdogPass retires frozen reviewers and fixers. Unlike the pre-MAQ-31
// stall watchdog it does NOT park the task: a frozen reviewer respawns
// in-round (task stays 'review'), a frozen fixer's episode is re-armed
// (task stays 'changes_requested'). The re-dispatch happens through the
// existing passes on their next tick — no new spawn code. The respawn
// budget is capped per task+round (respawnCap): once spent, the next
// freeze parks needs-human instead — the circuit breaker against a
// systemic outage looping freeze→respawn forever.
//
// The reviewer arm also salvages (MAQ-36): a frozen reviewer that already
// wrote its findings but lost only the verdict delivery hands the writeup to
// its respawn — the fresh round verifies + posts the verdict instead of
// re-reviewing the diff from scratch.
// freezeCause renders what the freeze filter (FreezeFilterSQL) actually
// measured — the honest phrasing for every retire note (MAQ-36). The old
// "no outbox activity for %s past the %s spawn grace" misrepresented the
// predicate two ways: the bounds run in PARALLEL (the idle window does not
// start after the spawn grace lapses), and outbox silence alone never
// retires anyone — the MAQ-9 transcript veto must be silent too.
func freezeCause(idle, spawn time.Duration) string {
	return fmt.Sprintf("silent for %s (no outbox row and no transcript growth; spawn grace %s elapsed)", idle, spawn)
}

// minSalvageFindingsChars is the minimum length for an outbox text row to
// count as a salvageable findings writeup (MAQ-36): a real review writeup is
// a numbered findings list; shorter rows are progress notes and acks.
const minSalvageFindingsChars = 200

// salvageFindings captures a frozen reviewer's completed-but-undelivered
// writeup (MAQ-36): the newest outbox text row long enough to be a findings
// list, newest-first scan like latestVerdict. "" when nothing qualifies —
// the best-effort fallback is today's full re-review.
func salvageFindings(ctx context.Context, pool *pgxpool.Pool, agentID string) (string, error) {
	rows, err := pool.Query(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content ? 'text'
		ORDER BY created_at DESC LIMIT 10
	`, agentID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return "", err
		}
		if t := strings.TrimSpace(text); len([]rune(t)) >= minSalvageFindingsChars {
			if len(t) > maxFindingsChars {
				t = t[len(t)-maxFindingsChars:]
			}
			return t, nil
		}
	}
	return "", rows.Err()
}

// insertSalvagedFindingsTx records the captured writeup as a task_context
// 'salvage' row inside the retire tx, so the respawned reviewer's prompt
// build can carry it. Empty findings (the fallback) inserts nothing — and a
// prompt build ignores salvage rows once any verdict has landed after them.
func insertSalvagedFindingsTx(ctx context.Context, tx pgx.Tx, taskID, agentID, findings string) error {
	if strings.TrimSpace(findings) == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'salvage', $3)
	`, taskID, agentID, findings)
	return err
}

// fixerEpisodeSuperseded reports whether a fixer episode on a
// changes_requested task is one the fixer pass can never re-derive: a
// verdict NEWER than the newest request_changes verdict exists (the MAQ-30
// comment-reround shape — the episode was born from a human comment on a
// parked task, so an approve/needs_human verdict or a merge-gate park sits
// behind it, not a request_changes). fixerCandidatesSQL JOIN-LATERALs on
// the task's NEWEST verdict being request_changes, so for such an episode
// a released fix row re-arms nothing — the silent-success re-arm must go
// through 'ready' instead (MAQ-54: the a00c5d33/MAQ-46 wedge).
func fixerEpisodeSuperseded(ctx context.Context, pool *pgxpool.Pool, taskID string) (bool, error) {
	var superseded bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context v
			WHERE v.task_id = $1 AND v.kind = 'verdict'
			  AND v.created_at > COALESCE((
				        SELECT MAX(rc.created_at) FROM task_context rc
				        WHERE rc.task_id = $1 AND rc.kind = 'verdict'
				          AND rc.content LIKE 'VERDICT: request_changes%'), '-infinity'::timestamptz)
		)
	`, taskID).Scan(&superseded)
	return superseded, err
}

// requeueFixerEpisodeTx is the ready requeue half of a superseded fixer
// episode's re-arm (MAQ-54): flips the task changes_requested → ready and
// clears the claim INSIDE the retire tx, so the task scheduler re-derives
// the leg within its normal tick — the state machine recovers, no operator
// reset. Guarded on the status: a raced transition writes nothing.
func requeueFixerEpisodeTx(ctx context.Context, tx pgx.Tx, taskID string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE tasks SET status = 'ready', claimed_by = NULL, claimed_at = NULL, owner_agent_id = NULL
		WHERE id = $1 AND status = 'changes_requested'
	`, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // raced out of changes_requested — the retire alone stands
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content)
		VALUES ($1, 'verdict', $2)
	`, taskID, "silent_success: fixer turn ended without maquinista-done; the episode has no request_changes verdict for the fixer leg to re-derive — task requeued to ready (MAQ-54)")
	return err
}

func watchdogPass(ctx context.Context, pool *pgxpool.Pool, idle, spawn time.Duration, respawnCap int, sessionName string, killWindow func(session, windowID string) error, fan parkFanout) error {
	args := []any{idle.Seconds(), spawn.Seconds()}

	var reviewers []liveReviewer
	if err := scanReviewers(ctx, pool, liveReviewersSQL+FreezeFilterSQL, args, &reviewers); err != nil {
		return err
	}
	for _, r := range reviewers {
		// ADR-0008: the cause splits the arm. A silent success (turn end
		// observed, no done verb — the r8 incident shape) never parks and
		// never burns budget: the worst it earns is a fresh round, and the
		// existing round cap is what bounds a genuinely confused agent. A
		// true freeze keeps MAQ-31's circuit breaker exactly as it was.
		if r.cause == CauseSilentSuccess {
			// MAQ-36 salvage applies doubly here: a reviewer that ended its
			// turn without the verdict very likely wrote its findings —
			// hand them to the fresh round.
			salvage, err := salvageFindings(ctx, pool, r.agentID)
			if err != nil {
				log.Printf("pipeline: dispatch: watchdog: salvage findings %s: %v — respawning without", r.agentID, err)
				salvage = ""
			}
			note := fmt.Sprintf("watchdog: reviewer turn-ended without a verdict (round %d) — %s; auto-retired, fresh reviewer respawns in-round (no respawn budget burned)", r.round, freezeCause(idle, spawn))
			human := fmt.Sprintf("the reviewer finished its turn without leaving a verdict — retired it and started a fresh reviewer, handing over the findings it wrote. No action needed.")
			applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; fresh reviewer respawns", note, human, CauseSilentSuccess, func(tx pgx.Tx) error {
				return insertSalvagedFindingsTx(ctx, tx, r.taskID, r.agentID, salvage)
			})
			if err != nil {
				return err
			}
			if applied {
				log.Printf("pipeline: dispatch: watchdog retired silent-success reviewer %s on %s — respawning (budget untouched)", r.agentID, r.taskID)
				killReviewerPane(sessionName, r.session, r.window, killWindow)
			}
			continue
		}
		// MAQ-324/MAQ-343/MAQ-361: the stall split within true freezes. A
		// frozen reviewer that NEVER streamed hung before the model's first
		// token — the LLM-boundary class the sidecar's first-token watch
		// already retried in place. Its retire carries
		// cause=first_token_stall, so dispatch's respawn RE-ISSUES the same
		// round instead of burning a new one. Infrastructure retries are
		// bounded per round: after respawnCap first-token-stall retries the
		// task stops as an explicit infrastructure failure (status failed,
		// NEVER pending_approval / Needs Human), with no VERDICT claim.
		stalled, oerr := AgentStalledBeforeFirstToken(ctx, pool, r.agentID)
		if oerr != nil {
			log.Printf("pipeline: dispatch: watchdog: stall classify %s: %v", r.agentID, oerr)
			stalled = false
		}
		stallNote := ""
		if stalled {
			stallNote = NeverStreamedSuffix
		}
		cause := CauseTrueFreeze
		if stalled {
			cause = CauseFirstTokenStall
		}
		prefix := fmt.Sprintf("watchdog: reviewer frozen (round %d)", r.round)
		if stalled {
			stalls, err := CountStallRetries(ctx, pool, r.taskID, prefix)
			if err != nil {
				return err
			}
			if stalls >= respawnCap {
				note := fmt.Sprintf("%s — %s%s; %d first_token_stall retries already spent (cap %d), stopping as infrastructure failure — no VERDICT landed", prefix, freezeCause(idle, spawn), stallNote, stalls, respawnCap)
				human := fmt.Sprintf("the reviewer never received a first token after %d infrastructure retries — stopped the task for an infrastructure failure (not a needs-human verdict). No VERDICT was delivered.", stalls)
				applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; stopped as an infrastructure failure", note, human, cause, func(tx pgx.Tx) error {
					return StopInfraTx(ctx, tx, r.taskID, "review", note)
				})
				if err != nil {
					return err
				}
				if applied {
					log.Printf("pipeline: dispatch: watchdog retired frozen reviewer %s on %s — first_token_stall retry cap (%d) exhausted, stopped as infra failure", r.agentID, r.taskID, respawnCap)
					killReviewerPane(sessionName, r.session, r.window, killWindow)
				}
				continue
			}
		}
		spent, err := CountFreezeRetires(ctx, pool, r.taskID, prefix)
		if err != nil {
			return err
		}
		if spent >= respawnCap && cause == CauseTrueFreeze {
			// Respawn budget spent: a fresh reviewer would freeze the same
			// way (systemic outage, undeliverable prompt). Circuit-break to
			// needs-human — retire + park in one tx, the guarded retire is
			// still the exactly-once dedup.
			note := fmt.Sprintf("watchdog: reviewer frozen (round %d) — %s%s; %d in-round respawns already spent, parking needs-human (no VERDICT landed)", r.round, freezeCause(idle, spawn), stallNote, spent)
			human := fmt.Sprintf("the reviewer hung %d times (each ~%s with no activity) — the machine gave up and is waiting for you. No VERDICT was delivered.", spent, DurHuman(idle))
			applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; parked needs-human", note, human, cause, func(tx pgx.Tx) error {
				return ParkEpisodeTx(ctx, tx, r.taskID, "review", note)
			})
			if err != nil {
				return err
			}
			if applied {
				log.Printf("pipeline: dispatch: watchdog retired frozen reviewer %s on %s — respawn cap (%d) reached, parked needs-human", r.agentID, r.taskID, respawnCap)
				killReviewerPane(sessionName, r.session, r.window, killWindow)
				// MAQ-34: the park fans out to the PR + ticket issue (deduped
				// by the fan-out's episode marker).
				fan.notify(ctx, pool, r.taskID, fmt.Sprintf("The reviewer hung repeatedly (round %d, respawn cap %d) — the machine gave up and is waiting for you.", r.round, respawnCap))
			}
			continue
		}
		// MAQ-36 salvage: capture the frozen reviewer's writeup (best effort)
		// BEFORE the retire — its fresh respawn then verifies + delivers
		// instead of re-reviewing from scratch. No writeup → no salvage row,
		// and the fallback is today's full re-review.
		salvage, err := salvageFindings(ctx, pool, r.agentID)
		if err != nil {
			log.Printf("pipeline: dispatch: watchdog: salvage findings %s: %v — respawning without", r.agentID, err)
			salvage = ""
		}
		note := fmt.Sprintf("watchdog: reviewer frozen (round %d) — %s%s; auto-retired, fresh reviewer respawns in-round", r.round, freezeCause(idle, spawn), stallNote)
		// MAQ-37: the round number stays in the ledger note; prose says "the
		// same round" — a raw 0/1 round digit reads like machine state.
		human := fmt.Sprintf("the reviewer went silent (~%s with no activity) — retired it and started a fresh reviewer for the same round. No action needed.", DurHuman(idle))
		if stalled {
			human = fmt.Sprintf("the reviewer hung before the model even responded (~%s with no activity) — retired it and started a fresh reviewer for the same round. No action needed.", DurHuman(idle))
		}
		applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; fresh reviewer respawns", note, human, cause, func(tx pgx.Tx) error {
			return insertSalvagedFindingsTx(ctx, tx, r.taskID, r.agentID, salvage)
		})
		if err != nil {
			return err
		}
		if applied {
			log.Printf("pipeline: dispatch: watchdog retired frozen reviewer %s on %s — respawning", r.agentID, r.taskID)
			killReviewerPane(sessionName, r.session, r.window, killWindow)
		}
	}

	var fixers []liveReviewer
	if err := scanReviewers(ctx, pool, liveFixersSQL+FreezeFilterSQL, args, &fixers); err != nil {
		return err
	}
	for _, r := range fixers {
		// ADR-0008/MAQ-92: a silent-success fixer (turn ended without done)
		// needs a different disposition depending on whether its work landed.
		//
		//   - commits on the branch (local or pushed): the findings are
		//     resolved; re-running the same fixer churns forever because the
		//     done verb, not the work, went missing. Send the task straight to
		//     review (the MarkDone done-path shape) so the next round judges
		//     the push. This is the PR #77 loop's real exit.
		//   - no new commit: the episode did nothing AND lost its completion
		//     verb. Re-arming it for free is the churn loop (round never
		//     advances, budget never moves, terminal park unreachable), so
		//     this retire carries CauseSilentSuccessNoWork and spends the
		//     respawn budget. Past the cap the task parks needs-human with the
		//     standard fan-out/operator card.
		//
		// MAQ-54 still decides how a BELOW-cap re-arm reaches its leg: a
		// standard episode (newest verdict request_changes) releases the fix
		// row for fixerPass; a superseded comment-reround episode requeues to
		// ready for the scheduler.
		if r.cause == CauseSilentSuccess {
			if fixEpisodeAdvanced(ctx, pool, r.taskID, r.round, r.worktree) {
				note := fmt.Sprintf("watchdog: fixer frozen (round %d) — turn ended without done but new commits landed on the branch; auto-retired, task sent straight to review (no respawn budget burned)", r.round)
				human := "the fixer finished its work and pushed it without signalling done — retired it and sent the changes straight to review. No action needed."
				applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; sent to review", note, human, CauseSilentSuccess, func(tx pgx.Tx) error {
					if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
						return err
					}
					return reReviewFixerTx(ctx, tx, r.taskID, r.agentID, r.round)
				})
				if err != nil {
					return err
				}
				if applied {
					log.Printf("pipeline: dispatch: watchdog retired silent-success fixer %s on %s — new commits found, sent to review (budget untouched)", r.agentID, r.taskID)
					killReviewerPane(sessionName, r.session, r.window, killWindow)
				}
				continue
			}

			superseded, err := fixerEpisodeSuperseded(ctx, pool, r.taskID)
			if err != nil {
				return err
			}
			prefix := fmt.Sprintf("watchdog: fixer frozen (round %d)", r.round)
			spent, err := CountFreezeRetires(ctx, pool, r.taskID, prefix)
			if err != nil {
				return err
			}
			if spent >= respawnCap {
				note := fmt.Sprintf("watchdog: fixer frozen (round %d) — turn ended without done and no new commit landed; %d commit-less re-arms already spent, parking needs-human", r.round, spent)
				human := fmt.Sprintf("the fixer ended its turn %d times without pushing a fix or signalling done — the machine gave up and is waiting for you.", spent)
				applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; parked needs-human", note, human, CauseSilentSuccessNoWork, func(tx pgx.Tx) error {
					if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
						return err
					}
					return ParkEpisodeTx(ctx, tx, r.taskID, "changes_requested", note)
				})
				if err != nil {
					return err
				}
				if applied {
					log.Printf("pipeline: dispatch: watchdog retired silent-success fixer %s on %s — commit-less churn cap (%d) reached, parked needs-human", r.agentID, r.taskID, respawnCap)
					killReviewerPane(sessionName, r.session, r.window, killWindow)
					fan.notify(ctx, pool, r.taskID, fmt.Sprintf("The fixer ended its turn without a push or done verb %d times (round %d, churn cap %d) — the machine gave up and is waiting for you.", spent, r.round, respawnCap))
				}
				continue
			}

			note := fmt.Sprintf("watchdog: fixer frozen (round %d) — turn ended without done and no new commit landed; commit-less churn budget %d/%d spent, fix episode re-armed", r.round, spent+1, respawnCap)
			human := "the fixer ended its turn without pushing a fix or signalling done — retired it and re-armed the fix round with a fresh fixer. No action needed yet."
			if superseded {
				note += " via ready requeue (no request_changes verdict behind it — the fixer leg cannot re-derive)"
				human = "the fixer ended its turn without pushing a fix or signalling done — retired it and returned the task to the ready queue; a fresh worker picks it up and re-derives the round. No action needed yet."
			}
			disposition := "retired and re-armed"
			if superseded {
				disposition = "retired; returned to the ready queue"
			}
			applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, disposition, note, human, CauseSilentSuccessNoWork, func(tx pgx.Tx) error {
				if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
					return err
				}
				if !superseded {
					return nil
				}
				return requeueFixerEpisodeTx(ctx, tx, r.taskID)
			})
			if err != nil {
				return err
			}
			if applied {
				log.Printf("pipeline: dispatch: watchdog retired commit-less silent-success fixer %s on %s — episode re-armed (churn budget %d/%d)", r.agentID, r.taskID, spent+1, respawnCap)
				killReviewerPane(sessionName, r.session, r.window, killWindow)
			}
			continue
		}
		// MAQ-324/MAQ-343/MAQ-361: same stall classification as the reviewer
		// arm — a fixer that never streamed hung before the model's first
		// token. The fixer re-arm already reuses the round (episode release,
		// no bump); the retry budget is bounded per round and exhaustion stops
		// the task as an explicit infra failure, not Needs Human.
		stalled, oerr := AgentStalledBeforeFirstToken(ctx, pool, r.agentID)
		if oerr != nil {
			log.Printf("pipeline: dispatch: watchdog: stall classify %s: %v", r.agentID, oerr)
			stalled = false
		}
		stallNote := ""
		fixerCause := CauseTrueFreeze
		if stalled {
			stallNote = NeverStreamedSuffix
			fixerCause = CauseFirstTokenStall
		}
		fixPrefix := fmt.Sprintf("watchdog: fixer frozen (round %d)", r.round)
		if stalled {
			stalls, err := CountStallRetries(ctx, pool, r.taskID, fixPrefix)
			if err != nil {
				return err
			}
			if stalls >= respawnCap {
				note := fmt.Sprintf("%s — %s%s; %d first_token_stall retries already spent (cap %d), stopping as infrastructure failure — no VERDICT landed", fixPrefix, freezeCause(idle, spawn), stallNote, stalls, respawnCap)
				human := fmt.Sprintf("the fixer never received a first token after %d infrastructure retries — stopped the task for an infrastructure failure (not a needs-human verdict). No VERDICT was delivered.", stalls)
				applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; stopped as an infrastructure failure", note, human, fixerCause, func(tx pgx.Tx) error {
					if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
						return err
					}
					return StopInfraTx(ctx, tx, r.taskID, "changes_requested", note)
				})
				if err != nil {
					return err
				}
				if applied {
					log.Printf("pipeline: dispatch: watchdog retired frozen fixer %s on %s — first_token_stall retry cap (%d) exhausted, stopped as infra failure", r.agentID, r.taskID, respawnCap)
					killReviewerPane(sessionName, r.session, r.window, killWindow)
				}
				continue
			}
		}
		spent, err := CountFreezeRetires(ctx, pool, r.taskID, fixPrefix)
		if err != nil {
			return err
		}
		if spent >= respawnCap && fixerCause == CauseTrueFreeze {
			// Budget spent — park instead of re-arming. Same episode release
			// as the respawn arm, so a human flipping the task back to
			// changes_requested re-arms clean.
			note := fmt.Sprintf("watchdog: fixer frozen (round %d) — %s%s; %d episode re-arms already spent, parking needs-human (no VERDICT landed)", r.round, freezeCause(idle, spawn), stallNote, spent)
			human := fmt.Sprintf("the fixer hung %d times (each ~%s with no activity) — the machine gave up and is waiting for you. No VERDICT was delivered.", spent, DurHuman(idle))
			applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; parked needs-human", note, human, fixerCause, func(tx pgx.Tx) error {
				if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
					return err
				}
				return ParkEpisodeTx(ctx, tx, r.taskID, "changes_requested", note)
			})
			if err != nil {
				return err
			}
			if applied {
				log.Printf("pipeline: dispatch: watchdog retired frozen fixer %s on %s — respawn cap (%d) reached, parked needs-human", r.agentID, r.taskID, respawnCap)
				killReviewerPane(sessionName, r.session, r.window, killWindow)
				fan.notify(ctx, pool, r.taskID, fmt.Sprintf("The fixer hung repeatedly (round %d, respawn cap %d) — the machine gave up and is waiting for you.", r.round, respawnCap))
			}
			continue
		}
		note := fmt.Sprintf("watchdog: fixer frozen (round %d) — %s%s; auto-retired, fix episode re-armed", r.round, freezeCause(idle, spawn), stallNote)
		human := fmt.Sprintf("the fixer went silent (~%s with no activity) — retired it and re-armed the fix round with a fresh fixer. No action needed.", DurHuman(idle))
		// MAQ-54: same re-arm contract as the silent-success arm — where the
		// fixer pass cannot re-derive the episode (superseded: no
		// request_changes verdict behind it), the requeue to ready IS the
		// transition. A true freeze still burns its budget either way (the
		// observation row below carries cause=true_freeze).
		superseded, err := fixerEpisodeSuperseded(ctx, pool, r.taskID)
		if err != nil {
			return err
		}
		if superseded {
			note = fmt.Sprintf("watchdog: fixer frozen (round %d) — %s%s; auto-retired, episode re-armed via ready requeue (no request_changes verdict behind it — the fixer leg cannot re-derive)", r.round, freezeCause(idle, spawn), stallNote)
			human = fmt.Sprintf("the fixer went silent (~%s with no activity) — retired it and returned the task to the ready queue; a fresh worker picks it up and re-derives the round. No action needed.", DurHuman(idle))
		}
		disposition := "retired and re-armed"
		if superseded {
			disposition = "retired; returned to the ready queue"
		}
		applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, disposition, note, human, fixerCause, func(tx pgx.Tx) error {
			// Release the episode: fixerCandidatesSQL keys on the round's
			// fix row, so deleting it lets the next fixerPass mint a fresh
			// fixer (-rN) for the SAME round. The frozen agent's own fix
			// prompt row is already gone (RetireFrozenAgent drops its
			// undriven prompts), so the re-armed episode re-enqueues clean.
			if err := releaseFixEpisodeTx(ctx, tx, r.taskID); err != nil {
				return err
			}
			if !superseded {
				return nil
			}
			return requeueFixerEpisodeTx(ctx, tx, r.taskID)
		})
		if err != nil {
			return err
		}
		if applied {
			if superseded {
				log.Printf("pipeline: dispatch: watchdog retired frozen fixer %s on %s — episode re-armed via ready (fixer leg cannot re-derive; scheduler re-claims)", r.agentID, r.taskID)
			} else {
				log.Printf("pipeline: dispatch: watchdog retired frozen fixer %s on %s — episode re-armed", r.agentID, r.taskID)
			}
			killReviewerPane(sessionName, r.session, r.window, killWindow)
		}
	}
	return nil
}

// releaseFixEpisodeTx deletes the CURRENT round's fix row inside a freeze
// retire's tx — the episode release both fixer arms share.
// fixerCandidatesSQL keys on this row, so deleting it lets fixerPass mint a
// fresh fixer (-rN) for the SAME round; the frozen agent's own fix prompt
// row is already gone (RetireFrozenAgent drops undriven prompts), so the
// re-armed episode re-enqueues clean.
func releaseFixEpisodeTx(ctx context.Context, tx pgx.Tx, taskID string) error {
	var round int
	if err := tx.QueryRow(ctx,
		`SELECT review_rounds FROM tasks WHERE id = $1 FOR UPDATE`, taskID).Scan(&round); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		DELETE FROM task_context
		WHERE task_id = $1 AND kind = 'fix' AND content = $2
	`, taskID, fmt.Sprintf("round %d", round))
	return err
}

// RetireFrozenAgent retires one frozen agent row: guarded status→dead (the
// exactly-once 🆘 dedup — only the transition's winner notifies), a
// task_context observation for downstream attempts, and deletion of the
// agent's undriven task prompts (the rationale lives on
// retireFrozenAgentTx). applied=false when the row raced to dead elsewhere
// (no notification). note is the machine-ledger observation; human is the
// plain-language sentence the 🆘 carries (MAQ-37 — ids and timings live in
// the ledger, prose in the notification).
func RetireFrozenAgent(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, note, human string) (bool, error) {
	return retireFrozenAgentTx(ctx, pool, agentID, taskID, "retired", note, human, "", nil)
}

// RetireFrozenAgentCleanup is RetireFrozenAgent with a same-tx cleanup hook,
// for retires whose re-dispatch needs an episode-row release (the fixer
// arms delete the round's fix row with it) — atomic with the guarded
// retire, so a raced no-op never releases an episode it didn't win.
func RetireFrozenAgentCleanup(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, note, human string, cleanup func(pgx.Tx) error) (bool, error) {
	return retireFrozenAgentTx(ctx, pool, agentID, taskID, "retired", note, human, "", cleanup)
}

// RetireFrozenAgentCause is RetireFrozenAgentCleanup with the ADR-0008
// freeze cause riding the observation row (task_context.cause):
// CauseSilentSuccess (no respawn budget burn) or CauseTrueFreeze (counts
// against the cap). Empty cause = unclassified (pre-ADR callers). The human
// sentence contract is RetireFrozenAgent's (MAQ-37). disposition is the
// arm's plain-language outcome and renders after the role in the 🆘 headline
// (e.g. "retired and re-armed", "retired; parked needs-human") — each arm
// passes what it actually did, never a role-wide default.
func RetireFrozenAgentCause(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, disposition, note, human, cause string, cleanup func(pgx.Tx) error) (bool, error) {
	return retireFrozenAgentTx(ctx, pool, agentID, taskID, disposition, note, human, cause, cleanup)
}

// retireFrozenAgentTx is the shared retire: one tx — guarded status→dead,
// an 'observation' row for downstream attempts, deletion of the agent's
// undriven task prompts, then the optional cleanup hook. The 🆘 fires only
// after commit, so the guarded retire's single-winner UPDATE is the
// exactly-once dedup.
//
// The prompt deletion is what makes in-place re-dispatch safe for
// episode-keyed roles: a respawned fixer/merger re-enqueues the SAME
// dedup key (fix:<task>:<round>, merger:<task>:<entry>:<attempt>) and the
// frozen agent's stale row would otherwise shadow it forever (EnqueueInbox
// ON CONFLICT DO NOTHING points at the dead pane). A frozen agent by
// definition never acted on its prompt — zero/stale outbox is the freeze
// premise — so the rows are undriven and safe to drop. Implementors don't
// need it (the scheduler's Upsert repoints) and reviewers grow a fresh
// round key, but uniformity costs nothing and un-wedges every shape.
func retireFrozenAgentTx(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, disposition, note, human, cause string, extra func(pgx.Tx) error) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	applied, err := retireAgentRowTx(ctx, tx, agentID, taskID, note, cause, extra)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, nil // raced to dead elsewhere — no notification
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	// ADR-0032: capture the leg's host-side transcript at the freeze/retire
	// transition, after the row update commits but before the caller kills
	// the pane/VM. The sweep is the backstop; this narrows the destroy race.
	captureTranscriptAtTransition(ctx, agentID, "freeze")
	// MAQ-22/MAQ-31: the guarded retire above fired exactly once, so the
	// 🆘 does too — inside the applied branch, never on a raced no-op.
	// The note (ids, timings) went to the task_context ledger above; the
	// notification carries only the human sentence (MAQ-37). Links ride
	// via NotifyTask's decoration.
	notifyTaskf(ctx, pool, taskID, "🆘 %s — %s: %s", retiredAction(agentID, disposition), TaskTitle(ctx, pool, taskID), human)
	return true, nil
}

// retireAgentRowTx is the transaction-scoped retire shared by the watchdog
// and the --force state transition: guarded status→dead, observation,
// undriven task prompts dropped, stall card resolved. It does not commit,
// notify or kill the pane — callers own those steps so the force arm can
// retire every live fixer inside ONE transaction with the task transition.
func retireAgentRowTx(ctx context.Context, tx pgx.Tx, agentID, taskID, note, cause string, extra func(pgx.Tx) error) (bool, error) {
	// MAQ-38: the retire also releases the tmux_window binding. A dead row
	// holding @N is a collision timebomb — tmux window ids restart with the
	// tmux server, and the next pane to draw that id would share it with a
	// corpse (monitor attribution, transcript liveness and pane kills all
	// resolve through this binding).
	tag, err := tx.Exec(ctx, `
		UPDATE agents SET status='dead', last_seen=NOW(), tmux_window='', instance_ref=''
		WHERE id=$1 AND status <> 'dead'
	`, agentID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil // raced to dead elsewhere — no notification
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, $2, 'observation', $3, NULLIF($4, ''))
	`, taskID, agentID, note, cause); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM agent_inbox WHERE agent_id = $1 AND origin_channel = 'task'
	`, agentID); err != nil {
		return false, err
	}
	// MAQ-324: a retired leg can never produce its first token — resolve the
	// open first_token_stall card the sidecar's give-up path filed for it.
	// A respawn that stalls again files its own card under the fresh -rN id,
	// so recurring cards stay the systemic-outage signal they exist to be.
	if _, err := tx.Exec(ctx, `
		UPDATE operator_cards
		SET    status = 'resolved', resolved_by = 'watchdog:retired', resolved_at = NOW()
		WHERE  kind = $2 AND agent_id = $1 AND status = 'open'
	`, agentID, StallCardKind); err != nil {
		return false, err
	}
	if extra != nil {
		if err := extra(tx); err != nil {
			return false, err
		}
	}
	return true, nil
}
