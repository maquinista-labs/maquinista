// Review dispatch (EX-03/EX-04, ADR-0005): pipeline tasks completing their
// worker enter 'review' (done-path branch in db.MarkDone). This loop
//
//  1. proves the branch compiles on the host (build + vet) before any
//     reviewer leg spawns — red trees go back to implementation without
//     spending a review round (MAQ-362),
//  2. spawns a fresh, zero-author reviewer agent per review task (soul
//     template pipeline-reviewer, runner/model resolved from the template's
//     frozen extras contract),
//  3. heals a missing review prompt (crash between spawn and enqueue),
//  4. parses the reviewer's outbox for the contract verdict line and
//     transitions the task,
//  5. spawns a fresh fixer per changes_requested episode (pipeline-fixer
//     soul, same worktree) fed with the reviewer's findings — the fixer
//     completes via maquinista-done, which re-enters 'review' through the
//     done-path branch and closes the loop,
//  6. caps the loop: a request_changes landing at/after the review-round cap
//     parks the task in Needs Human instead of cycling forever,
//  7. freeze-watchdogs silent agents via agent_outbox freshness (MAQ-31):
//     a frozen reviewer/fixer is auto-retired and its work re-dispatches
//     in place (see freeze.go).
//
// The board mirror is purely derived (sync.go DerivedState) — dispatch never
// talks to the ticket system and holds no provider dependency.
package pipeline

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	gitrepo "github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
	"github.com/maquinista-labs/maquinista/internal/proofcontract"
)

// Verdict vocabulary — frozen contract (role-souls AC 8, arch/pipeline.md).
const (
	VerdictApprove        = "approve"
	VerdictRequestChanges = "request_changes"
	VerdictNeedsHuman     = "needs_human"
)

// ReviewerSoulTemplate is the soul template dispatch clones per reviewer
// (migration 035). Dispatch reads its extras and never writes templates.
const ReviewerSoulTemplate = "pipeline-reviewer"

// FixerSoulTemplate is the soul template dispatch clones per fixer episode
// (migration 035): resolve the reviewer's findings in the SAME worktree/PR.
const FixerSoulTemplate = "pipeline-fixer"

// MergerSoulTemplate is the soul template dispatch (and the comment-command
// resolve verb) clones per merge/resolve session (migration 035): rebase,
// gate, propose — merge only on operator approve.
const MergerSoulTemplate = "pipeline-merger"

// reviewerRole / fixerRole are the agents.role values for dispatched
// pipeline agents.
const (
	reviewerRole = "reviewer"
	fixerRole    = "fixer"
	mergerRole   = "merger"
)

// DefaultMaxReviewRounds is the fixer-loop cap (ADR-0005 AC 7): the
// request_changes that lands when a task has already burned this many review
// rounds parks it in Needs Human instead of changes_requested.
const DefaultMaxReviewRounds = 3

// queryRow is the minimal surface shared by *pgxpool.Pool and pgx.Tx for
// single-row reads inside or outside a tx.
type queryRow interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var (
	// MAQ-304 (live-found): models wrap the verdict line in markdown emphasis
	// (`**VERDICT: merged**`) — the vocabulary stays strict, the LINE may
	// carry up to two asterisks on each side.
	verdictRe    = regexp.MustCompile(`(?m)^[ \t]*\*{0,2}[ \t]*VERDICT:[ \t]*(approve|request_changes|needs_human)[ \t]*\*{0,2}[ \t]*$`)
	verdictAnyRe = regexp.MustCompile(`(?m)^[ \t]*\*{0,2}[ \t]*VERDICT:`)
)

// ParseVerdict extracts the contract verdict line from reviewer output.
// The reviewer soul ends its session with exactly one such line; matching is
// line-anchored with the exact three-value vocabulary. Returns ok=false when
// no well-formed verdict line is present.
func ParseVerdict(text string) (string, bool) {
	m := verdictRe.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// HasMalformedVerdictLine reports contract-violating output: a line prefixed
// VERDICT: that the strict parser rejects (wrong case, unknown value, missing
// space). Logged loudly by the verdict pass; never transitions a task.
func HasMalformedVerdictLine(text string) bool {
	return verdictAnyRe.MatchString(text) && !verdictRe.MatchString(text)
}

// DispatchConfig carries the dispatch loop's knobs.
type DispatchConfig struct {
	// Interval between passes (default 10s, same cadence as sync).
	Interval time.Duration
	// IdleAfter is the freeze silence bound (MAQ-31): a live pipeline agent
	// with no agent_outbox row AND no transcript growth for this long —
	// past SpawnGrace — is frozen and auto-retired, its work re-dispatched
	// (default 30m, MAQUINISTA_WATCHDOG_IDLE).
	IdleAfter time.Duration
	// SpawnGrace is the newborn exemption (MAQ-31): agents younger than
	// this are never frozen — a fresh spawn has no signal on either
	// channel yet while pi cold-boots (default 10m,
	// MAQUINISTA_WATCHDOG_SPAWN).
	SpawnGrace time.Duration
	// MaxReviewRounds is the fixer-loop cap (default 3,
	// MAQUINISTA_REVIEW_ROUNDS_MAX).
	MaxReviewRounds int
	// MaxDispatchAttempts is the reviewer-dispatch retry cap (MAQ-297):
	// consecutive spawn failures for the same review episode park the task
	// pending_approval instead of looping the dispatch pass forever
	// (default 6, MAQUINISTA_DISPATCH_ATTEMPTS_MAX).
	MaxDispatchAttempts int
	// RespawnCap bounds the freeze→respawn circuit (MAQ-31): after this
	// many watchdog retires of the same episode — task+round for the
	// reviewer/fixer arms, task for the implementor arm — the next freeze
	// parks needs-human instead of re-dispatching (default 3,
	// MAQUINISTA_WATCHDOG_RESPAWN_CAP). The deliberate successor of the old
	// stall watchdog's accidental circuit breaker against systemic outages.
	RespawnCap int
	// SessionName is the tmux session reviewers run in (window cleanup).
	SessionName string
	// ImplementorIdleAfter is the stuck-implementor self-heal bound (MAQ-14):
	// when a reviewer/fixer spawn fails on uq_agents_task_live and the
	// blocking live row is the task's implementor with no outbox activity
	// for this long, the row is auto-retired so the pipeline proceeds
	// (default 10m, MAQUINISTA_IMPLEMENTOR_IDLE_AFTER).
	ImplementorIdleAfter time.Duration
	// Gh drives the MAQ-16 PR surface: posting the round's verdict comment
	// and reading human PR comments into the next round's prompt. nil
	// disables both (flows skip silently — GitHub stays optional).
	Gh GhRunner
	// Prov is the ticket provider the MAQ-34 park fan-out comments the
	// mapped issue through (nil — or a provider without IssueCommenter —
	// degrades to the Telegram + PR surfaces only).
	Prov TicketProvider
	// Card posts the MAQ-333 Approvals-topic card on every park fan-out
	// (the bot's ApprovalHandler, wired at the cmd layer). nil skips the
	// card leg — the fan-out's other surfaces are unaffected.
	Card ApprovalCardPoster
}

// DefaultImplementorIdleAfter is the MAQ-14 self-heal bound: an implementor
// whose pane streamed nothing for this long after the task reached 'review'
// has ended its turn without retiring.
const DefaultImplementorIdleAfter = 10 * time.Minute

// DefaultMaxDispatchAttempts bounds consecutive reviewer spawn failures for
// one review episode (MAQ-297). At the cap the task parks pending_approval:
// the failure is not transient, and an endless 10 s log loop is not a state
// transition. Six ticks is one minute at the default cadence.
const DefaultMaxDispatchAttempts = 6

// DefaultDispatchConfig returns the documented defaults.
func DefaultDispatchConfig(sessionName string) DispatchConfig {
	idle, spawn := DefaultFreezeIdle, DefaultFreezeSpawn
	return DispatchConfig{
		Interval:             10 * time.Second,
		IdleAfter:            idle,
		SpawnGrace:           spawn,
		MaxReviewRounds:      DefaultMaxReviewRounds,
		MaxDispatchAttempts:  DefaultMaxDispatchAttempts,
		RespawnCap:           DefaultFreezeRespawnCap,
		SessionName:          sessionName,
		ImplementorIdleAfter: DefaultImplementorIdleAfter,
	}
}

// DispatchConfigFromEnv applies MAQUINISTA_WATCHDOG_IDLE,
// MAQUINISTA_WATCHDOG_SPAWN, MAQUINISTA_WATCHDOG_RESPAWN_CAP,
// MAQUINISTA_REVIEW_ROUNDS_MAX, MAQUINISTA_DISPATCH_ATTEMPTS_MAX and
// MAQUINISTA_IMPLEMENTOR_IDLE_AFTER over the defaults.
func DispatchConfigFromEnv(sessionName string) DispatchConfig {
	cfg := DefaultDispatchConfig(sessionName)
	cfg.IdleAfter, cfg.SpawnGrace = FreezeBoundsFromEnv()
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_IMPLEMENTOR_IDLE_AFTER")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.ImplementorIdleAfter = d
		} else {
			log.Printf("pipeline: dispatch: invalid MAQUINISTA_IMPLEMENTOR_IDLE_AFTER %q, using %s", v, cfg.ImplementorIdleAfter)
		}
	}
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_REVIEW_ROUNDS_MAX")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxReviewRounds = n
		} else {
			log.Printf("pipeline: dispatch: invalid MAQUINISTA_REVIEW_ROUNDS_MAX %q, using %d", v, cfg.MaxReviewRounds)
		}
	}
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_DISPATCH_ATTEMPTS_MAX")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxDispatchAttempts = n
		} else {
			log.Printf("pipeline: dispatch: invalid MAQUINISTA_DISPATCH_ATTEMPTS_MAX %q, using %d", v, cfg.MaxDispatchAttempts)
		}
	}
	if v := strings.TrimSpace(os.Getenv(FreezeRespawnCapEnv)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.RespawnCap = n
		} else {
			log.Printf("pipeline: dispatch: invalid %s %q, using %d", FreezeRespawnCapEnv, v, cfg.RespawnCap)
		}
	}
	return cfg
}

// ReviewSpawnParams carries what the spawner needs to materialize one
// dispatched pane (reviewer or fixer). AgentID is pre-minted by dispatch;
// Role/SoulTemplateID are set by the dispatch passes (reviewer defaults kept
// for EX-03-era callers that leave them empty).
type ReviewSpawnParams struct {
	AgentID        string
	TaskID         string
	WorktreePath   string
	Role           string // "reviewer" (default) or "fixer"
	SoulTemplateID string // "" = pipeline-reviewer
	RunnerType     string // extras default_runner override ("" = cfg default)
	Model          string // resolved from reasoning_class ("" = runner default)
}

// ReviewSpawner materializes a reviewer agent: agents row (task-bound,
// role reviewer), soul clone, tmux pane, sidecar inbox goroutine.
// Implementations wrap agentspawn.SpawnFresh.
type ReviewSpawner interface {
	SpawnReviewer(ctx context.Context, p ReviewSpawnParams) error
}

// ReviewSpawnerFunc adapts a function to ReviewSpawner.
type ReviewSpawnerFunc func(ctx context.Context, p ReviewSpawnParams) error

// SpawnReviewer implements ReviewSpawner.
func (f ReviewSpawnerFunc) SpawnReviewer(ctx context.Context, p ReviewSpawnParams) error {
	return f(ctx, p)
}

