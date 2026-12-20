// Park fan-out (MAQ-34). Every needs-human park already posts a 🆘 note to
// the Pipeline topic, but whoever reads the PR or the Linear board got no
// pointer back to HOW to approve. This file is the one code path every park
// site reuses to fan its park out beyond Telegram:
//
//   - one comment on the task's open PR (via gh),
//   - one comment on the mapped Linear issue (when a ticket_issue_map row
//     exists and the provider can comment), and
//   - one Approve/Revise/Reject card in the Telegram Approvals topic
//     (MAQ-333 — the card the EventRouter was supposed to post but that
//     was never wired; the fan-out leg is the live arm).
//
// each stating that human review is needed and quoting the exact approval
// paths (PR-comment verb, CLI approve, Approvals-topic button).
//
// Exactly-once per park EPISODE rides two guards stacked:
//
//  1. call placement — every caller invokes this from the applied branch of
//     its guarded park transition (the same single-winner UPDATE that makes
//     the 🆘 exactly once), so a watchdog tick over an already-parked task
//     never even reaches here; and
//  2. the episode marker — claimParkFanout anchors the fan-out on the
//     newest non-fanout task_context row (the park's own verdict row) and
//     records that anchor as a 'parkfanout' marker row. A second call for
//     the same parked task computes the same anchor, loses the claim, and
//     posts nothing; a RE-park writes a fresh verdict row, the anchor
//     moves, and the new episode fans out again.
//
// Posting is best-effort on both surfaces (the notifyf contract: a failed
// comment is logged, never allowed to fail the park transition it reports).
// A PR without an open PR (no pr_url, merged/closed) degrades to the issue
// comment alone — ErrNoOpenPR is the expected, silent shape.

package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ghPoster widens a GhRunner to the PR-comment surface when the concrete
// runner also implements it (gh.Runner does: PRState + PRPostCommentURL).
// Test stubs implementing only GhRunner degrade to no PR comment — the
// fan-out's other legs are unaffected.
func ghPoster(g GhRunner) PRCommentPoster {
	if p, ok := g.(PRCommentPoster); ok {
		return p
	}
	return nil
}

// parkFanoutKind is the task_context kind stamping fan-out dedup markers.
const parkFanoutKind = "parkfanout"

// failFanoutKind stamps the marker that dedupes a merge-FAILURE fan-out by
// the failure's own signature instead of by row id (see claimFailureFanout).
const failFanoutKind = "failfanout"

// defaultFailureFanoutWindow is how long an identical merge-failure signature
// stays quiet after it fanned out once (12/12: the drain loop re-failed one
// already-merged PR every 20 s for 12 h and each terminal entry posted its own
// Approvals card — 1324 cards). A distinct failure fans out immediately;
// MAQUINISTA_MERGE_FAIL_FANOUT_WINDOW overrides the window.
const defaultFailureFanoutWindow = 30 * time.Minute

// failureSignature is the dedup key of a merge failure: the hash of its
// reason. Stable across queue entries, so the same cause repeating on entry
// 1621 and entry 1622 is ONE signature. A message that embeds per-entry noise
// hashes differently (the dedup then simply does not engage — fail open, the
// enqueue cap still bounds the loop).
func failureSignature(msg string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(msg)))
	return hex.EncodeToString(sum[:8])
}

// failureFanoutWindow resolves the suppression window.
func failureFanoutWindow() time.Duration {
	def := defaultFailureFanoutWindow
	v := strings.TrimSpace(os.Getenv("MAQUINISTA_MERGE_FAIL_FANOUT_WINDOW"))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		log.Printf("pipeline: invalid MAQUINISTA_MERGE_FAIL_FANOUT_WINDOW %q — using %s", v, def)
		return def
	}
	return d
}

