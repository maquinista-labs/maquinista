// Egress-loss disposition (MAQ-427).
//
// The monitor's connection-error detector (MAQ-357) observes the guest's
// upstream LLM egress failing while the leg is still alive: consecutive
// assistant entries with stopReason=error and zero tokens. Before this pass
// the signal was informational only — the leg kept retrying until the freeze
// watchdog retired it ~30m later, and repeated losses burned the whole
// respawn budget, parking tasks as needs-human at the round cap with a
// misleading request_changes verdict even though no reviewer ever read the
// diff.
//
// egressPass turns the monitor signal into a first-class leg failure:
//
//  1. the first egress loss for an episode retires the leg immediately and
//     re-drives it once on the same round/episode (reviewer: same round;
//     fixer: same fix episode; implementor/healer: claim requeued; merger:
//     same merge episode) — no true-freeze respawn budget is touched;
//  2. a second egress loss in the same episode stops the task as an
//     explicit infrastructure failure (status failed + metadata
//     stop_reason=infra/infra_cause=egress_loss + a verdict row naming the
//     cause), never pending_approval and never a round-cap
//     request_changes.
//
// The monitor writes the signal observation with cause=egress_loss; this
// pass reads only fresh signals (5m) from live legs, so a recovered leg is
// not murdered by a stale backlog row after a daemon restart.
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

// egressVictim is one live leg with a fresh monitor egress-loss signal.
type egressVictim struct {
	agentID, session, window, role string
	taskID, title, status          string
	round                          int
}

// egressVictimsSQL selects live task legs whose CURRENT episode has a fresh
// connection-error observation from the monitor. The `created_at >
// a.started_at` clause ties the signal to this leg, not a previous pane on
// the same task; the cause literal is the monitor's MAQ-427 contract.
const egressVictimsSQL = `
SELECT a.id, a.tmux_session, a.tmux_window, a.role,
       t.id, t.title, t.status, t.review_rounds
FROM agents a
JOIN tasks t ON t.id = a.task_id
WHERE a.status IN ('running','idle','working','spawning')
  AND t.status IN ('review','changes_requested','ready_to_merge','claimed')
  AND EXISTS (
        SELECT 1 FROM task_context sig
        WHERE sig.task_id = t.id
          AND sig.agent_id = a.id
          AND sig.kind = 'observation'
          AND sig.cause = $1
          AND sig.content LIKE 'connection-error:%'
          AND sig.created_at > a.started_at
          AND sig.created_at > NOW() - make_interval(secs => $2))
ORDER BY a.started_at`

// egressPass disposes of every live leg with a fresh egress-loss signal.
// It runs AFTER the verdict passes so a verdict that landed before the loss
// is still counted; the task-status guard in the retire tx keeps a raced
// transition safe.
func egressPass(ctx context.Context, pool *pgxpool.Pool, sessionName string, killWindow func(session, windowID string) error) error {
	rows, err := pool.Query(ctx, egressVictimsSQL, CauseEgressLoss, egressSignalFresh.Seconds())
	if err != nil {
		return err
	}
	var victims []egressVictim
	for rows.Next() {
		var v egressVictim
		if err := rows.Scan(&v.agentID, &v.session, &v.window, &v.role,
			&v.taskID, &v.title, &v.status, &v.round); err != nil {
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
			log.Printf("pipeline: egress: dispose %s role=%s task=%s: %v", v.agentID, v.role, v.taskID, err)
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
	spent, err := CountEgressRetries(ctx, pool, v.taskID, prefix)
	if err != nil {
		return err
	}
	if spent >= EgressRetryCap {
		note := fmt.Sprintf("%s — egress loss: sustained upstream LLM connection errors in the guest transcript; %d egress re-drive(s) already spent (cap %d), stopping as infrastructure failure — no VERDICT landed",
			prefix, spent, EgressRetryCap)
		human := fmt.Sprintf("the %s kept losing upstream LLM egress after %d re-drive(s) — stopped the task for an infrastructure failure (not a needs-human verdict). No VERDICT was delivered.",
			label, spent)
		applied, err := RetireFrozenAgentCause(ctx, pool, v.agentID, v.taskID, "retired; stopped as an infrastructure failure", note, human, CauseEgressLoss, func(tx pgx.Tx) error {
			switch v.role {
			case fixerRole:
				if err := releaseFixEpisodeTx(ctx, tx, v.taskID); err != nil {
					return err
				}
			case mergerRole:
				if err := closeMergerEpisodeTx(ctx, tx, v.agentID, v.taskID, mergerMarker,
					fmt.Sprintf("egress loss stopped the task as an infrastructure failure after %d re-drive(s) (cap %d) — no VERDICT landed", spent, EgressRetryCap)); err != nil {
					return err
				}
			}
			return StopInfraCauseTx(ctx, tx, v.taskID, v.status, CauseEgressLoss, note)
		})
		if err != nil {
			return err
		}
		if applied {
			log.Printf("pipeline: egress: retired %s on task=%s role=%s round=%d — egress re-drive cap (%d) exhausted, stopped as infra failure",
				v.agentID, v.taskID, v.role, v.round, EgressRetryCap)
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

	note := fmt.Sprintf("%s — egress loss: sustained upstream LLM connection errors in the guest transcript; auto-retired, %s (no respawn budget burned)",
		prefix, redrive)
	human := fmt.Sprintf("the %s lost upstream LLM egress (repeated connection errors) — retired it and %s. No action needed.",
		label, redrive)
	disposition := "retired and re-armed"
	if fixerSuperseded || v.role == WorkerRole || v.role == HealerRole {
		disposition = "retired; returned to the ready queue"
	}
	applied, err := RetireFrozenAgentCause(ctx, pool, v.agentID, v.taskID, disposition, note, human, CauseEgressLoss, func(tx pgx.Tx) error {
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
			return requeueClaimedTx(ctx, tx, v.taskID)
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
		log.Printf("pipeline: egress: retired %s on task=%s role=%s round=%d — egress loss, re-driving once (budget %d/%d)",
			v.agentID, v.taskID, v.role, v.round, spent+1, EgressRetryCap)
		killReviewerPane(sessionName, v.session, v.window, killWindow)
	}
	return nil
}

// requeueClaimedTx releases a claimed task inside an egress retire's tx so
// the scheduler re-derives the implementor phase on its next wake. Guarded
// on the status: a raced transition writes nothing.
func requeueClaimedTx(ctx context.Context, tx pgx.Tx, taskID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE tasks SET status = 'ready', claimed_by = NULL, claimed_at = NULL
		WHERE id = $1 AND status = 'claimed'
	`, taskID)
	return err
}