// RunDispatch runs the dispatch loop until ctx is cancelled. killWindow is
// best-effort reviewer pane cleanup (tmux.KillWindow-shaped); nil skips it.
func RunDispatch(ctx context.Context, pool *pgxpool.Pool, cfg DispatchConfig, spawn ReviewSpawner, killWindow func(session, windowID string) error) {
	if cfg.Interval <= 0 {
		cfg.Interval = 10 * time.Second
	}
	if cfg.IdleAfter <= 0 {
		cfg.IdleAfter = DefaultFreezeIdle
	}
	if cfg.SpawnGrace <= 0 {
		cfg.SpawnGrace = DefaultFreezeSpawn
	}
	if cfg.MaxReviewRounds <= 0 {
		cfg.MaxReviewRounds = DefaultMaxReviewRounds
	}
	if cfg.MaxDispatchAttempts <= 0 {
		cfg.MaxDispatchAttempts = DefaultMaxDispatchAttempts
	}
	if cfg.ImplementorIdleAfter <= 0 {
		cfg.ImplementorIdleAfter = DefaultImplementorIdleAfter
	}
	// MAQ-34: one fan-out instance serves every park arm of the loop.
	fan := parkFanout{gh: ghPoster(cfg.Gh), prov: cfg.Prov, card: cfg.Card}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := orphanSweepPass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: orphan sweep pass: %v", err)
		}
		// MAQ-466: a failed implementor infra stop is terminal for that leg but
		// not for the work. Re-arm it once so the scheduler can claim a fresh
		// leg instead of leaving the card stranded where no loop reads it.
		if err := recoverInfraFailedPass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: infra-failure recovery pass: %v", err)
		}
		// MAQ-362: prove the review candidate compiles (build + vet) on the
		// host BEFORE any reviewer leg spawns. Red trees go back to
		// implementation without spending a review round; infra trouble parks
		// without a code verdict.
		if err := preReviewGatePass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: pre-review gate pass: %v", err)
		}
		if err := dispatchPassWith(ctx, pool, cfg.Gh, spawn, cfg.ImplementorIdleAfter, cfg.MaxDispatchAttempts, fan); err != nil {
			log.Printf("pipeline: dispatch: spawn pass: %v", err)
		}
		if err := promptPass(ctx, pool, cfg.Gh); err != nil {
			log.Printf("pipeline: dispatch: prompt pass: %v", err)
		}
		// MAQ-92: a fixer turn end with new commits is a completed fix
		// missing only the done verb — re-review immediately instead of
		// re-fixing the same findings. Runs before the nudge so the guard
		// (turn_end_nudged) is still free.
		if err := fixerTurnEndReReviewPass(ctx, pool, cfg.SessionName, killWindow); err != nil {
			log.Printf("pipeline: dispatch: fixer turn-end re-review pass: %v", err)
		}
		// ADR-0008 F3: one-shot completion nudges for review legs — runs
		// before the verdict pass so a turn-ended reviewer is re-prompted
		// within one tick of the signal landing.
		if err := nudgePass(ctx, pool, cfg.IdleAfter, cfg.SpawnGrace); err != nil {
			log.Printf("pipeline: dispatch: nudge pass: %v", err)
		}
		if err := verdictPass(ctx, pool, cfg.Gh, fan, cfg.MaxReviewRounds, cfg.SessionName, killWindow); err != nil {
			log.Printf("pipeline: dispatch: verdict pass: %v", err)
		}
		if err := fixerPassWith(ctx, pool, cfg.Gh, spawn, cfg.ImplementorIdleAfter, cfg.MaxDispatchAttempts, fan); err != nil {
			log.Printf("pipeline: dispatch: fixer pass: %v", err)
		}
		if err := mergerPassWith(ctx, pool, spawn, fan, cfg.SessionName, killWindow); err != nil {
			log.Printf("pipeline: dispatch: merger spawn pass: %v", err)
		}
		if err := mergerVerdictPass(ctx, pool, cfg.SessionName, killWindow, fan, cfg.Gh); err != nil {
			log.Printf("pipeline: dispatch: merger verdict pass: %v", err)
		}
		if err := mergerResolveVerdictPass(ctx, pool, cfg.SessionName, killWindow, fan, cfg.Gh); err != nil {
			log.Printf("pipeline: dispatch: resolve verdict pass: %v", err)
		}
		// MAQ-427: turn the monitor's fresh egress-loss signal into a leg
		// transition before the freeze watchdog can burn the respawn budget.
		// Runs after the verdict passes so a verdict that landed before the
		// loss is still counted.
		if err := egressPass(ctx, pool, cfg.SessionName, killWindow); err != nil {
			log.Printf("pipeline: dispatch: egress pass: %v", err)
		}
		if err := mergerWatchdogPass(ctx, pool, cfg.IdleAfter, cfg.SpawnGrace, cfg.SessionName, killWindow, fan); err != nil {
			log.Printf("pipeline: dispatch: merger watchdog pass: %v", err)
		}
		if err := watchdogPass(ctx, pool, cfg.IdleAfter, cfg.SpawnGrace, cfg.RespawnCap, cfg.SessionName, killWindow, fan); err != nil {
			log.Printf("pipeline: dispatch: watchdog pass: %v", err)
		}
		// MAQ-54 belt: a spawn-expecting state with no live agent past the
		// spawn grace is a dropped dispatch — one needs-human note, exactly
		// once per drop episode. After the watchdog so its transitions land
		// first; the bound is the same spawn grace newborns may boot in.
		if err := dispatchLivenessPass(ctx, pool, cfg.SpawnGrace); err != nil {
			log.Printf("pipeline: dispatch: liveness pass: %v", err)
		}
		// MAQ-93 bridge-stall belt: a heartbeat stale past its bound is a
		// dead or blind intake bridge — one 🆘 per stall episode. Notify-only;
		// a disabled bridge (no heartbeat row) is a no-op.
		if err := bridgeLivenessPass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: bridge liveness pass: %v", err)
		}
		if err := mergeEnqueuePass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: merge enqueue pass: %v", err)
		}
		// MAQ-326 finding B: a ready_to_merge task with NO open_pr intent row
		// (landed under a pre-MAQ-320 binary) is invisible to the drainer and
		// the merge enqueue pass — mint the missing intent so the standard
		// drain discharges the obligation. Before the belt below so repair
		// precedes the alert.
		if err := readyIntentBackfillPass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: ready-intent backfill pass: %v", err)
		}
		// MAQ-318 belt: a task sitting ready_to_merge with no recorded PR is
		// invisible to the merge queue (the enqueue pass skips it) — one ⏳
		// per stint past the bound. After the enqueue and backfill passes so
		// their transitions land first and the belt reads post-pass state.
		if err := readyNoPRAlertPass(ctx, pool); err != nil {
			log.Printf("pipeline: dispatch: ready-no-pr alert pass: %v", err)
		}
	}
}

// reviewCandidate is a pipeline task in 'review' without a live reviewer.
const reviewCandidatesSQL = `
SELECT t.id, t.worktree_path
FROM tasks t
WHERE t.status = 'review'
  AND t.metadata->>'ticket_issue_id' IS NOT NULL
  AND t.worktree_path IS NOT NULL AND t.worktree_path <> ''
  AND NOT EXISTS (
        SELECT 1 FROM agents a
        WHERE a.task_id = t.id AND a.status <> 'dead' AND a.role = '` + reviewerRole + `')`

func dispatchPass(ctx context.Context, pool *pgxpool.Pool, g GhRunner, spawn ReviewSpawner, idleAfter time.Duration) error {
	return dispatchPassWith(ctx, pool, g, spawn, idleAfter, DefaultMaxDispatchAttempts, parkFanout{})
}

// dispatchPassWith is the configured form used by RunDispatch. dispatchPass
// keeps the old signature for the existing test seams; both share one body so
// the retry cap cannot drift between production and tests.
func dispatchPassWith(ctx context.Context, pool *pgxpool.Pool, g GhRunner, spawn ReviewSpawner, idleAfter time.Duration, maxAttempts int, fan parkFanout) error {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxDispatchAttempts
	}
	rows, err := pool.Query(ctx, reviewCandidatesSQL)
	if err != nil {
		return err
	}
	type cand struct{ taskID, worktree string }
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.taskID, &c.worktree); err != nil {
			rows.Close()
			return err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, c := range cands {
		// MAQ-485: a poisoned (non-positive) PR number is healed by adopting
		// the real PR on the task branch before any gh call. A heal failure is
		// counted by the same bounded dispatch ledger as a spawn failure — it
		// must never become an unbounded 10 s retry loop.
		if _, healErr := healPoisonedPRURL(ctx, pool, g, c.taskID, c.worktree); healErr != nil {
			log.Printf("pipeline: dispatch: %s poisoned pr_url heal failed — reviewer not spawned: %v", c.taskID, healErr)
			parked, ferr := recordDispatchFailureFor(ctx, pool, c.taskID, "sync", healErr, maxAttempts, fan, "review", "reviewer")
			if ferr != nil {
				log.Printf("pipeline: dispatch: record dispatch failure %s: %v", c.taskID, ferr)
			} else if parked {
				log.Printf("pipeline: dispatch: reviewer dispatch failed %d times on %s — parked pending_approval", maxAttempts, c.taskID)
			}
			continue
		}
		// MAQ-435: judge the pushed PR head, never a stale local checkout.
		// A sync failure refuses this leg for the tick instead of letting it
		// read an unknown tree; the bounded retry ledger below prevents an
		// endless retry loop.
		headSHA, synced, syncErr := syncWorktreeToPRHead(ctx, pool, g, c.taskID, c.worktree)
		if syncErr != nil {
			log.Printf("pipeline: dispatch: %s worktree sync to PR head failed — reviewer not spawned: %v", c.taskID, syncErr)
			parked, ferr := recordDispatchFailureFor(ctx, pool, c.taskID, "sync", syncErr, maxAttempts, fan, "review", "reviewer")
			if ferr != nil {
				log.Printf("pipeline: dispatch: record dispatch failure %s: %v", c.taskID, ferr)
			} else if parked {
				log.Printf("pipeline: dispatch: reviewer dispatch failed %d times on %s — parked pending_approval", maxAttempts, c.taskID)
			}
			continue
		}
		// MAQ-364: a review task whose branch carries no delivered artifact
		// cannot produce a reviewable round — re-dispatch it before minting a
		// reviewer (and before spending a review round on a zero diff).
		if gateReviewDelivery(ctx, pool, c.taskID, c.worktree) {
			continue
		}
		// MAQ-362: a reviewer leg is spawned only for a tree the host has
		// proven compiles. In production preReviewGatePass already ran this
		// tick (and left a SHA-keyed pass marker); this call is the seam's
		// safety net and makes dispatchPass/direct callers gate too. A
		// non-git fixture worktree is skipped by the gate itself.
		allowed, gateErr := gateOneReviewCandidate(ctx, pool, c.taskID, c.worktree)
		if gateErr != nil {
			log.Printf("pipeline: dispatch: pre-review gate %s: %v", c.taskID, gateErr)
		}
		if !allowed {
			continue
		}
		author, err := taskAuthor(ctx, pool, c.taskID)
		if err != nil {
			// A real lookup failure is transient DB trouble, not a review
			// verdict: log it and keep the spawn path moving. An absent
			// author is not an error at all (taskAuthor returns "").
			log.Printf("pipeline: dispatch: author lookup %s: %v", c.taskID, err)
		}
		agentID, err := mintReviewerID(ctx, pool, c.taskID)
		if err != nil {
			log.Printf("pipeline: dispatch: mint %s: %v", c.taskID, err)
			continue
		}
		if synced {
			recordPRHead(ctx, pool, c.taskID, agentID, headSHA)
		}
		// Zero-author guard (fresh-mint makes this structural; the explicit
		// check catches identity pathologies). Violation → Needs Human.
		if agentID == author {
			log.Printf("pipeline: dispatch: zero-author violation on %s (reviewer %s == author) — parking needs_human", c.taskID, agentID)
			_, _ = pool.Exec(ctx, `UPDATE tasks SET status='pending_approval' WHERE id=$1 AND status='review'`, c.taskID)
			continue
		}
		// MAQ-363: PR hygiene is machine-owned. Repair title/body BEFORE the
		// reviewer leg; an unrepairable shape parks as a mechanical failure
		// (never a reviewer request_changes, never a consumed round).
		if !preReviewPRLint(ctx, pool, g, c.taskID, c.worktree, fan) {
			continue
		}
		runnerType, model, err := resolveTemplateExec(ctx, pool)
		if err != nil {
			log.Printf("pipeline: dispatch: resolve exec for %s: %v", c.taskID, err)
		}
		err = spawn.SpawnReviewer(ctx, ReviewSpawnParams{
			AgentID:        agentID,
			TaskID:         c.taskID,
			WorktreePath:   c.worktree,
			Role:           reviewerRole,
			SoulTemplateID: ReviewerSoulTemplate,
			RunnerType:     runnerType,
			Model:          model,
		})
		if err != nil {
			if handleUniqueLiveBlocker(ctx, pool, c.taskID, err, idleAfter, "reviewer") {
				continue
			}
			// Includes the cross-process unique-live loss; next tick retries.
			log.Printf("pipeline: dispatch: spawn reviewer %s for %s: %v", agentID, c.taskID, err)
			parked, ferr := recordDispatchFailureFor(ctx, pool, c.taskID, agentID, err, maxAttempts, fan, "review", "reviewer")
			if ferr != nil {
				log.Printf("pipeline: dispatch: record dispatch failure %s: %v", c.taskID, ferr)
			} else if parked {
				log.Printf("pipeline: dispatch: reviewer dispatch failed %d times on %s — parked pending_approval", maxAttempts, c.taskID)
			}
			continue
		}
		clearDispatchFailures(ctx, pool, c.taskID)
		round, err := dispatchReviewerRound(ctx, pool, g, agentID, c.taskID)
		if err != nil {
			log.Printf("pipeline: dispatch: record round %s: %v", c.taskID, err)
			continue
		}
		// MAQ-25: the round's pickup marker on the PR — best effort, before
		// the reviewer starts work (a dead GitHub path never blocks the round).
		postPickupComment(ctx, pool, g, c.taskID,
			reviewPickupNeedle(round), reviewPickupBody(taskIssueKey(ctx, pool, c.taskID), round))
		log.Printf("pipeline: dispatch: spawned reviewer %s for task %s (worktree %s)", agentID, c.taskID, c.worktree)
	}
	return nil
}

