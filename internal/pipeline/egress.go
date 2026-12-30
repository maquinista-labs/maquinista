// Infra-error disposition (MAQ-427, broadened by MAQ-447).
//
// The monitor observes the leg failing at the LLM boundary while still
// alive: consecutive assistant entries with stopReason=error and zero tokens.
// MAQ-357 named the connection/egress class; MAQ-447 broadened the same path
// to every terminal error (429 quota, provider rejection, model failure)
// because the parser drops those zero-content entries and the round would
// otherwise look like a clean turn end. Before this pass
// the signal was informational only — the leg kept retrying until the freeze
// watchdog retired it ~30m later, and repeated losses burned the whole
// respawn budget, parking tasks as needs-human at the round cap with a
// misleading request_changes verdict even though no reviewer ever read the
// diff.
//
// egressPass turns the monitor signal into a first-class leg failure:
//
//  1. an infra error for an episode retires the leg immediately and re-drives
//     it on the same round/episode (reviewer: same round; fixer: same fix
//     episode; implementor/healer: claim requeued; merger: same merge
//     episode) — no true-freeze respawn budget is touched. Reviewer, fixer
//     and merger default to one re-drive; the implementor/healer arm uses
//     the larger ImplementorEgressRetryCap, and both defaults are
//     overridable via MAQUINISTA_INFRA_REDRIVE_CAP (MAQ-489);
//  2. once that role's infra-error budget is exhausted, the task stops as an
//     explicit infrastructure failure (status failed + metadata
//     stop_reason=infra/infra_cause=<cause> + a verdict row naming the
//     cause), never pending_approval and never a round-cap
//     request_changes. Egress and general LLM errors share one re-drive
//     budget, so alternating classes cannot chain fresh legs forever.
//
// The monitor writes the signal observation with cause=egress_loss or
// cause=llm_error; this pass reads only fresh signals (5m) from live legs,
// so a recovered leg is not murdered by a stale backlog row after a restart.
package pipeline

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// egressSignalFresh bounds how long a monitor signal can drive an action.
// The dispatch loop ticks every 10s, so a live loss is acted on within a
// tick; the bound only prevents a stale observation from retiring a leg
// that recovered while the daemon was down.
const egressSignalFresh = 5 * time.Minute

// egressVictim is one live leg with a fresh monitor infra-error signal.
type egressVictim struct {
	agentID, session, window, role string
	taskID, title, status          string
	round                          int
	cause                          string // CauseEgressLoss or CauseLLMError
}

// egressVictimsSQL selects live task legs whose CURRENT episode has a fresh
// monitor error observation (MAQ-357 egress loss or MAQ-447 terminal LLM
// error). The `created_at > a.started_at` clause ties the signal to this leg,
// not a previous pane on the same task; the cause column carries which
// monitor contract fired so the retire names it honestly.
const egressVictimsSQL = `
SELECT a.id, a.tmux_session, a.instance_ref, a.role,
       t.id, t.title, t.status, t.review_rounds,
       (SELECT sig.cause FROM task_context sig
        WHERE sig.task_id = t.id
          AND sig.agent_id = a.id
          AND sig.kind = 'observation'
          AND sig.cause IN ($1, $2)
          AND (sig.content LIKE 'connection-error:%' OR sig.content LIKE 'agent-error:%')
          AND sig.created_at > a.started_at
          AND sig.created_at > NOW() - make_interval(secs => $3)
        ORDER BY sig.created_at DESC, sig.id DESC LIMIT 1)
FROM agents a
JOIN tasks t ON t.id = a.task_id
WHERE a.status IN ('running','idle','working','spawning')
  AND t.status IN ('review','changes_requested','ready_to_merge','claimed')
  AND EXISTS (
        SELECT 1 FROM task_context sig
        WHERE sig.task_id = t.id
          AND sig.agent_id = a.id
          AND sig.kind = 'observation'
          AND sig.cause IN ($1, $2)
          AND (sig.content LIKE 'connection-error:%' OR sig.content LIKE 'agent-error:%')
          AND sig.created_at > a.started_at
          AND sig.created_at > NOW() - make_interval(secs => $3))
ORDER BY a.started_at`

