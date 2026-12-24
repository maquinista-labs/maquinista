// One-shot completion nudge (ADR-0008 F3): when a pipeline agent's turn
// ends without the round's completion verb, the owning leg sends exactly
// ONE nudge per round — "your turn ended; finish". This file covers the
// review legs (reviewer rounds in 'review', fixer episodes in
// 'changes_requested'); the implementor phase's leg lives in
// internal/taskscheduler (same consume helper, role-specific prompt).
//
// Exactly-once, two independent guards:
//
//  1. The guarded UPDATE (pipeline.ConsumeTurnEnd): `UPDATE agents SET
//     turn_end_nudged = TRUE WHERE id=$1 AND NOT turn_end_nudged AND
//     status <> 'dead'` — the same single-winner pattern as the freeze
//     retire's status flip. Two passes, or the nudge racing a freeze
//     retire, degrade to a single fire: the loser's UPDATE matches zero
//     rows (already nudged) or is blocked by the status guard (retired).
//
//  2. The agent_inbox dedup key `nudge:<taskID>:<agentID>`: agent rows
//     are per-round mints (-rN), so the mailbox's unique
//     (origin_channel, external_msg_id) index caps the nudge at one per
//     round even across restarts, and the retire's undriven-prompt
//     deletion cleans up a nudge an agent never saw.
//
// The nudge never completes on the agent's behalf — `maquinista-done`
// (implementor/fixer) and the `VERDICT:` line (reviewer) remain the only
// accepted completion verbs. A nudged agent that stays silent flows into
// the freeze arm on schedule, where the ADR-0008 cause ledger classifies
// it silent_success (no respawn budget burn) instead of a true freeze.
package pipeline

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
)

// nudgeCandidatesSQL: live review-leg agents whose turn ended without the
// round's completion verb and whose one-shot nudge is unconsumed. $1/$2
// are the shared freeze bounds (idle secs, spawn secs) — the freeze
// predicate is EXCLUDED here so an already-frozen agent goes to the
// watchdog arm (which classifies cause) rather than getting a pointless
// nudge in the same wake; at the boundary the two legs stay
// single-fire-safe via the consume guard. UNION of both roles keeps one
// pass per dispatch tick.
const nudgeCandidatesSQL = `
SELECT a.id, a.task_id, a.role
FROM agents a
JOIN tasks t ON t.id = a.task_id
WHERE a.status <> 'dead'
  AND a.task_id IS NOT NULL
  AND a.last_turn_end_at IS NOT NULL
  AND NOT a.turn_end_nudged
  AND NOT EXISTS (
        SELECT 1 FROM task_context sig
        WHERE sig.task_id = a.task_id
          AND sig.agent_id = a.id
          AND sig.kind = 'observation'
          AND sig.cause IN ('` + CauseEgressLoss + `', '` + CauseLLMError + `')
          AND sig.created_at > a.started_at
          AND sig.created_at > NOW() - INTERVAL '5 minutes')
  AND (
        (a.role = '` + reviewerRole + `' AND t.status = 'review')
     OR (a.role = '` + fixerRole + `' AND t.status = 'changes_requested')
      )
  AND t.metadata->>'ticket_issue_id' IS NOT NULL
  AND NOT (TRUE` + FreezeFilterSQL + `)`