const dispatchFailureKind = "dispatch_failure"

// recordDispatchFailure is the original reviewer-arm wrapper (MAQ-297): it
// keeps the historical signature for callers that only know the reviewer
// leg.
func recordDispatchFailure(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string, cause error, maxAttempts int, fan parkFanout) (bool, error) {
	return recordDispatchFailureFor(ctx, pool, taskID, agentID, cause, maxAttempts, fan, "review", "reviewer")
}

// recordDispatchFailureFor records one reviewer/fixer dispatch failure and,
// once the task's consecutive failures reach maxAttempts, parks it
// pending_approval in the same tx (MAQ-297, generalized to sync/heal
// refusals by MAQ-485). status is the state the candidate must still be in
// (review for the reviewer arm, changes_requested for the fixer arm); arm
// is the human label used in the ledger and notification. The marker rows
// are anchored on the task's review episode (the latest done_at): a task
// re-entering review through the done path starts with a fresh budget, and a
// successful spawn clears them. The park row is an observation (the ledger
// keeps the failure), and the guarded status UPDATE is the exactly-once gate
// for the notification and fan-out. Returns parked=true only for the call
// that performed the park.
func recordDispatchFailureFor(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string, cause error, maxAttempts int, fan parkFanout, status, arm string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, NULL, $2, $3)
	`, taskID, dispatchFailureKind,
		fmt.Sprintf("%s dispatch attempt %s failed: %v", arm, agentID, cause)); err != nil {
		return false, err
	}

	var failures int
	if err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM task_context f
		JOIN tasks t ON t.id = f.task_id
		WHERE f.task_id = $1 AND f.kind = $2
		  AND f.created_at >= COALESCE(t.done_at, t.created_at)
	`, taskID, dispatchFailureKind).Scan(&failures); err != nil {
		return false, err
	}
	if failures < maxAttempts {
		return false, tx.Commit(ctx)
	}

	tag, err := tx.Exec(ctx,
		`UPDATE tasks SET status = 'pending_approval' WHERE id = $1 AND status = $2`, taskID, status)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, tx.Commit(ctx) // raced out of the candidate state — leave the marker as evidence
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, NULL, 'observation', $2)
	`, taskID,
		fmt.Sprintf("dispatch_failure: %d consecutive %s dispatch failures (last agent %s) — parked pending_approval (last error: %v)", failures, arm, agentID, cause)); err != nil {
		return false, err
	}
	// Clear the failure markers: a human requeue after fixing the cause must
	// get a full fresh budget, not an immediate re-park on stale attempts.
	if _, err := tx.Exec(ctx,
		`DELETE FROM task_context WHERE task_id = $1 AND kind = $2`, taskID, dispatchFailureKind); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}

	label := TaskTitle(ctx, pool, taskID)
	armLabel := arm
	if armLabel != "" {
		armLabel = strings.ToUpper(armLabel[:1]) + armLabel[1:]
	}
	notifyTaskf(ctx, pool, taskID,
		"🆘 %s dispatch failed — %s: failed %d times in a row — parked for a human instead of looping. The task is still in %s shape; fix the failure shown in the journal and requeue it, or approve/reject it as appropriate.",
		armLabel, label, failures, status)
	fan.notify(ctx, pool, taskID, fmt.Sprintf("%s dispatch failed %d times in a row — parked needs-human.", armLabel, failures))
	return true, nil
}

// clearDispatchFailures resets the retry budget after a successful spawn.
func clearDispatchFailures(ctx context.Context, pool *pgxpool.Pool, taskID string) {
	if _, err := pool.Exec(ctx,
		`DELETE FROM task_context WHERE task_id = $1 AND kind = $2`, taskID, dispatchFailureKind); err != nil {
		log.Printf("pipeline: dispatch: clear dispatch failures %s: %v", taskID, err)
	}
}

// ---- stuck-implementor self-heal (MAQ-14) -------------------------------
//
// A task flips to 'review' when its implementor runs set-pr — which records
// the PR but touches no agents row. Only a maquinista-done (or the
// `maquinista tasks release` cleanup) retires the implementor, and an
// implementor that ends its turn right after opening the PR leaves the row
// 'running' forever. The uq_agents_task_live index then blocks every
// reviewer/fixer spawn for the task until a human retires the row by hand.
// The self-heal: on a unique-live spawn failure, if the blocking live row IS
// the task's worker (implementor or healer — both are scheduler-spawned
// roles; the heal queue's rows wedged review before MAQ-271's round added
// them to this transition) and its last outbox activity is older than
// idleAfter, the turn is over for good — retire it (the guarded UPDATE fires
// at most once, which is also the exactly-once notification dedup) and let
// the next tick spawn the reviewer. Fresh, still-streaming workers are
// left alone; non-worker blockers (reviewer/fixer rows) keep the
// generic retry path.

// isUniqueLiveErr reports the one-live-agent-per-task violation
// (SQLSTATE 23505 on uq_agents_task_live) surfaced by the agents INSERT in
// SpawnFresh — the same shape EnsureAgent guards for the scheduler path.
func isUniqueLiveErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "uq_agents_task_live")
}

// workerLiveSQL: the live worker row (implementor or healer —
// CompletionRolesSQL; uq index guarantees at most one per task) bound to a
// task, with its outbox idleness in seconds — last agent_outbox write,
// falling back to started_at for agents that never streamed.
const workerLiveSQL = `
SELECT a.id,
       EXTRACT(EPOCH FROM NOW() - COALESCE(
             (SELECT MAX(o.created_at) FROM agent_outbox o WHERE o.agent_id = a.id),
             a.started_at))
FROM agents a
WHERE a.task_id = $1 AND a.status <> 'dead' AND a.role IN (` + CompletionRolesSQL + `)`

// retireStuckWorker retires the task's live worker row (implementor or
// healer) when it has been outbox-idle past idleAfter (see the package
// comment above). Returns retired=true when THIS call performed the retire
// (notification included); live=true when a live worker row exists but is
// not stale enough yet.
func retireStuckWorker(ctx context.Context, pool *pgxpool.Pool, taskID string, idleAfter time.Duration) (retired, live bool, err error) {
	var agentID string
	var idleSecs float64
	err = pool.QueryRow(ctx, workerLiveSQL, taskID).Scan(&agentID, &idleSecs)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil // blocker is a reviewer/fixer row — not ours
	}
	if err != nil {
		return false, false, err
	}
	if time.Duration(idleSecs*float64(time.Second)) < idleAfter {
		return false, true, nil // still streaming — keep retrying silently
	}
	tag, err := pool.Exec(ctx, `
		UPDATE agents SET status='dead', last_seen=NOW()
		WHERE id=$1 AND status <> 'dead' AND role IN (`+CompletionRolesSQL+`)
	`, agentID)
	if err != nil {
		return false, true, err
	}
	if tag.RowsAffected() == 0 {
		return false, true, nil // raced to dead elsewhere — no notification
	}
	// MAQ-37: prose, not the internal id — the retired row is identified as
	// the implementor (role), never as `implementor-<uuid>[-rN]`.
	notifyTaskf(ctx, pool, taskID, "🆘 Agent silent — %s: %s ended its turn without announcing completion (silent for ~%s) — retired it; review proceeds. If the PR looks complete, no action needed.",
		taskTitle(ctx, pool, taskID), roleHuman(agentID), DurHuman(idleAfter))
	return true, true, nil
}

// handleUniqueLiveBlocker classifies a spawn failure. When it is the
// unique-live violation it runs the stuck-worker self-heal and reports
// whether the caller should stay silent (retired, or worker still fresh);
// false means "not our case, log the error generically". A blocker that is
// not one of the task's workers (reviewer/fixer/merger rows) is not ours to
// retire, so it must reach the caller's retry accounting — otherwise a
// persistent non-worker blocker silently loops the tick forever, the same
// escape-free class as MAQ-297.
func handleUniqueLiveBlocker(ctx context.Context, pool *pgxpool.Pool, taskID string, err error, idleAfter time.Duration, arm string) bool {
	if !isUniqueLiveErr(err) {
		return false
	}
	retired, live, herr := retireStuckWorker(ctx, pool, taskID, idleAfter)
	if herr != nil {
		log.Printf("pipeline: dispatch: stuck-implementor check %s: %v", taskID, herr)
		return false
	}
	if retired {
		log.Printf("pipeline: dispatch: auto-retired stuck implementor on %s (%s spawn was uq_agents_task_live-blocked) — spawns next tick", taskID, arm)
	}
	// Fresh worker or handled retire: silent retry until the idle bound. A
	// non-worker blocker has no worker row (live=false) and falls through to
	// the caller's generic failure path.
	return live
}

// taskAuthor returns the agent whose output is under review. The canonical
// row is the latest task_context 'result' written by the done path. Reviews
// can also be entered without a usable one (a silent-success retire, a manual
// MarkReview, a PR-comment round, a purge that removed the row, or a result
// row whose agent_id was nulled) — that is NOT an error: fall back to the
// newest task_context row carrying any worker identity (history-driven), then
// to "" (no author to compare against — the fresh-mint zero-author guard is
// vacuous). MAQ-297: the old ErrNoRows propagation made every tick log the
// same lookup failure.
func taskAuthor(ctx context.Context, pool *pgxpool.Pool, taskID string) (string, error) {
	var author *string
	err := pool.QueryRow(ctx, `
		SELECT agent_id FROM task_context
		WHERE task_id = $1 AND kind = 'result'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&author)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if author != nil {
		if a := strings.TrimSpace(*author); a != "" {
			return a, nil
		}
	}

	err = pool.QueryRow(ctx, `
		SELECT agent_id FROM task_context
		WHERE task_id = $1 AND agent_id IS NOT NULL
		  AND agent_id !~ '^[[:space:]]*$'
		  AND kind NOT IN ('dispatch_failure', 'liveness', 'parkfanout')
		  AND agent_id !~ '^[[:space:]]*reviewer-'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&author)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if author == nil {
		return "", nil
	}
	return strings.TrimSpace(*author), nil
}

// mintAgentID mints <role>-<taskID>[-rN] ids for pipeline workers. The id
// space is bounded only by the agents table itself: rows are per-attempt
// (-rN), and a churn event can burn hundreds of rounds — MAQ-339's nemotron
// 429 loop reached -r94 in 70 minutes. Exhaustion therefore must never be the
// failure mode: the scheduler has no case for it, and used to answer "mint
// exhausted" by re-claiming the same task at database round-trip speed.
// Past mintSequentialLimit the id gains a random tag, so the shape stays
// readable (<role>-<taskID>-r<N>-<hex>) and mints remain total. This is the
// MAQ-344 wedge (a fixed n<100 ceiling turning leg history into a permanent
// dispatch failure) closed with a bounded ladder instead of an unbounded
// per-candidate scan — the scan costs one query, not one per candidate.
//
// mintSequentialLimit bounds how far the readable -rN ladder is walked before
// the mint switches to tagged ids. A var, not a const, so the regression test
// can shrink it instead of inserting a thousand rows.
var mintSequentialLimit = 1000

// mintTaggedAttempts is how many random suffixes to try past the ladder. Four
// hex chars per try; ten collisions in a row means something is very wrong.
const mintTaggedAttempts = 10

func mintAgentID(ctx context.Context, pool *pgxpool.Pool, role, taskID string) (string, error) {
	base := role + "-" + taskID

	// One query resolves the readable suffix space: the base counts as suffix
	// 1 and -rN rows as suffix N, so max+1 is the next free id without a
	// per-candidate scan or a hard cap (MAQ-346). Tagged ids past the ladder
	// do not match the numeric suffix and are retried below on collision.
	var maxSuffix int
	var baseExists bool
	if err := pool.QueryRow(ctx, `
		SELECT
		    COALESCE(MAX(CASE
		        WHEN id = $1 THEN 1
		        WHEN id ~ '-r[0-9]+$' THEN regexp_replace(id, '^.*-r', '')::int
		    END), 0),
		    COUNT(*) FILTER (WHERE id = $1) > 0
		FROM agents
		WHERE id = $1 OR id LIKE $2
	`, base, base+"-r%").Scan(&maxSuffix, &baseExists); err != nil {
		return "", err
	}
	if !baseExists {
		return base, nil
	}
	if maxSuffix < mintSequentialLimit {
		return fmt.Sprintf("%s-r%d", base, maxSuffix+1), nil
	}
	for i := 0; i < mintTaggedAttempts; i++ {
		tag, err := mintTag()
		if err != nil {
			return "", err
		}
		candidate := fmt.Sprintf("%s-r%d-%s", base, mintSequentialLimit, tag)
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE id=$1)`, candidate).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("mintAgentID: no free id for %s after %d sequential + %d tagged candidates",
		base, mintSequentialLimit, mintTaggedAttempts)
}

