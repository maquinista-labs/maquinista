package pipeline

// PR pickup markers (MAQ-25): while a reviewer or fixer round is
// mid-flight the PR page used to be silent — activity only showed up when
// the round ENDED (the MAQ-16 verdict comment). Dispatch now posts a
// one-line pickup comment on the task's open PR at SPAWN time, so the PR
// conversation reads as a timeline:
//
//	🔁 [MAQ-25] review round 2 started
//	🔧 [MAQ-25] fixer round 2 picked this up - 1) tests missing
//	🚀 [MAQ-25] merge gate running
//
// Contract (task ACs): exactly one comment per spawn (round-scoped dedup
// needle scans the PR's existing comments — repost paths stay no-ops);
// every failure only logs (a dead GitHub path never blocks or fails the
// spawn); tasks without an open PR skip the surface entirely.
//
// All three legs ride the MAQ-16 transport (GhRunner.PRComments +
// PRPostComment) and post with no transaction open.

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// issueKeyFromTitle matches the Linear tag a claimed task's title carries
// ("[MAQ-25] Agents post...") — the keyless fallback for taskIssueKey.
var issueKeyFromTitle = regexp.MustCompile(`^\[([A-Za-z]+-\d+)\]`)

// pickupMarker renders the [MAQ-n] tag from the task's Linear issue key;
// keyless tasks (no ticket_issue_map row, no title tag) ship without it.
func pickupMarker(key string) string {
	if key == "" {
		return ""
	}
	return " [" + key + "]"
}

// reviewPickupBody renders the reviewer round's pickup line.
func reviewPickupBody(key string, round int) string {
	return fmt.Sprintf("🔁%s review round %d started", pickupMarker(key), round)
}

// fixerPickupBody renders the fixer episode's pickup line; reason (already
// one line — fixPickupReason) names what the round is picking up.
func fixerPickupBody(key string, round int, reason string) string {
	return fmt.Sprintf("🔧%s fixer round %d picked this up - %s", pickupMarker(key), round, reason)
}

// mergePickupBody renders the merge leg's pickup line.
func mergePickupBody(key string) string {
	return fmt.Sprintf("🚀%s merge gate running", pickupMarker(key))
}

// Round-scoped dedup needles. Bracket-free fragments of the bodies above,
// chosen so no needle is a substring of another round's comment
// ("round 2 started" does not occur inside "round 12 started") nor of the
// MAQ-16 verdict marker ("[review round 2]" carries no "started").
const mergePickupNeedle = "merge gate running"

func reviewPickupNeedle(round int) string {
	return fmt.Sprintf("review round %d started", round)
}

func fixerPickupNeedle(round int) string {
	return fmt.Sprintf("fixer round %d picked this up", round)
}

// pickupMarkers identifies the pipeline's own PR comments for the
// human-comment feed and the MAQ-30 reround guard: emoji + structural
// fragment pairs from the bodies above, the merge-up failure note
// (mergeUpCommentBody) and the MAQ-34 park fan-out card (parkCardNeedle —
// its fixed sentence lives in parkfanout.go). MAQ-323 makes the author the
// primary identifier — the pipeline posts every machine comment through
// the bot identity, so IsBot recognizes its output; these needles are
// defense-in-depth (MAQ-319) for posts made before the cutover or with the
// bot token unset. The park card is the live-found case of exactly that:
// on a deployment whose gh token is the owner's PAT, the 🆘 card posted
// under a human-voiced login and re-opened the very round it reported
// (parked → card → reround fixer → reviewer starves → re-parked → card…).
var pickupMarkers = []struct{ emoji, head, tail string }{
	{"🔁", "review round ", " started"},
	{"🔧", "fixer round ", " picked this up"},
	{"🚀", mergePickupNeedle, ""},
	{"🤖", "Auto merge-up failed", ""},
	{"🆘", parkCardNeedle, ""},
}

// isOwnPRComment reports whether body was posted by the pipeline itself:
// the MAQ-16 verdict comments by their [review round N] marker, the MAQ-25
// pickup markers by emoji + fragment, the merge-up failure note by its
// own fragment, the MAQ-34 park fan-out card by its fixed sentence, and the
// MAQ-491 merge-proposal comment by its [merge proposal ...] marker.
// Defense-in-depth for the author-keyed guard (MAQ-323: bot authors are
// primary now); it keeps needle-carrying bodies out of the reround trigger
// and the human-comment feed even when they were posted by a human account
// — before the bot cutover, or with the token unset (MAQ-319: a parked
// conflict must never spawn a comment-fix episode any more than a verdict
// may re-open review, and the machine's own escalation card must never
// re-open the round it reports).
func isOwnPRComment(body string) bool {
	if strings.Contains(body, reviewMarkerPrefix) {
		return true
	}
	// MAQ-491: the host-posted merge-proposal comment is machine output too.
	// The bot author is primary (MAQ-323); this keeps it out of the human
	// feed and the reround trigger when the token is unset.
	if strings.Contains(body, "[merge proposal") {
		return true
	}
	for _, m := range pickupMarkers {
		if !strings.Contains(body, m.emoji) {
			continue
		}
		if i := strings.Index(body, m.head); i >= 0 && strings.Contains(body[i+len(m.head):], m.tail) {
			return true
		}
	}
	return false
}

