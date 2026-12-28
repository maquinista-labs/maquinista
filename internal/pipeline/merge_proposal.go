package pipeline

// Merge-proposal PR comment (MAQ-491). Posting the merge proposal on the PR
// is a required last step of a merger/resolve session, but the guest has no
// GitHub credential. The host already receives the proposal text in the
// done envelope (proof), so this file transports that stored content to the
// PR through the existing GhRunner — no new generation, no guest GitHub
// access.
//
// The comment is idempotent per session: a marker carrying the merger agent
// id is scanned against the PR's existing comments before posting, so a
// replayed done envelope (lost ack, daemon restart) never duplicates it.
// Every failure is loud: logged AND surfaced on the task's Pipeline topic,
// because a missing proposal comment is exactly the silent failure MAQ-483
// exposed.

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

// mergeProposalKind is the task_context row recording that a session's
// proposal comment was posted. It is the durable half of the idempotency
// guard (the PR comment marker is the visible half): a replay skips even if
// the GitHub comment list is temporarily unreadable or a test double does
// not echo posted comments back.
const mergeProposalKind = "merge_proposal"

// mergeProposalMarker is the dedup needle stamped at the top of the
// proposal comment. The agent id scopes it to one merger/resolve session;
// the bracket-closed form cannot collide across sessions.
func mergeProposalMarker(agentID string) string {
	if agentID == "" {
		return "[merge proposal]"
	}
	return fmt.Sprintf("[merge proposal %s]", agentID)
}

// capRunes trims s to at most max runes, appending an ellipsis inside the
// budget. Unlike the human-comment renderer's "…" suffix (which may exceed
// the cap by two runes), this keeps the posted proposal strictly within the
// existing 1000/4000 caps.
func capRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 2 {
		return string(r[:max])
	}
	return string(r[:max-2]) + " …"
}

// mergeProposalCommentBody renders the PR comment: session marker + the
// proposal text the host stored from the done envelope. The whole comment
// obeys the existing per-comment (1000) trim cap; the section cap (4000) is
// applied too as a defensive bound for the single-comment body.
func mergeProposalCommentBody(agentID, proof string) string {
	body := strings.TrimSpace(proof)
	if body == "" {
		body = "(the done envelope carried no proposal text)"
	}
	marker := mergeProposalMarker(agentID)
	budget := maxCommentBodyChars - len([]rune(marker)) - 2 // marker + blank line
	if budget < 0 {
		budget = 0
	}
	body = capRunes(body, budget)
	if sectionBudget := maxHumanCommentsChars - len([]rune(marker)) - 2; sectionBudget < budget {
		body = capRunes(body, sectionBudget)
	}
	return marker + "\n\n" + body
}

// isMergerDoneAgent reports whether the done envelope belongs to a merger
// leg. The agents row is authoritative; the resolve-episode marker is the
// fallback for a row already retired/absent when the envelope is replayed.
func isMergerDoneAgent(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) bool {
	var role string
	err := pool.QueryRow(ctx, `SELECT role FROM agents WHERE id = $1`, agentID).Scan(&role)
	if err == nil && role == mergerRole {
		return true
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("pipeline: merge proposal: role lookup for %s: %v", agentID, err)
	}
	var resolve bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND agent_id = $2
			  AND kind = 'merge' AND content LIKE 'resolve %'
		)`, taskID, agentID).Scan(&resolve); err != nil {
		return false
	}
	return resolve
}

// PostMergeProposalComment posts the done envelope's proof as the
// merge-proposal comment on the task's PR, host-side. It is a no-op for
// non-merger agents and for a session whose marker already exists on the
// PR. Failures never fail the done transition (that already landed); they
// are logged and surfaced to the operator instead.
func PostMergeProposalComment(ctx context.Context, pool *pgxpool.Pool, g GhRunner, taskID, agentID, proof string) {
	if !isMergerDoneAgent(ctx, pool, taskID, agentID) {
		return
	}
	marker := mergeProposalMarker(agentID)
	var recorded bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND agent_id = $2 AND kind = $3 AND content = $4
		)`, taskID, agentID, mergeProposalKind, marker).Scan(&recorded); err != nil {
		log.Printf("pipeline: merge proposal: marker lookup for %s (agent %s): %v", taskID, agentID, err)
	} else if recorded {
		log.Printf("pipeline: merge proposal: %s already recorded for %s — skipping", marker, taskID)
		return
	}
	if g == nil {
		msg := "no GitHub runner is wired"
		log.Printf("pipeline: merge proposal: %s for task %s (agent %s) — cannot post", msg, taskID, agentID)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: %s. The proposal text is stored in the task result; post it manually or retry the done envelope.",
			taskTitle(ctx, pool, taskID), msg)
		return
	}
	pr, ok, err := taskPR(ctx, pool, taskID)
	if err != nil {
		log.Printf("pipeline: merge proposal: pr_url lookup for %s: %v — cannot post", taskID, err)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: could not read the task's PR URL (%v). The proposal text is stored in the task result.",
			taskTitle(ctx, pool, taskID), err)
		return
	}
	if !ok {
		log.Printf("pipeline: merge proposal: task %s has no PR — cannot post", taskID)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: the task has no PR URL. The proposal text is stored in the task result.",
			taskTitle(ctx, pool, taskID))
		return
	}
	comments, err := g.PRComments(ctx, pr, time.Time{})
	if err != nil {
		log.Printf("pipeline: merge proposal: PR #%d comments for %s: %v — cannot post safely", pr, taskID, err)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: could not read PR #%d comments to dedupe (%v). The proposal text is stored in the task result.",
			taskTitle(ctx, pool, taskID), pr, err)
		return
	}
	for _, c := range comments {
		if strings.Contains(c.Body, marker) {
			log.Printf("pipeline: merge proposal: %s already on PR #%d for %s — skipping", marker, pr, taskID)
			return
		}
		// A bare legacy/generic marker (no session id) is also this task's
		// proposal — never duplicate it.
		if strings.Contains(c.Body, "[merge proposal]") {
			log.Printf("pipeline: merge proposal: generic marker already on PR #%d for %s — skipping", pr, taskID)
			return
		}
	}
	body := mergeProposalCommentBody(agentID, proof)
	if err := g.PRPostComment(ctx, pr, body); err != nil {
		log.Printf("pipeline: merge proposal: PR #%d comment for %s: %v", pr, taskID, err)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment failed — %s: could not post on PR #%d (%v). The proposal text is stored in the task result; retry the done envelope or post it manually.",
			taskTitle(ctx, pool, taskID), pr, err)
		return
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, agentID, mergeProposalKind, marker); err != nil {
		// The comment is already on the PR; the marker is the fast replay
		// guard. A failed write falls back to the PR-comment scan next time.
		log.Printf("pipeline: merge proposal: recording marker for %s (agent %s): %v", taskID, agentID, err)
	}
	log.Printf("pipeline: merge proposal: posted %s on PR #%d for %s", marker, pr, taskID)
}