// mintTag returns 4 hex chars from crypto/rand — the disambiguator that keeps
// minting total once the sequential ladder is spent.
func mintTag() (string, error) {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func mintReviewerID(ctx context.Context, pool *pgxpool.Pool, taskID string) (string, error) {
	return mintAgentID(ctx, pool, reviewerRole, taskID)
}

// resolveTemplateExec reads the reviewer template's frozen extras contract
// and resolves the (runner, model) pair. jsonb scans as []byte (pgx v5
// returns map[string]any for `any` targets — the role-souls gotcha).
// runnerOverride/model may be empty: empty runner = cfg default, empty model
// = the runner's own resolution chain (MAQUINISTA_PI_MODEL env or default).
func resolveTemplateExec(ctx context.Context, pool *pgxpool.Pool) (runnerOverride, model string, err error) {
	return resolveTemplateExecFor(ctx, pool, ReviewerSoulTemplate)
}

// resolveTemplateExecFor is the template-parameterized resolver: reads the
// named soul template's frozen extras (default_runner, reasoning_class) and
// maps them through ResolveExec. Dispatch reads templates, never writes.
func resolveTemplateExecFor(ctx context.Context, pool *pgxpool.Pool, templateID string) (runnerOverride, model string, err error) {
	var raw []byte
	err = pool.QueryRow(ctx, `SELECT extras FROM soul_templates WHERE id = $1`, templateID).Scan(&raw)
	if err != nil {
		return "", "", fmt.Errorf("load template %s: %w", templateID, err)
	}
	var ex struct {
		DefaultRunner  string `json:"default_runner"`
		ReasoningClass string `json:"reasoning_class"`
	}
	if err := json.Unmarshal(raw, &ex); err != nil {
		return "", "", fmt.Errorf("parse extras of %s: %w", templateID, err)
	}
	modelHigh := strings.TrimSpace(os.Getenv("MAQUINISTA_PI_MODEL_HIGH"))
	modelStd := strings.TrimSpace(os.Getenv("MAQUINISTA_PI_MODEL"))
	_, model = ResolveExec("", ex.DefaultRunner, ex.ReasoningClass, modelHigh, modelStd)
	return ex.DefaultRunner, model, nil
}

// ResolveExec maps the frozen dispatch hints to (runner, model). Pure.
//   - runner: extras default_runner, fallback cfgRunner
//   - model: class "high" → modelHigh, else modelStd (empty falls back to
//     the runner's own chain)
func ResolveExec(cfgRunner, extrasRunner, reasoningClass, modelHigh, modelStd string) (runner, model string) {
	runner = strings.TrimSpace(extrasRunner)
	if runner == "" {
		runner = cfgRunner
	}
	if reasoningClass == "high" && modelHigh != "" {
		return runner, modelHigh
	}
	return runner, modelStd
}

// recordReviewRound increments review_rounds and enqueues the review prompt,
// returning the round it recorded. Two commits, deliberately: the bump
// commits FIRST (its presence makes the next tick a no-op for the spawn
// pass), then the prompt is built (the MAQ-16 human-comment fetch runs with
// NO transaction open — GitHub latency must never hold a DB tx) and enqueued
// in its own tx. A crash between the two heals via promptPass: the round's
// prompt row is missing and the heal's EnqueueInbox dedup (origin_channel,
// external_msg_id) re-enqueues exactly once.
func recordReviewRound(ctx context.Context, pool *pgxpool.Pool, g GhRunner, agentID, taskID string) (int, error) {
	var round int
	if err := pool.QueryRow(ctx, `
		UPDATE tasks SET review_rounds = review_rounds + 1
		WHERE id = $1
		RETURNING review_rounds
	`, taskID).Scan(&round); err != nil {
		return 0, fmt.Errorf("bump review_rounds: %w", err)
	}
	// MAQ-22: the round's claim announces itself exactly once — this bump
	// runs once per spawned reviewer (the spawn pass's no-live-reviewer
	// filter is the guard), so the journey stays visible in the topic
	// without re-firing on later ticks. Task-stamped (MAQ-37): the note is
	// task-scoped, so it rides the issue/PR links + reply-to-task key.
	notifyTaskf(ctx, pool, taskID, "👀 Review starting — %s: code review round %d starting.",
		TaskTitle(ctx, pool, taskID), round)

	content, err := json.Marshal(map[string]any{
		"type":    "review",
		"task_id": taskID,
		"round":   round,
		"prompt":  buildReviewPrompt(ctx, pool, g, taskID, round, agentID),
	})
	if err != nil {
		return round, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return round, err
	}
	defer tx.Rollback(ctx)
	if err := upsertReviewPromptTx(ctx, tx, agentID, taskID, round, content); err != nil {
		return round, err
	}
	return round, tx.Commit(ctx)
}

// dispatchReviewerRound records a reviewer leg's round: a GENUINE dispatch
// bumps review_rounds (recordReviewRound); a first-token-stall respawn
// RE-ISSUES the same round untouched (MAQ-324).
//
// Rounds measure reviewer iteration, not infra retries. Before MAQ-324 every
// watchdog respawn of a frozen reviewer went through recordReviewRound, so
// a leg that hung before the model's first token consumed a round AND reset
// the freeze respawn budget (the round-scoped prefix moved with the bump) —
// the MAQ-318 shape: a task parked pending_approval without one byte of
// review having happened. The watchdog classifies never-streamed freezes
// cause=first_token_stall; this pass reads that classification and reuses
// the round.
func dispatchReviewerRound(ctx context.Context, pool *pgxpool.Pool, g GhRunner, agentID, taskID string) (int, error) {
	round, reuse, err := reviewerStallReuseRound(ctx, pool, taskID)
	if err != nil {
		// Unreadable classification must never block a round: fail toward the
		// genuine-dispatch path (today's behavior).
		log.Printf("pipeline: dispatch: stall-reuse check %s: %v — dispatching as a new round", taskID, err)
		reuse, round = false, 0
	}
	if reuse {
		// Re-issue round N to the fresh reviewer: same prompt key
		// (review:<task>:<N> — the retired leg's prompt rows were dropped by
		// the retire tx, so the dedup slot is free), no bump, no "round
		// starting" claim (the round already started once). The PR pickup
		// marker dedups on the same needle upstream.
		if err := markReviewerSpawnedRound(ctx, pool, agentID, taskID, round); err != nil {
			log.Printf("pipeline: dispatch: record spawned round %s/%d: %v", agentID, round, err)
		}
		if err := enqueueReviewPrompt(ctx, pool, g, agentID, taskID, round); err != nil {
			return round, err
		}
		notifyTaskf(ctx, pool, taskID,
			"👀 Review re-dispatched — %s: code review round %d — the previous leg failed before delivering a verdict (LLM boundary/egress); no new round burned.",
			TaskTitle(ctx, pool, taskID), round)
		log.Printf("pipeline: dispatch: re-issued reviewer %s for task %s round %d (infrastructure respawn — review_rounds untouched)", agentID, taskID, round)
		return round, nil
	}
	round, err = recordReviewRound(ctx, pool, g, agentID, taskID)
	if round > 0 {
		if merr := markReviewerSpawnedRound(ctx, pool, agentID, taskID, round); merr != nil {
			log.Printf("pipeline: dispatch: record spawned round %s/%d: %v", agentID, round, merr)
		}
	}
	return round, err
}

// reviewerStallReuseRound decides whether a fresh reviewer for task should
// re-issue the CURRENT round (reuse=true, round=tasks.review_rounds) instead
// of bumping it. Reuse requires ALL of:
//
//  1. the task's NEWEST reviewer-freeze observation is an infrastructure
//     failure that did no review work: a first-token stall, an egress loss,
//     or another terminal LLM error (cause first_token_stall / egress_loss /
//     llm_error — the watchdog classifies never-streamed legs this way, and
//     the infra-error pass retires a leg that never delivered a verdict), and
//  2. no verdict row landed after that retire — a verdict means the round
//     COMPLETED after the stall (fixer loop, reround), so the task re-entered
//     review through the genuine path and the spawn is a real new round, and
//  3. review_rounds >= 1 — a stall implies a started round; anything else is
//     a ledger pathology and fails toward the bump.
func reviewerStallReuseRound(ctx context.Context, pool *pgxpool.Pool, taskID string) (round int, reuse bool, err error) {
	var cause *string
	var retiredAt time.Time
	err = pool.QueryRow(ctx, `
		SELECT tc.cause, tc.created_at
		FROM task_context tc
		WHERE tc.task_id = $1 AND tc.kind = 'observation'
		  AND (tc.content LIKE 'watchdog: reviewer frozen%'
		       OR tc.content LIKE 'watchdog: reviewer turn-ended%')
		ORDER BY tc.created_at DESC, tc.id DESC
		LIMIT 1
	`, taskID).Scan(&cause, &retiredAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil // no reviewer freeze ever — genuine dispatch
	}
	if err != nil {
		return 0, false, err
	}
	if cause == nil || (*cause != CauseFirstTokenStall && *cause != CauseEgressLoss && *cause != CauseLLMError) {
		return 0, false, nil // a freeze with output (true_freeze) = genuine progress lost; new round is real
	}
	var newerVerdict bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context v
			WHERE v.task_id = $1 AND v.kind = 'verdict' AND v.created_at > $2
		)
	`, taskID, retiredAt).Scan(&newerVerdict); err != nil {
		return 0, false, err
	}
	if newerVerdict {
		return 0, false, nil // the stalled round ended legitimately; this spawn starts a real one
	}
	if err := pool.QueryRow(ctx,
		`SELECT review_rounds FROM tasks WHERE id = $1`, taskID).Scan(&round); err != nil {
		return 0, false, err
	}
	if round < 1 {
		return 0, false, nil
	}
	return round, true, nil
}

// reviewerProofGateText is appended only when buildReviewPrompt actually
// supplied a builder/fixer completion summary. Showing it on result-less
// review paths would instruct the reviewer to reject for a PROOF line that
// cannot exist (and that the merge-boundary gate deliberately does not
// require).
const reviewerProofGateText = "Reviewer gate: validate the `PROOF:` line in the supplied Worker completion summary. Reject the round (request_changes) when that proof line is missing, does not match one of these protocols, or uses a forbidden improvised-evidence class; the merge-boundary gate also enforces this deterministically. Judge implementation claims from the diff and spec artifacts, never from the summary prose."

// reviewPromptBody is the per-round task briefing. The reviewer soul carries
// the full method + verdict contract; this carries the round specifics. PR
// hygiene is explicitly OUT of the reviewer's scope (MAQ-363): the pipeline
// pre-lints and repairs title/body before the leg spawns, so a shape issue
// must not become a request_changes or consume a round.
// criteria (rendered by renderReviewCriteria) is inserted when non-empty:
// the repo's MAQUINISTA.md review criteria, BINDING (MAQ-35) — it precedes
// the human comments so its "check the comments below" framing holds.
// humanComments (rendered by renderHumanComments) is appended when non-empty:
// the PR's human comments newer than the previous reviewer, framed as verdict
// INPUT (MAQ-16 — they are never approve/request_changes verbs).
//
// The closing paragraph is the terminal-action contract (MAQ-36): the round
// ends ONLY on verdict delivery. The state machine parses nothing but the
// final VERDICT: line of the reviewer's reply — findings prose in the
// transcript/outbox is invisible to it — so a reviewer that writes complete
// findings and stops has not finished the round; the watchdog retires it as
// frozen and the round re-runs. Both the spawn and the prompt-heal paths
// share this body, so the contract ships on every round.
func reviewPromptBody(taskID string, round int, criteria, humanComments string) string {
	body := fmt.Sprintf(
		"Review round %d for task %s. The implementation is committed in your cwd (the task worktree). "+
			"Run `git fetch origin && git diff origin/main...HEAD` (plus `git log origin/main..HEAD`) to see the change, "+
			"read the spec under .specs/ if present, run the validators the spec names, and judge the change on its merits. "+
			"PR hygiene (title case, `## What?`/`## Why?` body, [MAQ-n] reference) was pre-linted and repaired by the pipeline before this round — "+
			"do not spend findings or a verdict on PR shape. "+
			"VISUAL EVIDENCE: the MAQ-376 gate is disabled pending ADR-0030 — judge UI changes on the code diff alone; do NOT run `make e2e-visual*` and do NOT edit the PR body to publish evidence. "+
			"TERMINAL ACTION — the round ends ONLY on verdict delivery. The pipeline parses nothing but the final `VERDICT:` line of your reply "+
			"(that line is what becomes the round's verdict comment on the PR); your findings prose is invisible to the state machine. "+
			"A complete findings write-up whose reply never ends with the verdict line does NOT finish the round: "+
			"the watchdog retires it as frozen and burns a fresh round re-reviewing from scratch. "+
			"Your LAST action is therefore always the verdict delivery: end your reply with exactly one line — "+
			"VERDICT: approve | VERDICT: request_changes | VERDICT: needs_human — and nothing after it. "+
			"Writing findings is not finishing; delivering the verdict is.",
		round, taskID)
	if criteria != "" {
		body += "\n\n" + criteria
	}
	if humanComments != "" {
		body += "\n\n" + humanComments
	}
	return body
}