// claimFailureFanout reports — and claims — the right to fan out failure sig
// for the task. Same claim trick as claimParkFanout: the marker row IS the
// claim, keyed on the signature in content, so a repeat loses. Markers older
// than the window do not count, so a human re-approve that fails the same way
// half an hour later still gets a fresh card. State-based (a row), so it holds
// across daemon restarts — an in-process flag would reset on every deploy.
func claimFailureFanout(ctx context.Context, pool *pgxpool.Pool, taskID, sig string) (bool, error) {
	var claimed int
	if err := pool.QueryRow(ctx, `
		WITH fresh AS (
				SELECT 1
				WHERE NOT EXISTS (
						SELECT 1 FROM task_context m
						WHERE  m.task_id = $1 AND m.kind = $2 AND m.content = $3
								AND  m.created_at > now() - ($4::bigint * interval '1 second'))
		), claim AS (
				INSERT INTO task_context (task_id, kind, content)
				SELECT $1, $2, $3 FROM fresh
				RETURNING 1
		)
		SELECT count(*) FROM claim
	`, taskID, failFanoutKind, sig, int64(failureFanoutWindow()/time.Second)).Scan(&claimed); err != nil {
		return false, fmt.Errorf("pipeline: failure fanout claim: %w", err)
	}
	return claimed > 0, nil
}

// ApprovalCardPoster posts the Approve/Revise/Reject card for a parked task
// to the Telegram Approvals topic (MAQ-333). Implemented by the bot's
// ApprovalHandler; wired at the cmd layer (bot → pipeline direction only —
// the pipeline never imports bot). Best-effort: the implementation logs
// failures, it never fails the park transition the fan-out reports.
type ApprovalCardPoster interface {
	PostApprovalCard(taskID string)
}

// parkFanout carries the surfaces a park fans out to (MAQ-34 + MAQ-333).
// The zero value is legal: nil gh skips the PR comment, nil prov skips the
// issue comment, nil card skips the Approvals-topic card — the Telegram 🆘
// always fires from the call site as before. Built once per loop
// (RunDispatch, ProcessMergeGH) from already-wired deps.
type parkFanout struct {
	gh   PRCommentPoster
	prov TicketProvider
	card ApprovalCardPoster
}

// notify fans one park out: Approvals-topic card + PR comment + issue
// comment, deduped per park episode. summary is the one-line reason (the
// site's own 🆘 wording, shortened); the approval-paths block is appended
// here so every surface quotes the same paths.
func (f parkFanout) notify(ctx context.Context, pool *pgxpool.Pool, taskID, summary string) {
	if f.gh == nil && f.prov == nil && f.card == nil {
		return // no fan-out surfaces wired — Telegram note only
	}
	NotifyParkFanout(ctx, pool, f.gh, f.prov, f.card, taskID, summary)
}

// NotifyParkFanout is the exported form (taskscheduler park paths call it
// through a cmd-wired closure). card may be nil (no Approvals-topic card
// that deployment). See the file comment for the dedup and error contracts.
func NotifyParkFanout(ctx context.Context, pool *pgxpool.Pool, poster PRCommentPoster, prov TicketProvider, card ApprovalCardPoster, taskID, summary string) {
	if poster == nil && prov == nil && card == nil {
		return
	}
	owner, err := claimParkFanout(ctx, pool, taskID)
	if err != nil {
		log.Printf("pipeline: park fanout %s: claim: %v", taskID, err)
		return
	}
	if !owner {
		return // already fanned out for this park episode
	}
	body := parkFanoutBody(ctx, pool, taskID, summary)

	if card != nil {
		// MAQ-333: the Approvals-topic card is the actionable surface (the
		// buttons run the same approve/reject path as the CLI). Posted
		// first — it is the leg a human can act on without leaving chat.
		card.PostApprovalCard(taskID)
	}
	if poster != nil {
		if _, url, err := PostPRComment(ctx, pool, poster, taskID, body); err != nil {
			if !errors.Is(err, ErrNoOpenPR) {
				log.Printf("pipeline: park fanout %s: PR comment: %v", taskID, err)
			} // else: no open PR — the issue comment alone carries the paths
		} else {
			log.Printf("pipeline: park fanout %s: PR comment posted: %s", taskID, url)
		}
	}
	// NOTE: each leg after the claim stays individually nil-guarded — a
	// deployment may wire any subset of the three surfaces.
	if prov != nil {
		commenter, ok := prov.(IssueCommenter)
		if !ok {
			return // provider cannot comment (surface stays Telegram-only)
		}
		var issueID *string
		if err := pool.QueryRow(ctx,
			`SELECT issue_id FROM ticket_issue_map WHERE task_id = $1`, taskID).Scan(&issueID); err != nil {
			log.Printf("pipeline: park fanout %s: issue lookup: %v", taskID, err)
			return
		}
		if issueID == nil || *issueID == "" {
			return // unmapped task — no board surface to comment on
		}
		if err := commenter.CommentOnIssue(ctx, *issueID, body); err != nil {
			log.Printf("pipeline: park fanout %s: issue comment: %v", taskID, err)
			return
		}
		log.Printf("pipeline: park fanout %s: issue comment posted on %s", taskID, *issueID)
	}
}