// ConsumeTurnEnd is the one-shot guard shared by every nudge leg
// (ADR-0008): flips agents.turn_end_nudged with a guarded UPDATE — the
// single winner (RowsAffected=1) earned the right to send THE nudge for
// this agent's round. A raced pass loses on `NOT turn_end_nudged`; a
// raced freeze retire wins instead and the status guard blocks the nudge.
func ConsumeTurnEnd(ctx context.Context, pool *pgxpool.Pool, agentID string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE agents SET turn_end_nudged = TRUE
		WHERE id = $1 AND NOT turn_end_nudged AND status <> 'dead'
	`, agentID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// nudgePass fires the review legs' one-shot completion nudges: a reviewer
// whose turn ended without a VERDICT line, a fixer whose turn ended
// without maquinista-done. Runs every dispatch tick, before the verdict
// pass; the consume guard keeps it exactly-once per round.
func nudgePass(ctx context.Context, pool *pgxpool.Pool, idle, spawn time.Duration) error {
	rows, err := pool.Query(ctx, nudgeCandidatesSQL, idle.Seconds(), spawn.Seconds())
	if err != nil {
		return err
	}
	type cand struct{ agentID, taskID, role string }
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.agentID, &c.taskID, &c.role); err != nil {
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
		fired, err := FireNudge(ctx, pool, c.agentID, c.taskID, c.role)
		if err != nil {
			log.Printf("pipeline: dispatch: nudge: %s on %s: %v", c.agentID, c.taskID, err)
			continue
		}
		if fired {
			log.Printf("pipeline: dispatch: nudge: %s %s on %s — one-shot completion nudge sent", c.role, c.agentID, c.taskID)
		}
	}
	return nil
}

// FireNudge is one nudge leg's body, shared by the review legs (this
// package) and the implementor phase (internal/taskscheduler): consume the
// one-shot guard, then enqueue + announce. Returns fired=false when the
// guard was already consumed or the agent raced to dead — no double fire.
func FireNudge(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, role string) (bool, error) {
	consumed, err := ConsumeTurnEnd(ctx, pool, agentID)
	if err != nil || !consumed {
		return false, err
	}
	if err := enqueueNudge(ctx, pool, agentID, taskID, role); err != nil {
		return false, err
	}
	completion := "`maquinista-done`" // the absolute path rides in the prompt (MAQ-94)
	if role == reviewerRole {
		completion = "the `VERDICT:` line"
	}
	log.Printf("pipeline: nudge: %s %s on %s — turn ended without %s; one-shot nudge sent", role, agentID, taskID, completion)
	notifyTaskf(ctx, pool, taskID, "⏰ Completion nudge — %s: %s %s's turn ended without %s — one-shot completion nudge sent (ADR-0008). Silence past the freeze bound still retires the round.",
		taskTitle(ctx, pool, taskID), role, agentID, completion)
	return true, nil
}

// enqueueNudge delivers the round's single nudge prompt. The external_msg_id
// is per-agent (= per round, agent rows are per-round mints), so the mailbox
// dedup is the second exactly-once guard; a nudge the agent never drives is
// dropped by the retire's undriven-prompt deletion.
func enqueueNudge(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, role string) error {
	return enqueueNudgePrompt(ctx, pool, agentID, taskID, role, nudgePromptBody(ctx, pool, role, taskID))
}

// enqueueNudgePrompt is enqueueNudge with a caller-supplied prompt body. The
// done-refusal nudge names the dirty files, so it cannot use the generic
// turn-end prompt; everything else (per-round mailbox dedup, system sender)
// stays identical.
func enqueueNudgePrompt(ctx context.Context, pool *pgxpool.Pool, agentID, taskID, role, prompt string) error {
	content, err := json.Marshal(map[string]any{
		"type":    "nudge",
		"task_id": taskID,
		"role":    role,
		"prompt":  prompt,
	})
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, _, err := mailbox.EnqueueInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:       agentID,
		FromKind:      "system",
		FromID:        "pipeline",
		OriginChannel: "task",
		ExternalMsgID: "nudge:" + taskID + ":" + agentID,
		Content:       content,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// NudgePrompt is the one-shot completion nudge body (ADR-0008): the
// agent's turn ended without the round's completion verb; the nudge names
// the verb. It never completes on the agent's behalf. The done verb is
// named by its ABSOLUTE worktree path when resolvable (MAQ-94 — the bare
// command name stalled the 06/12 fixer when scripts/ was not on the pane
// PATH); reviewer rounds keep the VERDICT-line contract, which is not a
// script and needs no path.
func NudgePrompt(role, taskID, doneVerb string) string {
	if role == reviewerRole {
		return "⚠️ Completion nudge (automated, sent once per review round): your last turn ended, but the pipeline never received a verdict — " +
			"the state machine parses ONLY the final `VERDICT:` line of a reply; findings prose is invisible to it. " +
			"Post your reply now, ending with exactly one line and nothing after it: " +
			"`VERDICT: approve` or `VERDICT: request_changes` or `VERDICT: needs_human`."
	}
	if doneVerb == "" {
		doneVerb = "maquinista-done"
	}
	return "⚠️ Completion nudge (automated, sent once per round): your last turn ended without the completion verb, " +
		"so the pipeline has nothing to process. If the work is finished, run the proofs and finish with: " +
		doneVerb + " " + taskID + " \"<summary>\". If it is not finished, continue where you left off."
}

func nudgePromptBody(ctx context.Context, q queryRow, role, taskID string) string {
	return NudgePrompt(role, taskID, doneVerb(ctx, q, taskID))
}

// DoneRefusalPrompt is the D1 refusal nudge (ADR-0031 VG-1): the done verb
// was refused because tracked files are still uncommitted. It names every
// dirty file so the agent can commit exactly the work that exists only on
// disk, then repeats the normal completion contract. It never completes on
// the agent's behalf and never resets the task.
func DoneRefusalPrompt(role, taskID, doneVerb string, dirty []string) string {
	if doneVerb == "" {
		doneVerb = "maquinista-done"
	}
	list := strings.Join(dirty, "\n  - ")
	if list == "" {
		list = "(worktree reported dirty tracked files)"
	} else {
		list = "\n  - " + list
	}
	return "⚠️ Done refused (automated dirty-tree gate, ADR-0031): the done verb was NOT accepted because the task worktree has tracked modifications that are not committed. " +
		"Review sees the branch, not your working tree, so this work would be lost. Commit it (or revert it), push, then run the completion verb again.\n" +
		"Dirty tracked files:" + list + "\n" +
		"Finish with: " + doneVerb + " " + taskID + " \"<summary>\""
}

// FireDoneRefusalNudge fires the one-shot ADR-0008 nudge for the D1 refusal
// that db.MarkDone already recorded in task context. The task transition is
// the caller's job (it was refused); this only sends the nudge. Best-effort:
// a nudge/mailbox failure is logged, never turned into a different verdict.
// Returns fired=false when the round's one-shot guard was already consumed.
func FireDoneRefusalNudge(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string, dirty []string) bool {
	if pool == nil || taskID == "" || agentID == "" {
		return false
	}
	role := "implementor"
	_ = pool.QueryRow(ctx, `SELECT COALESCE(role, 'implementor') FROM agents WHERE id = $1`, agentID).Scan(&role)
	consumed, err := ConsumeTurnEnd(ctx, pool, agentID)
	if err != nil {
		log.Printf("pipeline: done refusal nudge consume %s: %v", agentID, err)
		return false
	}
	if !consumed {
		return false
	}
	prompt := DoneRefusalPrompt(role, taskID, doneVerb(ctx, pool, taskID), dirty)
	if err := enqueueNudgePrompt(ctx, pool, agentID, taskID, role, prompt); err != nil {
		log.Printf("pipeline: done refusal nudge %s on %s: %v", agentID, taskID, err)
		return false
	}
	log.Printf("pipeline: nudge: %s %s on %s — done refused (dirty tracked tree); one-shot refusal nudge sent", role, agentID, taskID)
	notifyTaskf(ctx, pool, taskID, "⛔ Done refused — %s: %s %s tried to complete with tracked files still uncommitted (%s). One-shot refusal nudge sent; the task stays claimed (ADR-0031 VG-1).",
		taskTitle(ctx, pool, taskID), role, agentID, strings.Join(dirty, ", "))
	return true
}