// Prompt heal (MAQ-462). The old heal looked only at tasks.review_rounds and
// re-enqueued forever: when the live reviewer belonged to a different round —
// or an old prompt row had claimed the (origin_channel, external_msg_id) key —
// the gap never closed and every dispatch tick logged the same "healing" line
// while the leg starved to first_token_stall.
//
// The heal is now bounded and diagnosable:
//   - the expected key is derived from the reviewer row's spawned_round, not
//     just the moving task round; a round skew alerts immediately (a leg tied
//     to a superseded round cannot be healed by another prompt),
//   - each missing-prompt gap records one heal attempt per pass, and after
//     promptHealMax consecutive attempts the heal stops and writes an explicit
//     metadata alert naming the expected external_msg_id and the inbox ids
//     actually present,
//   - a fresh reviewer row (new agent id, or spawned_round reset) has no prior
//     counters, so a new leg gets a fresh budget.
const (
	promptHealKind     = "prompt_heal"
	promptHealMax      = 3
	promptHealAlertKey = "prompt_heal_stuck"
)

// The OR arms are deliberate: a round-skewed reviewer is a permanent gap even
// when the old round's prompt row still exists, so it must surface without
// waiting for NOT EXISTS.
const promptHealSQL = `
SELECT a.id, t.id,
       COALESCE(a.spawned_round, t.review_rounds) AS expected_round,
       t.review_rounds,
       COALESCE(a.spawned_round, -1)
FROM tasks t
JOIN agents a ON a.task_id = t.id AND a.status <> 'dead' AND a.role = '` + reviewerRole + `'
WHERE t.status = 'review'
  AND t.metadata->>'ticket_issue_id' IS NOT NULL
  AND (
        (a.spawned_round IS NOT NULL AND a.spawned_round <> t.review_rounds)
     OR NOT EXISTS (
        SELECT 1 FROM agent_inbox i
        WHERE i.agent_id = a.id
          AND i.origin_channel = 'task'
          AND i.external_msg_id = 'review:' || t.id || ':' || COALESCE(a.spawned_round, t.review_rounds)))
ORDER BY a.id`

type promptGap struct {
	agentID, taskID string
	round           int
	taskRound       int
	spawnedRound    int // -1 when the agent predates the spawned_round column
}

func promptGapKey(g promptGap) string {
	return fmt.Sprintf("review:%s:%d", g.taskID, g.round)
}

func promptPass(ctx context.Context, pool *pgxpool.Pool, g GhRunner) error {
	rows, err := pool.Query(ctx, promptHealSQL)
	if err != nil {
		return err
	}
	var gaps []promptGap
	for rows.Next() {
		var gap promptGap
		if err := rows.Scan(&gap.agentID, &gap.taskID, &gap.round, &gap.taskRound, &gap.spawnedRound); err != nil {
			rows.Close()
			return err
		}
		gaps = append(gaps, gap)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, gap := range gaps {
		// A new reviewer leg owns a new counter: clear an alert left by the
		// previous (retired) leg before evaluating this one.
		if err := resetStalePromptHealAlert(ctx, pool, gap.taskID, gap.agentID); err != nil {
			log.Printf("pipeline: dispatch: reset prompt-heal alert %s: %v", gap.taskID, err)
		}
		key := promptGapKey(gap)

		if gap.spawnedRound >= 0 && gap.spawnedRound != gap.taskRound {
			if err := alertPromptHealStuck(ctx, pool, gap, key, "round_skew", 0); err != nil {
				log.Printf("pipeline: dispatch: prompt-heal alert %s: %v", gap.taskID, err)
			}
			continue // a prompt for the superseded round cannot unstick this leg
		}

		heals, err := countPromptHealAttempts(ctx, pool, gap, key)
		if err != nil {
			log.Printf("pipeline: dispatch: prompt-heal count %s: %v", gap.taskID, err)
			continue
		}
		if heals >= promptHealMax {
			if err := alertPromptHealStuck(ctx, pool, gap, key, "heal_exhausted", heals); err != nil {
				log.Printf("pipeline: dispatch: prompt-heal alert %s: %v", gap.taskID, err)
			}
			continue
		}

		attempt := heals + 1
		log.Printf("pipeline: dispatch: healing missing review prompt %s round %d (attempt %d/%d, key %s)",
			gap.taskID, gap.round, attempt, promptHealMax, key)
		if err := recordPromptHealAttempt(ctx, pool, gap, key); err != nil {
			log.Printf("pipeline: dispatch: record prompt-heal attempt %s: %v", gap.taskID, err)
		}
		inserted, herr := healReviewPrompt(ctx, pool, g, gap.agentID, gap.taskID, gap.round)
		if herr != nil {
			log.Printf("pipeline: dispatch: heal prompt %s (key %s): %v", gap.taskID, key, herr)
		} else if !inserted {
			log.Printf("pipeline: dispatch: heal prompt %s suppressed — key %s already belongs to another inbox row (see stuck alert)", gap.taskID, key)
		} else {
			if err := resetPromptHealBudget(ctx, pool, gap, key); err != nil {
				log.Printf("pipeline: dispatch: reset prompt-heal budget %s: %v", gap.taskID, err)
			}
			continue
		}

		if attempt >= promptHealMax {
			if err := alertPromptHealStuck(ctx, pool, gap, key, "heal_exhausted", attempt); err != nil {
				log.Printf("pipeline: dispatch: prompt-heal alert %s: %v", gap.taskID, err)
			}
		}
	}
	return nil
}

func countPromptHealAttempts(ctx context.Context, pool *pgxpool.Pool, gap promptGap, key string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = $1 AND agent_id = $2 AND kind = $3 AND content = $4
	`, gap.taskID, gap.agentID, promptHealKind, key).Scan(&n)
	return n, err
}

func recordPromptHealAttempt(ctx context.Context, pool *pgxpool.Pool, gap promptGap, key string) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, gap.taskID, gap.agentID, promptHealKind, key)
	return err
}

// resetStalePromptHealAlert drops a stuck flag left by a previous reviewer
// leg. The current leg gets an unambiguous state: either it heals, or it
// raises its own alert with its own ids.
func resetStalePromptHealAlert(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE tasks
		SET metadata = COALESCE(metadata, '{}'::jsonb) - $2::text
		WHERE id = $1
		  AND metadata->$2::text->>'agent_id' IS DISTINCT FROM $3
	`, taskID, promptHealAlertKey, agentID)
	return err
}

func clearPromptHealStuck(ctx context.Context, pool *pgxpool.Pool, taskID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE tasks SET metadata = COALESCE(metadata, '{}'::jsonb) - $2::text WHERE id = $1
	`, taskID, promptHealAlertKey)
	return err
}

// resetPromptHealBudget closes a healed gap completely: the attempts belong to
// the gap that just disappeared, so a later gap starts at zero (fresh spawns
// also reset via markReviewerSpawnedRound).
func resetPromptHealBudget(ctx context.Context, pool *pgxpool.Pool, gap promptGap, key string) error {
	if _, err := pool.Exec(ctx, `
		DELETE FROM task_context
		WHERE task_id = $1 AND agent_id = $2 AND kind = $3 AND content = $4
	`, gap.taskID, gap.agentID, promptHealKind, key); err != nil {
		return err
	}
	return clearPromptHealStuck(ctx, pool, gap.taskID)
}

// alertPromptHealStuck is the explicit escalation: error log + task metadata
// with the expected key and the rows actually present. It replaces silent
// re-enqueueing at the heal cap (and flags a round-skewed reviewer at once).
func alertPromptHealStuck(ctx context.Context, pool *pgxpool.Pool, gap promptGap, key, reason string, heals int) error {
	agentIDs, keyRows := promptHealDiagnostics(ctx, pool, gap.agentID, key)
	payload, err := json.Marshal(map[string]any{
		"stuck":           true,
		"reason":          reason,
		"task_id":         gap.taskID,
		"agent_id":        gap.agentID,
		"round":           gap.round,
		"task_round":      gap.taskRound,
		"spawned_round":   gap.spawnedRound,
		"external_msg_id": key,
		"heals":           heals,
		"inbox_ids":       agentIDs,
		"key_rows":        keyRows,
		"at":              time.Now().UTC(),
	})
	if err != nil {
		return err
	}

	var prevAgent, prevKey *string
	_ = pool.QueryRow(ctx, `
		SELECT metadata->$2::text->>'agent_id', metadata->$2::text->>'external_msg_id'
		FROM tasks WHERE id = $1
	`, gap.taskID, promptHealAlertKey).Scan(&prevAgent, &prevKey)
	freshAlert := prevAgent == nil || *prevAgent != gap.agentID || prevKey == nil || *prevKey != key

	if _, err := pool.Exec(ctx, `
		UPDATE tasks
		SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb)
		WHERE id = $1
	`, gap.taskID, promptHealAlertKey, string(payload)); err != nil {
		return err
	}
	if freshAlert {
		log.Printf("pipeline: dispatch: ERROR prompt_heal_stuck task=%s agent=%s reason=%s expected_round=%d task_round=%d spawned_round=%d heals=%d external_msg_id=%s inbox_ids=%v key_rows=%v",
			gap.taskID, gap.agentID, reason, gap.round, gap.taskRound, gap.spawnedRound, heals, key, agentIDs, keyRows)
	}
	return nil
}

func promptHealDiagnostics(ctx context.Context, pool *pgxpool.Pool, agentID, key string) ([]string, []string) {
	agentIDs := []string{}
	rows, err := pool.Query(ctx, `
		SELECT COALESCE(external_msg_id, '<null>')
		FROM agent_inbox
		WHERE agent_id = $1
		ORDER BY enqueued_at DESC
		LIMIT 20
	`, agentID)
	if err == nil {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err == nil {
				agentIDs = append(agentIDs, id)
			}
		}
		rows.Close()
	}

	keyRows := []string{}
	rows, err = pool.Query(ctx, `
		SELECT agent_id || ':' || COALESCE(external_msg_id, '<null>') || ':' || status
		FROM agent_inbox
		WHERE origin_channel = 'task' AND external_msg_id = $1
		ORDER BY enqueued_at DESC
	`, key)
	if err == nil {
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err == nil {
				keyRows = append(keyRows, row)
			}
		}
		rows.Close()
	}
	return agentIDs, keyRows
}

// markReviewerSpawnedRound binds the reviewer row to the round it actually
// received. promptPass uses this instead of the moving task counter to tell a
// live leg with a missing prompt from a leg deliberately left behind by a
// round bump. A new spawn also clears any alert from the previous leg.
func markReviewerSpawnedRound(ctx context.Context, pool *pgxpool.Pool, agentID, taskID string, round int) error {
	tag, err := pool.Exec(ctx, `
		UPDATE agents SET spawned_round = $3 WHERE id = $1 AND task_id = $2
	`, agentID, taskID, round)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("agent %s is not bound to task %s", agentID, taskID)
	}
	// Fresh spawn, fresh heal budget. Drop the previous leg's counters even
	// when the id happened to be reused.
	if _, err := pool.Exec(ctx, `
		DELETE FROM task_context WHERE task_id = $1 AND kind = $2
	`, taskID, promptHealKind); err != nil {
		return err
	}
	return clearPromptHealStuck(ctx, pool, taskID)
}

// reviewPromptContent is shared by the spawn and heal paths so an issued
// prompt and a healed one carry the same contract.
func reviewPromptContent(ctx context.Context, pool *pgxpool.Pool, g GhRunner, agentID, taskID string, round int) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type": "review", "task_id": taskID, "round": round,
		"prompt": buildReviewPrompt(ctx, pool, g, taskID, round, agentID),
	})
}

func reviewPromptMessage(agentID, taskID string, round int, content []byte) mailbox.InboxMessage {
	return mailbox.InboxMessage{
		AgentID:       agentID,
		FromKind:      "system",
		FromID:        "pipeline",
		OriginChannel: "task",
		ExternalMsgID: fmt.Sprintf("review:%s:%d", taskID, round),
		Content:       content,
	}
}

func upsertReviewPromptTx(ctx context.Context, tx pgx.Tx, agentID, taskID string, round int, content []byte) error {
	key := fmt.Sprintf("review:%s:%d", taskID, round)
	if _, err := mailbox.UpsertInbox(ctx, tx, reviewPromptMessage(agentID, taskID, round, content)); err != nil {
		return err
	}
	log.Printf("pipeline: dispatch: enqueued review prompt %s for agent %s round %d", key, agentID, round)
	return nil
}

// enqueueReviewPrompt is the spawn-path writer. It UPSERTS because the dedup
// key is global: a stale prompt row from a retired leg can otherwise swallow a
// fresh reviewer's prompt and leave promptPass healing the same gap forever.
func enqueueReviewPrompt(ctx context.Context, pool *pgxpool.Pool, g GhRunner, agentID, taskID string, round int) error {
	// Build with no transaction open (see recordReviewRound).
	content, err := reviewPromptContent(ctx, pool, g, agentID, taskID, round)
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := upsertReviewPromptTx(ctx, tx, agentID, taskID, round, content); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// healReviewPrompt is the heal-path writer. Unlike the spawn path it must NOT
// repoint an existing row silently: inserted=false means another agent owns
// the key, which is exactly the mismatch the stuck alert must report.
func healReviewPrompt(ctx context.Context, pool *pgxpool.Pool, g GhRunner, agentID, taskID string, round int) (bool, error) {
	content, err := reviewPromptContent(ctx, pool, g, agentID, taskID, round)
	if err != nil {
		return false, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	_, inserted, err := mailbox.EnqueueInbox(ctx, tx, reviewPromptMessage(agentID, taskID, round, content))
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	log.Printf("pipeline: dispatch: healed review prompt review:%s:%d for agent %s (inserted=%t)", taskID, round, agentID, inserted)
	return inserted, nil
}

// liveReviewersSQL drives both the verdict pass and the watchdog: live
// reviewer agents on pipeline tasks still in 'review'. The trailing cause
// expression is the ADR-0008 freeze classification — only the watchdog
// reads it; verdictPass scans past it.
const liveReviewersSQL = `
SELECT a.id, a.tmux_session, a.instance_ref, t.id, t.title, t.review_rounds,
       COALESCE(t.worktree_path, ''),
       ` + FreezeCauseSelectSQL + `