// claimParkFanout reports — and claims — the right to fan out the task's
// CURRENT park episode, in one statement. The anchor is the newest
// non-marker task_context row (every park writes its verdict/observation
// row inside the park tx, so the park row IS the anchor); the INSERT of a
// 'parkfanout' marker carrying that anchor is the claim. A second call for
// the same episode computes the same anchor and inserts nothing; a re-park
// moves the anchor and the fresh episode wins.
func claimParkFanout(ctx context.Context, pool *pgxpool.Pool, taskID string) (bool, error) {
	var claimed int
	if err := pool.QueryRow(ctx, `
		WITH anchor AS (
			SELECT COALESCE(MAX(id), 0) AS id
			FROM   task_context
			WHERE  task_id = $1 AND kind <> $2
		), claim AS (
			INSERT INTO task_context (task_id, kind, content)
			SELECT $1, $2, anchor.id::text FROM anchor
			WHERE NOT EXISTS (
				SELECT 1 FROM task_context m
				WHERE m.task_id = $1 AND m.kind = $2 AND m.content = anchor.id::text
			)
			RETURNING 1
		)
		SELECT count(*) FROM claim
	`, taskID, parkFanoutKind).Scan(&claimed); err != nil {
		return false, fmt.Errorf("pipeline: park fanout claim: %w", err)
	}
	return claimed > 0, nil
}

// parkCardNeedle is the MAQ-319 needle isOwnPRComment keys on for the 🆘
// park card. On a deployment whose gh token is the owner's PAT (no
// PIPELINE_GH_BOT_TOKEN), every machine comment ships under a human-voiced
// login, and without this needle the card re-opened the very round it
// reported: parked → card → comment-triggered fixer → the re-opened review
// starved again → re-parked → a fresh card (live-found on MAQ-304's review
// round 1, 10/12). Do NOT reword the sentence below without changing the
// needle — the two must stay byte-identical up to the period.
const parkCardNeedle = "This task is parked pending human review"

// parkFanoutBody renders the comment both surfaces carry: the park reason
// plus the exact approval paths (MAQ-34 body: "comment `approve` on the PR,
// or ./maquinista approve <task-uuid> --by <approver> (repo checkout, .env
// sourced), or the Approve button on the Telegram card in the Approvals
// topic"). The fixed "This task is parked pending human review." sentence
// is the reround-guard needle (parkCardNeedle) — keep it verbatim.
func parkFanoutBody(ctx context.Context, pool *pgxpool.Pool, taskID, summary string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🆘 Needs human — %s\n\n", TaskTitle(ctx, pool, taskID))
	if summary != "" {
		b.WriteString(strings.TrimSpace(summary))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Parking verdict: %s\n\n", ParkVerdictDiagnosis(ctx, pool, taskID))
	b.WriteString(parkCardNeedle + ". Ways to approve:\n")
	fmt.Fprintf(&b, "- comment `approve` on the PR, or\n")
	fmt.Fprintf(&b, "- `./maquinista approve %s --by %s` (repo checkout, `.env` sourced), or\n",
		taskID, parkApproverHint())
	b.WriteString("- the Approve button on the Telegram card in the Approvals topic.")
	return b.String()
}

// parkApproverHint resolves the identity quoted in the CLI approval example:
// the first non-email entry of MAQUINISTA_TICKETS_APPROVERS (an approver
// handle, e.g. otaviocarvalho — emails work as --by identities too but a
// handle reads better in an instruction), else the first entry verbatim,
// else a placeholder. Resolved per call: park fan-outs are rare and the
// env is process-fixed.
func parkApproverHint() string {
	for _, a := range strings.Split(os.Getenv("MAQUINISTA_TICKETS_APPROVERS"), ",") {
		if a = strings.TrimSpace(a); a != "" && !strings.Contains(a, "@") {
			return a
		}
	}
	for _, a := range strings.Split(os.Getenv("MAQUINISTA_TICKETS_APPROVERS"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			return a
		}
	}
	return "<your-approver-id>"
}