// maxPickupReasonChars caps the fixer pickup's one-line reason.
const maxPickupReasonChars = 120

// firstSubstantiveLine is fixPickupReason's core: the first line of text
// that carries substance (blank and VERDICT lines skipped), tail-capped. ""
// when every line is blank or a verdict.
func firstSubstantiveLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "VERDICT:") {
			continue
		}
		if runes := []rune(line); len(runes) > maxPickupReasonChars {
			return string(runes[:maxPickupReasonChars]) + " …"
		}
		return line
	}
	return ""
}

// fixPickupReason distills the episode's findings (reviewer round, or the
// merge gate's failure output for merger-authored verdicts — MAQ-331) into
// the fixer pickup's one-line reason. Any failure yields "" and the body
// falls back to the generic reason.
func fixPickupReason(ctx context.Context, pool *pgxpool.Pool, taskID, reviewerAgent string) string {
	findings, err := fixFindings(ctx, pool, taskID, reviewerAgent)
	if err != nil {
		return ""
	}
	return firstSubstantiveLine(findings)
}

// commentPickupReason distills a triggering human comment into the fixer
// pickup's one-line reason — fixPickupReason's shape applied to the comment
// body instead of reviewer findings (MAQ-30: the comment is the work order,
// so it is what the pickup names).
func commentPickupReason(body string) string {
	if line := firstSubstantiveLine(body); line != "" {
		return line
	}
	return commentTriggerFallbackReason
}

// commentTriggerFallbackReason is the comment-triggered pickup's fallback
// reason (blank or quote-only comment).
const commentTriggerFallbackReason = "addressing human PR feedback"

// genericPickupReason is the fixer pickup's fallback reason.
const genericPickupReason = "addressing review findings"

// taskIssueKey returns the task's Linear issue key for the [MAQ-n] tag:
// ticket_issue_map.issue_key first (canonical — the bridge writes it at
// claim time), the title's [KEY-n] prefix as fallback, "" when neither
// yields one. Best-effort: a lookup failure degrades to the keyless form.
func taskIssueKey(ctx context.Context, q queryRow, taskID string) string {
	var key string
	if err := q.QueryRow(ctx,
		`SELECT issue_key FROM ticket_issue_map WHERE task_id = $1 LIMIT 1`, taskID).Scan(&key); err == nil && key != "" {
		return key
	}
	var title string
	if err := q.QueryRow(ctx,
		`SELECT title FROM tasks WHERE id = $1`, taskID).Scan(&title); err != nil || title == "" {
		return ""
	}
	if m := issueKeyFromTitle.FindStringSubmatch(title); m != nil {
		return m[1]
	}
	return ""
}

// postPickupComment posts the one-line pickup marker on the task's open PR
// — best effort, once per dedup needle. Any GitHub failure (list, post) or
// missing PR logs (or stays silent) and returns: the caller's spawn/record
// path is never blocked or failed by this. The needle scan of existing
// comments keeps crash-retry and requeue paths at exactly one comment.
func postPickupComment(ctx context.Context, pool *pgxpool.Pool, g GhRunner, taskID, needle, body string) {
	if g == nil {
		return
	}
	pr, ok, err := taskPR(ctx, pool, taskID)
	if err != nil {
		log.Printf("pipeline: dispatch: pr_url lookup %s: %v (no pickup comment)", taskID, err)
		return
	}
	if !ok {
		return // no PR — nothing to post to (AC 5: no comment, no error)
	}
	comments, err := g.PRComments(ctx, pr, time.Time{})
	if err != nil {
		log.Printf("pipeline: dispatch: PR #%d comments for %s: %v — skipping pickup post", pr, taskID, err)
		return
	}
	for _, c := range comments {
		if strings.Contains(c.Body, needle) {
			return // already posted for this round/leg (crash-retry path)
		}
	}
	if err := g.PRPostComment(ctx, pr, body); err != nil {
		log.Printf("pipeline: dispatch: PR #%d pickup comment for %s: %v (continuing)", pr, taskID, err)
		return
	}
	log.Printf("pipeline: dispatch: posted pickup marker on PR #%d for %s: %s", pr, taskID, body)
}