FROM agents a
JOIN tasks t ON t.id = a.task_id
WHERE a.role = '` + reviewerRole + `'
  AND a.status <> 'dead'
  AND t.status = 'review'
  AND t.metadata->>'ticket_issue_id' IS NOT NULL`

func verdictPass(ctx context.Context, pool *pgxpool.Pool, g GhRunner, fan parkFanout, maxRounds int, sessionName string, killWindow func(session, windowID string) error) error {
	var reviewers []liveReviewer
	if err := scanReviewers(ctx, pool, liveReviewersSQL, nil, &reviewers); err != nil {
		return err
	}
	for _, r := range reviewers {
		// MAQ-374: once the sidecar has given up on a first-token stall, the
		// leg is an infrastructure failure. A token that finally arrives after
		// the give-up must not turn the abandoned request into a review round:
		// retire the leg here (before the verdict is even parsed/posted) and
		// let dispatch re-issue the same round. The watchdog would otherwise
		// wait out the freeze bound while the late verdict lands and parks the
		// task at the round cap with no real review having happened.
		gaveUp, serr := FirstTokenStallGaveUp(ctx, pool, r.agentID)
		if serr != nil {
			log.Printf("pipeline: dispatch: first-token give-up check %s: %v — leaving verdict for the next tick", r.agentID, serr)
			continue
		}
		if gaveUp {
			log.Printf("pipeline: dispatch: verdict on %s from reviewer %s ignored — sidecar gave up on a first-token stall (no VERDICT counted)", r.taskID, r.agentID)
			if err := retireGaveUpReviewer(ctx, pool, r, sessionName, killWindow); err != nil {
				log.Printf("pipeline: dispatch: retire gave-up reviewer %s on %s: %v", r.agentID, r.taskID, err)
			}
			continue
		}
		verdict, found, malformed := latestVerdict(ctx, pool, r.agentID)
		if malformed {
			log.Printf("pipeline: dispatch: reviewer %s emitted a malformed VERDICT line (contract violation) — waiting for a well-formed one", r.agentID)
		}
		if !found {
			continue
		}
		status, ok := statusForVerdict(verdict)
		if !ok {
			continue
		}
		// MAQ-16: surface the verdict on the PR BEFORE the guarded
		// transition — a crash between the two heals on the next tick
		// (verdict re-parsed, round-marker dedup skips the repost), while
		// the other order would lose the comment (applyVerdict retires the
		// reviewer). Best-effort: a gh outage logs and never blocks the
		// transition.
		postReviewVerdictComment(ctx, pool, g, r.agentID, r.taskID, r.round, verdict)
		landed, applied, err := applyVerdict(ctx, pool, r.agentID, r.taskID, verdict, status, maxRounds)
		if err != nil {
			log.Printf("pipeline: dispatch: apply verdict %s → %s: %v", r.taskID, verdict, err)
			continue
		}
		if !applied {
			continue // task row raced to another status; leave the pane be
		}
		// VG-4: an approve on a commit carrying an active assertion-removal
		// note is the reviewer's explicit clear. Ordinary first-round
		// approvals (no note) record nothing and cannot pre-authorize a
		// later removal.
		if landed == "ready_to_merge" {
			recordReviewerAssertionRemovalClear(ctx, pool, r.taskID, r.agentID, r.worktree)
		}
		if landed != status {
			log.Printf("pipeline: dispatch: verdict %s on %s (reviewer %s) → %s (round cap %d reached — needs human)", verdict, r.taskID, r.agentID, landed, maxRounds)
		} else {
			log.Printf("pipeline: dispatch: verdict %s on %s (reviewer %s) → %s", verdict, r.taskID, r.agentID, status)
		}
		// EX-06: the verdict summary IS the merge proposal (approve) or
		// the needs-human question — emitted inside the applied
		// transition, so exactly once per verdict.
		notifyVerdict(ctx, pool, fan, r.taskID, r.taskTitle, verdict, landed, r.round, maxRounds)
		killReviewerPane(sessionName, r.session, r.window, killWindow)
	}
	return nil
}

// retireGaveUpReviewer disposes of a reviewer whose sidecar declared the
// first-token stall final (MAQ-374). The retire note uses the watchdog's
// round-scoped prefix+stall cause so dispatch's reviewerStallReuseRound
// re-issues the SAME round. The first-token retry budget stays bounded:
// exhaustion stops the task as an explicit infrastructure failure (status
// failed), never a Needs Human park. The caller kills the pane only on the
// winning retire to keep the exactly-once surface intact.
func retireGaveUpReviewer(ctx context.Context, pool *pgxpool.Pool, r liveReviewer, sessionName string, killWindow func(session, windowID string) error) error {
	prefix := fmt.Sprintf("watchdog: reviewer frozen (round %d)", r.round)
	cap := FreezeRespawnCapFromEnv()
	spent, err := CountStallRetries(ctx, pool, r.taskID, prefix)
	if err != nil {
		return err
	}
	if spent >= cap {
		note := fmt.Sprintf("%s — first-token stall: the sidecar gave up before the model emitted a first token; %d first_token_stall retries already spent (cap %d), stopping as infrastructure failure — no VERDICT landed", prefix, spent, cap)
		human := fmt.Sprintf("the reviewer never received a first token after %d infrastructure retries — stopped the task for an infrastructure failure (not a needs-human verdict). No VERDICT was delivered.", spent)
		applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; stopped as an infrastructure failure", note, human, CauseFirstTokenStall, func(tx pgx.Tx) error {
			return StopInfraTx(ctx, tx, r.taskID, "review", note)
		})
		if err != nil {
			return err
		}
		if applied {
			log.Printf("pipeline: dispatch: retired gave-up reviewer %s on %s — first_token_stall retry cap (%d) exhausted, stopped as infra failure", r.agentID, r.taskID, cap)
			killReviewerPane(sessionName, r.session, r.window, killWindow)
		}
		return nil
	}
	note := fmt.Sprintf("%s — first-token stall: the sidecar gave up before the model emitted a first token; late output from the abandoned leg discarded — no VERDICT counted%s; auto-retired, same round re-dispatched", prefix, NeverStreamedSuffix)
	human := "the reviewer hung before the model responded — retired the stalled leg and re-dispatched the same round. Its late output was ignored. No action needed."
	applied, err := RetireFrozenAgentCause(ctx, pool, r.agentID, r.taskID, "retired; same round re-dispatched", note, human, CauseFirstTokenStall, nil)
	if err != nil {
		return err
	}
	if applied {
		log.Printf("pipeline: dispatch: retired gave-up reviewer %s on %s — same round will be re-issued (review_rounds untouched)", r.agentID, r.taskID)
		killReviewerPane(sessionName, r.session, r.window, killWindow)
	}
	return nil
}

// latestVerdict scans the reviewer's newest assistant outbox rows, newest
// first; the first well-formed verdict wins. malformed reports a
// contract-violating VERDICT line in the newest rows (log-only signal).
func latestVerdict(ctx context.Context, pool *pgxpool.Pool, agentID string) (verdict string, found, malformed bool) {
	rows, err := pool.Query(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content ? 'text'
		ORDER BY created_at DESC LIMIT 10
	`, agentID)
	if err != nil {
		return "", false, false
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return "", false, false
		}
		if v, ok := ParseVerdict(text); ok {
			return v, true, malformed
		}
		if HasMalformedVerdictLine(text) {
			malformed = true
		}
	}
	return "", false, malformed
}

// statusForVerdict maps the frozen vocabulary onto task statuses.
func statusForVerdict(v string) (string, bool) {
	switch v {
	case VerdictApprove:
		return "ready_to_merge", true
	case VerdictRequestChanges:
		return "changes_requested", true
	case VerdictNeedsHuman:
		return "pending_approval", true
	default:
		return "", false
	}
}

// applyVerdict transitions the task, records the verdict, and retires the
// reviewer — one tx, guarded on the task still being in 'review'. The round
// cap is decided ATOMICALLY inside the UPDATE: a request_changes landing at
// or past maxRounds burned rounds parks the task in pending_approval
// instead. Returns the landed status; applied=false when the row raced
// (nothing written).
func applyVerdict(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, verdict, status string, maxRounds int) (string, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)

	var landed string
	err = tx.QueryRow(ctx, `
		UPDATE tasks SET status = CASE
			WHEN $2::text = 'changes_requested' AND review_rounds >= $3::int THEN 'pending_approval'
			ELSE $2::text END
		WHERE id = $1 AND status = 'review'
		RETURNING status
	`, taskID, status, maxRounds).Scan(&landed)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	content := "VERDICT: " + verdict
	if landed != status {
		content = fmt.Sprintf("VERDICT: %s (round cap %d reached — needs human)", verdict, maxRounds)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'verdict', $3)
	`, taskID, agentID, content); err != nil {
		return "", false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agents SET status='dead', last_seen=NOW() WHERE id=$1`, agentID); err != nil {
		return "", false, err
	}
	// MAQ-320: a task landing in ready_to_merge owes an open_pr side effect.
	// Enqueue the intent in the SAME tx — transition + obligation atomic, so
	// a crash between the two legs can never leave a ghost card (a
	// ready_to_merge task with pr_url NULL that the merge leg never sees).
	// Duplicate live intents are rejected by uq_task_outbox_live, making the
	// enqueue idempotent; applied=false (raced row) never reaches here.
	if landed == "ready_to_merge" {
		if err := db.EnqueueOutboxIntent(ctx, tx, taskID, "open_pr"); err != nil {
			return "", false, err
		}
	}
	return landed, true, tx.Commit(ctx)
}

// liveReviewer is one live reviewer/fixer pane on a pipeline task. The
// title/round columns feed the EX-06 Pipeline-topic summaries; cause is
// the ADR-0008 freeze classification (empty outside the watchdog).
type liveReviewer struct {
	agentID, session, window, taskID string
	taskTitle                        string
	round                            int
	worktree                         string
	cause                            string
}