// egressPass disposes of every live leg with a fresh infra-error signal.
// It runs AFTER the verdict passes so a verdict that landed before the loss
// is still counted; the task-status guard in the retire tx keeps a raced
// transition safe.
func egressPass(ctx context.Context, pool *pgxpool.Pool, sessionName string, killWindow func(session, windowID string) error) error {
	rows, err := pool.Query(ctx, egressVictimsSQL, CauseEgressLoss, CauseLLMError, egressSignalFresh.Seconds())
	if err != nil {
		return err
	}
	var victims []egressVictim
	for rows.Next() {
		var v egressVictim
		if err := rows.Scan(&v.agentID, &v.session, &v.window, &v.role,
			&v.taskID, &v.title, &v.status, &v.round, &v.cause); err != nil {
			rows.Close()
			return err
		}
		victims = append(victims, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range victims {
		if err := disposeEgressVictim(ctx, pool, v, sessionName, killWindow); err != nil {
			log.Printf("pipeline: egress: dispose %s role=%s task=%s cause=%s: %v", v.agentID, v.role, v.taskID, v.cause, err)
		}
	}
	return nil
}

// egressEpisodePrefix scopes the retry budget exactly like the freeze arms:
// task+round for reviewer/fixer, task for implementor/healer, and the merge
// marker's entry/attempt for mergers. "" means the role is outside this
// pass's remit (the freeze watchdog still owns it).
func egressEpisodePrefix(v egressVictim, merger mergeConflictMarker) (prefix, label, redrive string) {
	switch v.role {
	case reviewerRole:
		return fmt.Sprintf("watchdog: reviewer frozen (round %d)", v.round), "reviewer",
			"started a fresh reviewer for the same round (no round burned)"
	case fixerRole:
		return fmt.Sprintf("watchdog: fixer frozen (round %d)", v.round), "fixer",
			"re-armed the same fix episode with a fresh fixer"
	case mergerRole:
		// The marker is the episode identity (entry+attempt); a previous
		// merge attempt's egress loss must not consume this one's budget.
		episode := fmt.Sprintf("agent %s", v.agentID)
		if merger.EntryID != 0 {
			episode = fmt.Sprintf("entry %d attempt %d", merger.EntryID, merger.Attempt)
		}
		return fmt.Sprintf("watchdog: merger (%s)", episode), "merge agent",
			"re-armed the same merge episode with a fresh merge agent"
	case WorkerRole, HealerRole:
		return "watchdog: implementor", "implementor",
			"requeued the claim for a fresh implementor"
	default:
		return "", "", ""
	}
}

// infraErrorDetail names the monitor class in every retire note. The cause
// rides the observation AND the retire row, so the card/ledger never claims
// an egress loss for a quota/model failure.
func infraErrorDetail(cause string) (detail, humanDetail string) {
	if cause == CauseLLMError {
		return "LLM error: repeated terminal assistant entries (stopReason=error) without the completion verb",
			"stopped on repeated LLM errors before delivering a completion"
	}
	return "egress loss: sustained upstream LLM connection errors in the guest transcript",
		"lost upstream LLM egress (repeated connection errors)"
}

func disposeEgressVictim(ctx context.Context, pool *pgxpool.Pool, v egressVictim, sessionName string, killWindow func(session, windowID string) error) error {
	var mergerMarker mergeConflictMarker
	if v.role == mergerRole {
		var ok bool
		var err error
		mergerMarker, ok, err = latestMergeConflict(ctx, pool, v.taskID)
		if err != nil {
			return err
		}
		if !ok {
			log.Printf("pipeline: egress: merger %s on task=%s has no conflict marker — scoping its budget to the agent id", v.agentID, v.taskID)
		}
	}
	prefix, label, redrive := egressEpisodePrefix(v, mergerMarker)
	if prefix == "" {
		return nil // unknown role: leave it to the freeze watchdog
	}
	cause := v.cause
	if cause != CauseLLMError {
		cause = CauseEgressLoss
	}
	detail, humanDetail := infraErrorDetail(cause)
	spent, err := CountInfraErrorRetries(ctx, pool, v.taskID, prefix)
	if err != nil {
		return err
	}
	cap := InfraRedriveCapFromEnv()
	if v.role == WorkerRole || v.role == HealerRole {
		// Implementor deaths are admission/VM failures first. Give them the
		// same multi-step ladder the spawn-failure path uses; the ready
		// requeue below also books the exponential spawn backoff.
		cap = ImplementorInfraRedriveCapFromEnv()
	}
	if spent >= cap {
		note := fmt.Sprintf("%s — %s; %d infra re-drive(s) already spent (cap %d), stopping as infrastructure failure — no VERDICT landed",
			prefix, detail, spent, cap)
		human := fmt.Sprintf("the %s %s after %d re-drive(s) — stopped the task for an infrastructure failure (not a needs-human verdict). No VERDICT was delivered.",
			label, humanDetail, spent)
		applied, err := RetireFrozenAgentCause(ctx, pool, v.agentID, v.taskID, "retired; stopped as an infrastructure failure", note, human, cause, func(tx pgx.Tx) error {
			switch v.role {
			case fixerRole:
				if err := releaseFixEpisodeTx(ctx, tx, v.taskID); err != nil {
					return err
				}
			case mergerRole:
				if err := closeMergerEpisodeTx(ctx, tx, v.agentID, v.taskID, mergerMarker,
					fmt.Sprintf("%s stopped the task as an infrastructure failure after %d re-drive(s) (cap %d) — no VERDICT landed", detail, spent, cap)); err != nil {
					return err
				}
			}
			return StopInfraCauseTx(ctx, tx, v.taskID, v.status, cause, note)
		})
		if err != nil {
			return err
		}
		if applied {
			log.Printf("pipeline: egress: retired %s on task=%s role=%s round=%d cause=%s — infra re-drive cap (%d) exhausted, stopped as infra failure",
				v.agentID, v.taskID, v.role, v.round, cause, cap)
			killReviewerPane(sessionName, v.session, v.window, killWindow)
		}
		return nil
	}

	// A superseded fixer episode has no request_changes verdict behind it,
	// so releasing the fix row alone would leave the task changes_requested
	// with no leg able to re-derive it (the MAQ-54 shape). Requeue to ready,
	// exactly like the freeze watchdog's superseded fixer arm.
	fixerSuperseded := false
	if v.role == fixerRole {
		fixerSuperseded, err = fixerEpisodeSuperseded(ctx, pool, v.taskID)
		if err != nil {
			return err
		}
		if fixerSuperseded {
			redrive = "returned the task to the ready queue for a fresh worker (the fixer leg cannot re-derive the episode)"
		}
	}

	note := fmt.Sprintf("%s — %s; auto-retired, %s (no respawn budget burned)",
		prefix, detail, redrive)
	human := fmt.Sprintf("the %s %s — retired it and %s. No action needed.",
		label, humanDetail, redrive)
	disposition := "retired and re-armed"
	if fixerSuperseded || v.role == WorkerRole || v.role == HealerRole {
		disposition = "retired; returned to the ready queue"
	}
	applied, err := RetireFrozenAgentCause(ctx, pool, v.agentID, v.taskID, disposition, note, human, cause, func(tx pgx.Tx) error {
		switch v.role {
		case fixerRole:
			if err := releaseFixEpisodeTx(ctx, tx, v.taskID); err != nil {
				return err
			}
			if fixerSuperseded {
				return requeueFixerEpisodeTx(ctx, tx, v.taskID)
			}
			return nil
		case WorkerRole, HealerRole:
			return requeueImplementorEgressTx(ctx, tx, v.taskID, spent)
		case mergerRole:
			// The retired leg still owns the task lock. Release it in this
			// retire tx so mergerSpawnPass can acquire it on the next tick
			// instead of waiting out MergerLockStaleAfter.
			return releaseMergerLockTx(ctx, tx, v.taskID, v.agentID)
		default:
			return nil
		}
	})
	if err != nil {
		return err
	}
	if applied {
		log.Printf("pipeline: egress: retired %s on task=%s role=%s round=%d cause=%s — infra error, re-driving (budget %d/%d)",
			v.agentID, v.taskID, v.role, v.round, cause, spent+1, cap)
		killReviewerPane(sessionName, v.session, v.window, killWindow)
	}
	return nil
}

// requeueImplementorEgressTx releases a claimed implementor/healer task back
// to ready inside the egress retire's tx, behind the same exponential spawn
// backoff the spawn-failure ladder uses (MAQ-466). spent is the number of
// prior infra retries in this episode, so the delay doubles even though a
// successful claim resets tasks.spawn_failures (the visible counter still
// ticks, and the claim query honors spawn_backoff_until). Guarded on the
// status: a raced transition writes nothing.
func requeueImplementorEgressTx(ctx context.Context, tx pgx.Tx, taskID string, spent int) error {
	const (
		base = "30 seconds"
		cap  = "15 minutes"
	)
	_, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'ready',
		    claimed_by = NULL,
		    claimed_at = NULL,
		    owner_agent_id = NULL,
		    spawn_failures = spawn_failures + 1,
		    spawn_backoff_until = NOW() + LEAST($2::interval * POWER(2, $3::double precision), $4::interval)
		WHERE id = $1 AND status = 'claimed'
	`, taskID, base, spent, cap)
	return err
}
