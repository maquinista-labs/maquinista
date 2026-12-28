package pipeline

// Merge-proposal PR comment (MAQ-491). Posting the merge proposal on the PR
// is a required last step of a merger/resolve session, but the guest has no
// GitHub credential. The host already receives the proposal text as the
// session's final outbox reply (and, for a guest `done` envelope, as its
// proof), so this file transports that stored content to the PR through the
// existing GhRunner — no new generation, no guest GitHub access. Callers are
// the merger verdict pass (conflict episodes), the resolve verdict pass
// (pending_approval sessions) and the vsock completion handler.
//
// The comment is idempotent per task: a per-task advisory lock serializes
// the check/scan/post/mark sequence, a marker carrying the merger agent id
// is scanned against the PR's existing comments, and a durable task_context
// row records the completed post. A replayed done envelope, a replayed
// verdict or two concurrent deliveries therefore never duplicate it.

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

// lockMergeProposal takes the per-task advisory lock that makes the
// marker/scan/post/mark sequence atomic across goroutines and daemons. The
// unlock closure always releases the pool connection; a crashed process
// releases the session lock with its connection.
func lockMergeProposal(ctx context.Context, pool *pgxpool.Pool, taskID string) (*pgxpool.Conn, func(), error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	key := "merge-proposal:" + taskID
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		conn.Release()
		return nil, nil, err
	}
	unlock := func() {
		// The request context may already be cancelled; unlocking must still
		// run so the pooled connection is not returned with a held lock.
		if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
			log.Printf("pipeline: merge proposal: unlock %s: %v", taskID, err)
		}
		conn.Release()
	}
	return conn, unlock, nil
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
	// Serialize the whole check → scan → post → mark sequence per task. The
	// marker alone is not an atomic claim: two concurrent deliveries (a done
	// retry racing the verdict pass, or two dispatch processes) can both
	// observe no marker and both scan before either comment lands. A
	// session-level advisory lock is released automatically if this process
	// dies, and it serializes across daemons — not just goroutines.
	conn, unlock, err := lockMergeProposal(ctx, pool, taskID)
	if err != nil {
		log.Printf("pipeline: merge proposal: lock for %s (agent %s): %v — refusing to post without the dedupe lock", taskID, agentID, err)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: could not acquire the proposal dedupe lock (%v). The proposal text is stored in the session output.",
			taskTitle(ctx, pool, taskID), err)
		return
	}
	defer unlock()

	marker := mergeProposalMarker(agentID)
	var recorded bool
	if err := conn.QueryRow(ctx, `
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
			"🆘 Merge proposal comment not posted — %s: %s. The proposal text is stored in the session output; post it manually; the host retries a replayed session.",
			taskTitle(ctx, pool, taskID), msg)
		return
	}
	pr, ok, err := taskPR(ctx, conn, taskID)
	if err != nil {
		log.Printf("pipeline: merge proposal: pr_url lookup for %s: %v — cannot post", taskID, err)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: could not read the task's PR URL (%v). The proposal text is stored in the session output.",
			taskTitle(ctx, pool, taskID), err)
		return
	}
	if !ok {
		log.Printf("pipeline: merge proposal: task %s has no PR — cannot post", taskID)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: the task has no PR URL. The proposal text is stored in the session output.",
			taskTitle(ctx, pool, taskID))
		return
	}
	comments, err := g.PRComments(ctx, pr, time.Time{})
	if err != nil {
		log.Printf("pipeline: merge proposal: PR #%d comments for %s: %v — cannot post safely", pr, taskID, err)
		notifyTaskf(ctx, pool, taskID,
			"🆘 Merge proposal comment not posted — %s: could not read PR #%d comments to dedupe (%v). The proposal text is stored in the session output.",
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
			"🆘 Merge proposal comment failed — %s: could not post on PR #%d (%v). The proposal text is stored in the session output; a replay retries where the session can be re-read, or post it manually.",
			taskTitle(ctx, pool, taskID), pr, err)
		return
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, agentID, mergeProposalKind, marker); err != nil {
		// The comment is already on the PR; the marker is the fast replay
		// guard. A failed write falls back to the PR-comment scan next time.
		log.Printf("pipeline: merge proposal: recording marker for %s (agent %s): %v", taskID, agentID, err)
	}
	log.Printf("pipeline: merge proposal: posted %s on PR #%d for %s", marker, pr, taskID)
}