// liveFixersSQL drives the fixer watchdog arm: live fixer agents on
// pipeline tasks still in changes_requested. Same trailing cause
// expression as liveReviewersSQL (ADR-0008 watchdog classification).
const liveFixersSQL = `
SELECT a.id, a.tmux_session, a.instance_ref, t.id, t.title, t.review_rounds,
       COALESCE(t.worktree_path, ''),
       ` + FreezeCauseSelectSQL + `
FROM agents a
JOIN tasks t ON t.id = a.task_id
WHERE a.role = '` + fixerRole + `'
  AND a.status <> 'dead'
  AND t.status = 'changes_requested'
  AND t.metadata->>'ticket_issue_id' IS NOT NULL`

// ---- fixer loop (EX-04) -------------------------------------------------
//
// A task parked in changes_requested by a request_changes verdict is
// re-claimed by a fresh fixer session working the SAME worktree/PR. The
// episode is keyed by review_rounds (frozen while parked — it only bumps at
// the next reviewer spawn); the fix row + inbox dedup + unique-live index
// are the three idempotency guards. The fixer completes via maquinista-done
// → db.MarkDone → 'review' (done-path branch), where the next reviewer spawn
// bumps the round: the loop closes with no new transition code. No
// zero-author guard here BY DESIGN — a fixer continuing the previous fixer's
// work is the point; the reviewer at round N+1 is always a fresh mint.

// fixerCandidatesSQL: changes_requested pipeline tasks with a worktree, a
// request_changes verdict, no live fixer, and no fix row for the current
// episode. Role-scoped live check (symmetric with reviewCandidatesSQL):
// cross-role windows (a reviewer pane the verdict pass failed to kill) rely
// on uq_agents_task_live + the next-tick retry, same as EX-03.
const fixerCandidatesSQL = `
SELECT t.id, t.worktree_path, v.agent_id
FROM tasks t
JOIN LATERAL (
    SELECT agent_id FROM task_context
    WHERE task_id = t.id AND kind = 'verdict'
      AND content LIKE 'VERDICT: request_changes%'
    ORDER BY created_at DESC LIMIT 1
) v ON TRUE
WHERE t.status = 'changes_requested'
  AND t.metadata->>'ticket_issue_id' IS NOT NULL
  AND t.worktree_path IS NOT NULL AND t.worktree_path <> ''
  AND NOT EXISTS (
        SELECT 1 FROM agents a
        WHERE a.task_id = t.id AND a.status <> 'dead' AND a.role = '` + fixerRole + `')
  AND NOT EXISTS (
        SELECT 1 FROM task_context f
        WHERE f.task_id = t.id AND f.kind = 'fix'
          AND f.content = 'round ' || t.review_rounds::text)`

// fixerPromptHealSQL: a live fixer whose episode's prompt row is missing
// (crash between spawn and enqueue) — healed exactly once by the dedup'd
// external_msg_id.
const fixerPromptHealSQL = `
SELECT a.id, t.id, t.review_rounds, v.agent_id
FROM tasks t
JOIN agents a ON a.task_id = t.id AND a.status <> 'dead' AND a.role = '` + fixerRole + `'
JOIN LATERAL (
    SELECT agent_id FROM task_context
    WHERE task_id = t.id AND kind = 'verdict'
      AND content LIKE 'VERDICT: request_changes%'
    ORDER BY created_at DESC LIMIT 1
) v ON TRUE
WHERE t.status = 'changes_requested'
  AND t.metadata->>'ticket_issue_id' IS NOT NULL
  AND NOT EXISTS (
        SELECT 1 FROM agent_inbox i
        WHERE i.agent_id = a.id
          AND i.origin_channel = 'task'
          AND i.external_msg_id = 'fix:' || t.id || ':' || t.review_rounds)`

// maxFindingsChars bounds the reviewer-message excerpt embedded in the fix
// prompt (the soul mandates a numbered findings list at the top of the final
// reply; the tail keeps the prompt bounded).
const maxFindingsChars = 6000

func fixerPass(ctx context.Context, pool *pgxpool.Pool, g GhRunner, spawn ReviewSpawner, idleAfter time.Duration) error {
	return fixerPassWith(ctx, pool, g, spawn, idleAfter, DefaultMaxDispatchAttempts, parkFanout{})
}

// fixerPassWith is the configured fixer pass. It shares the reviewer arm's
// bounded retry ledger so a poisoned PR URL or failed head sync parks after
// maxAttempts instead of retrying every tick (MAQ-485).
func fixerPassWith(ctx context.Context, pool *pgxpool.Pool, g GhRunner, spawn ReviewSpawner, idleAfter time.Duration, maxAttempts int, fan parkFanout) error {
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxDispatchAttempts
	}
	rows, err := pool.Query(ctx, fixerCandidatesSQL)
	if err != nil {
		return err
	}
	type cand struct{ taskID, worktree, reviewerAgent string }
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.taskID, &c.worktree, &c.reviewerAgent); err != nil {
			rows.Close()
			return err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, c := range cands {
		// MAQ-485: heal a poisoned PR number by adopting the real branch PR
		// before touching gh; failure is bounded by the dispatch ledger.
		if _, healErr := healPoisonedPRURL(ctx, pool, g, c.taskID, c.worktree); healErr != nil {
			log.Printf("pipeline: dispatch: %s poisoned pr_url heal failed — fixer not spawned: %v", c.taskID, healErr)
			parked, ferr := recordDispatchFailureFor(ctx, pool, c.taskID, "sync", healErr, maxAttempts, fan, "changes_requested", "fixer")
			if ferr != nil {
				log.Printf("pipeline: dispatch: record dispatch failure %s: %v", c.taskID, ferr)
			} else if parked {
				log.Printf("pipeline: dispatch: fixer dispatch failed %d times on %s — parked pending_approval", maxAttempts, c.taskID)
			}
			continue
		}
		// MAQ-435: a fixer continues the PR branch — sync the checkout to the
		// pushed head before it reads the current tree. A sync failure refuses
		// this episode for the tick; the bounded ledger prevents a spin.
		headSHA, synced, syncErr := syncWorktreeToPRHead(ctx, pool, g, c.taskID, c.worktree)
		if syncErr != nil {
			log.Printf("pipeline: dispatch: %s worktree sync to PR head failed — fixer not spawned: %v", c.taskID, syncErr)
			parked, ferr := recordDispatchFailureFor(ctx, pool, c.taskID, "sync", syncErr, maxAttempts, fan, "changes_requested", "fixer")
			if ferr != nil {
				log.Printf("pipeline: dispatch: record dispatch failure %s: %v", c.taskID, ferr)
			} else if parked {
				log.Printf("pipeline: dispatch: fixer dispatch failed %d times on %s — parked pending_approval", maxAttempts, c.taskID)
			}
			continue
		}
		// MAQ-365: a fixer round on a branch that delivered nothing cannot
		// resolve findings — re-dispatch implementation before minting a
		// fixer and spending a fixer/review round on an empty tree.
		if gateFixerDelivery(ctx, pool, c.taskID, c.worktree) {
			continue
		}
		agentID, err := mintAgentID(ctx, pool, fixerRole, c.taskID)
		if err != nil {
			log.Printf("pipeline: dispatch: mint fixer %s: %v", c.taskID, err)
			continue
		}
		if synced {
			recordPRHead(ctx, pool, c.taskID, agentID, headSHA)
		}
		runnerType, model, err := resolveTemplateExecFor(ctx, pool, FixerSoulTemplate)
		if err != nil {
			log.Printf("pipeline: dispatch: resolve fixer exec for %s: %v", c.taskID, err)
		}
		err = spawn.SpawnReviewer(ctx, ReviewSpawnParams{
			AgentID:        agentID,
			TaskID:         c.taskID,
			WorktreePath:   c.worktree,
			Role:           fixerRole,
			SoulTemplateID: FixerSoulTemplate,
			RunnerType:     runnerType,
			Model:          model,
		})
		if err != nil {
			if handleUniqueLiveBlocker(ctx, pool, c.taskID, err, idleAfter, "fixer") {
				continue
			}
			// Includes the cross-process unique-live loss; the bounded ledger
			// parks the task after maxAttempts instead of looping every tick
			// (symmetric with the reviewer spawn arm).
			log.Printf("pipeline: dispatch: spawn fixer %s for %s: %v", agentID, c.taskID, err)
			parked, ferr := recordDispatchFailureFor(ctx, pool, c.taskID, agentID, err, maxAttempts, fan, "changes_requested", "fixer")
			if ferr != nil {
				log.Printf("pipeline: dispatch: record dispatch failure %s: %v", c.taskID, ferr)
			} else if parked {
				log.Printf("pipeline: dispatch: fixer dispatch failed %d times on %s — parked pending_approval", maxAttempts, c.taskID)
			}
			continue
		}
		clearDispatchFailures(ctx, pool, c.taskID)
		// Reviewer round now parked in changes_requested = the episode being
		// fixed; round is frozen until the next reviewer spawn bumps it.
		var round int
		if err := pool.QueryRow(ctx,
			`SELECT review_rounds FROM tasks WHERE id = $1`, c.taskID).Scan(&round); err != nil {
			log.Printf("pipeline: dispatch: fixer round lookup %s: %v", c.taskID, err)
			continue
		}
		if err := recordFixEpisode(ctx, pool, agentID, c.taskID, round, c.reviewerAgent); err != nil {
			// Prompt miss heals on the next tick (fixerPromptHealSQL).
			log.Printf("pipeline: dispatch: record fix episode %s: %v", c.taskID, err)
		}
		// MAQ-25: the episode's pickup marker on the PR — best effort, with
		// the one-line reason distilled from the findings (reviewer round or
		// gate failure, whichever the verdict carries).
		postPickupComment(ctx, pool, g, c.taskID,
			fixerPickupNeedle(round),
			fixerPickupBody(taskIssueKey(ctx, pool, c.taskID), round, fixPickupReason(ctx, pool, c.taskID, c.reviewerAgent)))
		log.Printf("pipeline: dispatch: spawned fixer %s for task %s (round %d, worktree %s)", agentID, c.taskID, round, c.worktree)
	}
	return fixerPromptPass(ctx, pool)
}

// fixerPromptPass heals the crash-between-spawn-and-enqueue case for fixers
// (mirrors promptPass for reviewers).
func fixerPromptPass(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, fixerPromptHealSQL)
	if err != nil {
		return err
	}
	type gap struct {
		agentID, taskID string
		round           int
		reviewerAgent   string
	}
	var gaps []gap
	for rows.Next() {
		var g gap
		if err := rows.Scan(&g.agentID, &g.taskID, &g.round, &g.reviewerAgent); err != nil {
			rows.Close()
			return err
		}
		gaps = append(gaps, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, g := range gaps {
		log.Printf("pipeline: dispatch: healing missing fix prompt %s round %d", g.taskID, g.round)
		tx, err := pool.Begin(ctx)
		if err != nil {
			log.Printf("pipeline: dispatch: heal fix prompt %s: %v", g.taskID, err)
			continue
		}
		if err := enqueueFixPrompt(ctx, tx, g.agentID, g.taskID, g.round, g.reviewerAgent); err != nil {
			tx.Rollback(ctx)
			log.Printf("pipeline: dispatch: heal fix prompt %s: %v", g.taskID, err)
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			log.Printf("pipeline: dispatch: heal fix prompt %s: %v", g.taskID, err)
		}
	}
	return nil
}

// latestFindings returns the reviewer's newest assistant message — the same
// row latestVerdict parses; per the soul contract the reply body IS the
// numbered findings list. Tail-capped to maxFindingsChars.
func latestFindings(ctx context.Context, q queryRow, reviewerAgent string) (string, error) {
	var text *string
	err := q.QueryRow(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content ? 'text'
		ORDER BY created_at DESC LIMIT 1
	`, reviewerAgent).Scan(&text)
	if err != nil {
		return "", err
	}
	if text == nil {
		return "", fmt.Errorf("no findings text from %s", reviewerAgent)
	}
	t := *text
	if len(t) > maxFindingsChars {
		t = t[len(t)-maxFindingsChars:]
	}
	return t, nil
}

// latestGateFindings returns the newest merge-gate failure observation for
// the task — parkGateFailure's record (failing step, exact command, trimmed
// output). This is the findings source for fix episodes whose verdict is
// merger-authored (MAQ-331): a gate re-open has no reviewer round behind it,
// so the work order is the gate output itself — the same text
// merge_queue.error_msg carries, readable here instead of only by a DB
// query. Tail-capped to maxFindingsChars like latestFindings.
func latestGateFindings(ctx context.Context, q queryRow, taskID string) (string, error) {
	var text *string
	err := q.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'observation' AND agent_id = 'merger'
		  AND content LIKE '%gate failed on branch %'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&text)
	if err != nil {
		return "", err
	}
	if text == nil {
		return "", fmt.Errorf("no gate-failure observation for %s", taskID)
	}
	t := *text
	if len(t) > maxFindingsChars {
		t = t[len(t)-maxFindingsChars:]
	}
	return t, nil
}

// fixFindings resolves the fix prompt's findings block: the verdict agent's
// newest outbox text (a reviewer round — the soul contract puts the numbered
// findings at the top of the final reply), falling back to the newest
// merge-gate failure observation when that agent never streamed (a merger
// verdict, MAQ-331). Both sources tail-capped to maxFindingsChars.
func fixFindings(ctx context.Context, q queryRow, taskID, reviewerAgent string) (string, error) {
	f, err := latestFindings(ctx, q, reviewerAgent)
	if err == nil {
		return f, nil
	}
	return latestGateFindings(ctx, q, taskID)
}

// recordFixEpisode inserts the episode marker (task_context kind 'fix',
// content 'round <N>' — the dedup key fixerCandidatesSQL reads) and then
// enqueues the fix prompt. The marker commits FIRST and ALONE: its presence,
// not the prompt's, is what stops re-spawning for this episode (a findings
// load failure must not un-bound the fixer mint — the prompt miss heals via
// fixerPromptPass, and a permanently missing findings text is bounded by the
// watchdog parking the task). The inbox insert dedups on
// (origin_channel, external_msg_id).
func recordFixEpisode(ctx context.Context, pool *pgxpool.Pool, agentID, taskID string, round int, reviewerAgent string) error {
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'fix', $3)
	`, taskID, agentID, fmt.Sprintf("round %d", round)); err != nil {
		return fmt.Errorf("insert fix row: %w", err)
	}
	// MAQ-41: the fixer owns this episode — claim the task for it. The
	// completion route (scripts/maquinista-done) advances the task only
	// when claimed_by matches the finishing agent; a changes_requested
	// task carries no live worker claim (the implementor's was released
	// at its done, or went stale through a park), so without this the
	// fixer's done flips the agent row but NOT the task — the episode
	// wedges with the fix row consumed (the MAQ-37 PR #44 shape). The
	// guard keeps the claim scoped to the fixer's own state; done clears
	// it again (claimed_by=NULL) exactly as the done-path branch expects.
	if _, err := pool.Exec(ctx, `
		UPDATE tasks SET claimed_by = $2, claimed_at = NOW()
		WHERE id = $1 AND status = 'changes_requested'
	`, taskID, agentID); err != nil {
		return fmt.Errorf("claim task for fixer: %w", err)
	}
	recordFixBase(ctx, pool, taskID, round, taskWorktree(ctx, pool, taskID))
	// MAQ-22: the episode marker above is the exactly-once guard — it is
	// what fixerCandidatesSQL keys on — so the round-started one-liner
	// fires exactly once per fixer episode. Task-stamped (MAQ-37): links
	// + reply-to-task key ride with the note.
	notifyTaskf(ctx, pool, taskID, "🔧 Fixer started — %s: fixer round %d started — resolving the reviewer's findings.",
		TaskTitle(ctx, pool, taskID), round)
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := enqueueFixPrompt(ctx, tx, agentID, taskID, round, reviewerAgent); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- fixer episode progress (MAQ-92) --------------------------------
//
// A fixer can push its commits and still end the turn without
// maquinista-done (silent success). Re-arming the SAME episode forever is
// the churn loop: no new work, no round advance, no terminal park. The
// watchdog therefore asks one question before re-arming — did the branch
// actually move during the episode?
//
// The baseline is recorded when the round's FIRST fixer spawns (a
// fix_base task_context row, kind-scoped to the round) and preserved across
// watchdog re-arms, so a later leg cannot hide an earlier push by
// re-recording the tip. Both the local HEAD and the remote-tracking branch
// are compared: guest fixers push through the relay while the host worktree
// stays stale (the MAQ-304 shape), so local-HEAD-only detection misses the
// evidence. Legacy episodes without a baseline fall back to the commit
// timestamp vs the fix row's start time.

const fixBaseKind = "fix_base"

// taskWorktree resolves a task's worktree path ("" when unset).
func taskWorktree(ctx context.Context, q queryRow, taskID string) string {
	var wt *string
	if err := q.QueryRow(ctx, `SELECT worktree_path FROM tasks WHERE id = $1`, taskID).Scan(&wt); err != nil || wt == nil {
		return ""
	}
	return *wt
}

// fixRemoteSHA resolves origin/<current-branch> in a worktree, best effort.
func fixRemoteSHA(worktree string) string {
	branch, err := gitrepo.CurrentBranch(worktree)
	if err != nil || branch == "" || branch == "HEAD" {
		return ""
	}
	sha, err := gitrepo.RevParse(worktree, "origin/"+branch)
	if err != nil {
		return ""
	}
	return sha
}

// recordFixBase records the episode's starting tip once per round. The NOT
// EXISTS guard is deliberate: watchdog re-arms re-use the same round and
// must keep the original baseline, otherwise a pushed commit from an
// earlier leg is forgotten and the next retire re-fixes from scratch.
func recordFixBase(ctx context.Context, pool *pgxpool.Pool, taskID string, round int, worktree string) {
	wt := strings.TrimSpace(worktree)
	if wt == "" {
		return
	}
	if st, err := os.Stat(wt); err != nil || !st.IsDir() {
		return
	}
	local, err := gitrepo.RevParse(wt, "HEAD")
	if err != nil || local == "" {
		return
	}
	content := fmt.Sprintf("round %d %s %s", round, local, fixRemoteSHA(wt))
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, 'pipeline', $2, $3
		WHERE NOT EXISTS (
		      SELECT 1 FROM task_context
		      WHERE task_id = $1 AND kind = $2 AND content LIKE $4)
	`, taskID, fixBaseKind, content, fmt.Sprintf("round %d %%", round)); err != nil {
		log.Printf("pipeline: dispatch: record fix baseline %s round %d: %v", taskID, round, err)
	}
}

// loadFixBaseline reads the round's recorded local/remote tips.
func loadFixBaseline(ctx context.Context, pool *pgxpool.Pool, taskID string, round int) (local, remote string, ok bool, err error) {
	var content string
	err = pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = $2 AND content LIKE $3
		ORDER BY created_at ASC LIMIT 1
	`, taskID, fixBaseKind, fmt.Sprintf("round %d %%", round)).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	fields := strings.Fields(content)
	if len(fields) < 3 || fields[2] == "" {
		return "", "", false, nil
	}
	if len(fields) >= 4 {
		remote = fields[3]
	}
	return fields[2], remote, true, nil
}

// fixEpisodeAdvanced reports whether the task branch moved since the fixer
// episode began. Best-effort by design: an unreadable worktree/git failure
// reads false (the caller then applies the churn budget rather than
// silently trusting a phantom push).
func fixEpisodeAdvanced(ctx context.Context, pool *pgxpool.Pool, taskID string, round int, worktree string) bool {
	wt := strings.TrimSpace(worktree)
	if wt == "" {
		return false
	}
	if st, err := os.Stat(wt); err != nil || !st.IsDir() {
		return false
	}
	// Guest pushes land on origin, not in the host worktree; refresh before
	// comparing. Failure is harmless (offline/relay hiccup → local check).
	_ = gitrepo.Fetch(wt, "origin")
	local, err := gitrepo.RevParse(wt, "HEAD")
	if err != nil || local == "" {
		return false
	}
	remote := fixRemoteSHA(wt)

	baseLocal, baseRemote, ok, err := loadFixBaseline(ctx, pool, taskID, round)
	if err == nil && ok {
		if baseLocal != "" && baseLocal != local {
			return true
		}
		if remote != "" {
			// A branch that had no remote tip at episode start, or whose
			// remote tip moved, carries the fixer's push.
			if baseRemote == "" || baseRemote != remote {
				return true
			}
		}
		return false
	}

	// Legacy episode (no baseline row): compare the branch tip's commit time
	// with the fix row that launched the episode.
	var started time.Time
	if err := pool.QueryRow(ctx, `
		SELECT created_at FROM task_context
		WHERE task_id = $1 AND kind = 'fix' AND content = $2
		ORDER BY created_at DESC LIMIT 1
	`, taskID, fmt.Sprintf("round %d", round)).Scan(&started); err != nil {
		return false
	}
	if t, err := gitrepo.CommitTime(wt, "HEAD"); err == nil && !t.Before(started) {
		return true
	}
	branch, berr := gitrepo.CurrentBranch(wt)
	if berr == nil && branch != "" && branch != "HEAD" {
		if t, err := gitrepo.CommitTime(wt, "origin/"+branch); err == nil && !t.Before(started) {
			return true
		}
	}
	return false
}

// reReviewFixerTx is the silent-success-with-push transition: the fixer's
// work is on the branch, only the done verb went missing. Send the task to
// review (the MarkDone done-path shape) instead of re-running the fixer on
// findings it already resolved. Guarded on changes_requested; a raced row
// leaves the retire as the only write.
func reReviewFixerTx(ctx context.Context, tx pgx.Tx, taskID, agentID string, round int) error {
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'review', done_at = NOW(), claimed_by = NULL, claimed_at = NULL
		WHERE id = $1 AND status = 'changes_requested'
	`, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'verdict', $3)
	`, taskID, agentID, fmt.Sprintf("silent_success: fixer pushed new commits in round %d but ended its turn without maquinista-done; task sent straight to review (no respawn budget burned)", round))
	return err
}

// fixerPromptBody is the per-episode briefing. The fixer soul carries the
// full method (findings top to bottom, proofs re-run, no scope growth); this
// carries the findings and the round specifics. Findings is source-neutral
// wording: a reviewer round ships the reviewer's findings, a gate re-open
// (MAQ-331) ships the gate's failing step + output. The done verb is named
// by its ABSOLUTE worktree path when resolvable (MAQ-94 — the bare command
// name stalled the 06/12 fixer when the worktree's scripts/ dir was not on
// the pane PATH).
func fixerPromptBody(taskID string, round int, findings, doneVerb string) string {
	return fmt.Sprintf(
		"Fix round for task %s (review round %d failed). The findings to resolve follow. "+
			"Your cwd is the task worktree — same branch, same PR as the rounds before. "+
			"Resolve every finding, re-run the affected proofs, and push. "+
			"Finish with: %s %s \"<summary naming the findings resolved and carrying the PROOF line>\".\n\n"+
			"%s\n\nFindings:\n%s",
		taskID, round, doneVerb, taskID, proofcontract.ContractText, findings)
}

func enqueueFixPrompt(ctx context.Context, tx pgx.Tx, agentID, taskID string, round int, reviewerAgent string) error {
	findings, err := fixFindings(ctx, tx, taskID, reviewerAgent)
	if err != nil {
		return fmt.Errorf("load findings: %w", err)
	}
	verb := doneVerb(ctx, tx, taskID)
	content, err := json.Marshal(map[string]any{
		"type":    "fix",
		"task_id": taskID,
		"round":   round,
		"prompt":  fixerPromptBody(taskID, round, findings, verb),
	})
	if err != nil {
		return err
	}
	// UPSERT, not enqueue: the dedup key is round-scoped and global. A
	// consumed prompt row from an earlier leg of the SAME round (e.g. a
	// gate re-open after a completed fixer) would otherwise swallow the
	// fresh fixer's prompt and leave the task promptless. Repoint the row
	// at the new agent and reset it for redelivery, exactly as the review
	// spawn path does.
	_, err = mailbox.UpsertInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:       agentID,
		FromKind:      "system",
		FromID:        "pipeline",
		OriginChannel: "task",
		ExternalMsgID: fmt.Sprintf("fix:%s:%d", taskID, round),
		Content:       content,
	})
	return err
}

func scanReviewers(ctx context.Context, pool *pgxpool.Pool, sql string, args []any, out *[]liveReviewer) error {
	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r liveReviewer
		if err := rows.Scan(&r.agentID, &r.session, &r.window, &r.taskID, &r.taskTitle, &r.round, &r.worktree, &r.cause); err != nil {
			return err
		}
		*out = append(*out, r)
	}
	return rows.Err()
}

func killReviewerPane(sessionName, session, window string, killWindow func(session, windowID string) error) {
	if killWindow == nil {
		return
	}
	s := session
	if s == "" {
		s = sessionName
	}
	if window == "" {
		return
	}
	if err := killWindow(s, window); err != nil {
		log.Printf("pipeline: dispatch: kill window %s:%s: %v (continuing)", s, window, err)
	}
}
