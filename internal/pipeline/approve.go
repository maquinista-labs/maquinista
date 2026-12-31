// Comment-action approve (MAQ-11): the human release authority is a comment
// from an allowed approver on a surface he already has open — the Telegram
// Pipeline topic or the ticket-system issue. Both surfaces route into the
// same verb arm (ApproveRef → RunMergeOnApprove); there is no new merge code
// path. Exactly-once for ticket comments is enforced by consuming comment
// ids into ticket_comment_log, with merge_queue's partial live index as the
// second guard.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// ApproveAction is the explicit human decision for a parked task (MAQ-364).
// There is no implicit third path: accept-head goes to ready_to_merge,
// another-round goes back to ready for the implementor.
type ApproveAction string

const (
	// ApproveAcceptHead accepts the current branch head: rematerialize it
	// once (rebase/merge-up) and flip pending_approval -> ready_to_merge.
	ApproveAcceptHead ApproveAction = "head"
	// ApproveAnotherRound re-dispatches the implementor: pending_approval ->
	// ready. It never touches the approved head and never sets approved_by.
	ApproveAnotherRound ApproveAction = "reround"
)

// ApproveOptions carries the explicit decision plus the audit actor.
type ApproveOptions struct {
	// Action applies to pending_approval tasks. Empty defaults to
	// ApproveAcceptHead (a bare `approve` means "accept this head").
	Action ApproveAction
	// Actor is the human identity recorded on the transition.
	Actor string
	// Force is the MAQ-92 changes_requested operator escape.
	Force bool
}

// ApproveOutcome reports what ApproveRef saw and did.
type ApproveOutcome struct {
	TaskID string // resolved (full) task id
	Status string // latest task status AFTER acting (fresh read; never pre-action)
	Ran    bool   // true when the gh merge flow ran for this task
	Forced bool   // true when --force lifted changes_requested to ready_to_merge
	// Accepted is true when a pending_approval task took the accept-head
	// path into ready_to_merge (MAQ-364).
	Accepted bool
	// Rematerialized is true when accept-head actually folded the base into
	// the parked branch once before the transition.
	Rematerialized bool
	// Reround is true when the explicit another-round decision re-dispatched
	// the implementor (pending_approval -> ready).
	Reround bool
}

// ApproveRef is the shared approve-verb arm behind the CLI, the Telegram
// Pipeline-topic verb and ticket-comment approves. A bare approve now means
// the explicit accept-head decision on a parked task (MAQ-364): rematerialize
// the branch once and move to ready_to_merge, never back to ready. A task
// already in ready_to_merge merges under gh mode exactly as before. The
// variadic force retains the MAQ-92 changes_requested escape for old callers.
func ApproveRef(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, prov TicketProvider, teamID, taskRef, note string, force ...bool) (*ApproveOutcome, error) {
	opts := ApproveOptions{Action: ApproveAcceptHead}
	if len(force) > 0 && force[0] {
		opts.Force = true
	}
	return ApproveRefWithOptions(ctx, pool, mCfg, prov, teamID, taskRef, note, opts)
}

// ApproveRefWithOptions is the explicit-decision approve arm (MAQ-364).
func ApproveRefWithOptions(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, prov TicketProvider, teamID, taskRef, note string, opts ApproveOptions) (*ApproveOutcome, error) {
	if opts.Action == "" {
		opts.Action = ApproveAcceptHead
	}
	if opts.Action != ApproveAcceptHead && opts.Action != ApproveAnotherRound {
		return nil, fmt.Errorf("pipeline: unknown approve decision %q (want %q or %q)", opts.Action, ApproveAcceptHead, ApproveAnotherRound)
	}
	return approveRef(ctx, pool, mCfg, prov, teamID, taskRef, note, opts)
}

// ApproveRefForce is ApproveRef with the explicit operator override. With
// force=true a task in changes_requested is lifted to ready_to_merge first
// (MAQ-92: the PR #77 churn left the operator escape unreachable — approve
// refused changes_requested while the fixer loop kept re-arming). The flip
// is guarded on the status, records the audit note, and enqueues the same
// open_pr obligation the verdict path uses; the gh merge flow then runs
// exactly as a normal approve. A pending_approval task still takes the
// explicit accept-head decision unless the caller supplies reround.
func ApproveRefForce(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, prov TicketProvider, teamID, taskRef, note string) (*ApproveOutcome, error) {
	return ApproveRefWithOptions(ctx, pool, mCfg, prov, teamID, taskRef, note, ApproveOptions{
		Action: ApproveAcceptHead,
		Force:  true,
	})
}

func approveRef(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, prov TicketProvider, teamID, taskRef, note string, opts ApproveOptions) (*ApproveOutcome, error) {
	taskID, err := db.ResolvePartialID(pool, taskRef)
	if err != nil {
		return nil, err
	}
	t, err := db.GetTask(pool, taskID)
	if err != nil {
		return nil, err
	}
	out := &ApproveOutcome{TaskID: taskID, Status: t.Status}
	humanActor := strings.TrimSpace(opts.Actor)
	if humanActor == "" {
		humanActor = "approve"
	}
	if opts.Force && t.Status == "changes_requested" {
		forced, err := forceChangesRequestedToReady(ctx, pool, mCfg, taskID, note)
		if err != nil {
			return out, err
		}
		if forced {
			out.Forced = true
			out.Status = "ready_to_merge"
			if mCfg.Mode != MergeModeGH {
				return out, nil
			}
			recordHumanAssertionRemovalClear(ctx, pool, taskID, humanActor, "human force-approved the removed witnesses")
			if err := RunMergeOnApprove(ctx, pool, mCfg, prov, teamID, taskID); err != nil {
				refreshApproveStatus(pool, taskID, out)
				return out, err
			}
			out.Ran = true
			refreshApproveStatus(pool, taskID, out)
			return out, nil
		}
		// Raced out of changes_requested: fall through to the normal status
		// gate with the freshly observed state.
		t, err = db.GetTask(pool, taskID)
		if err != nil {
			return out, err
		}
		out.Status = t.Status
	}

	switch t.Status {
	case "pending_approval":
		return approvePending(ctx, pool, mCfg, prov, taskID, note, opts, out)
	case "ready_to_merge":
		// An accepted head is never re-implemented. The only decision here
		// is the merge itself; "another round" belongs to a human comment /
		// reject flow, not an approve over an already accepted head.
		if opts.Action == ApproveAnotherRound {
			return out, fmt.Errorf("pipeline: task %s is already ready_to_merge — its head was accepted; a reround would re-implement over the approved branch", taskID)
		}
		if mCfg.Mode != MergeModeGH {
			return out, nil
		}
		if note != "" {
			// Audit first: the approve happened even if the merge then hits
			// infrastructure trouble (the queue entry records that side).
			db.AddObservation(pool, taskID, "merger", note)
		}
		// VG-4: a human approve is an explicit clear for the head being
		// merged, so the assertion-removal tripwire records the decision
		// instead of blocking a merge the operator just authorized.
		recordHumanAssertionRemovalClear(ctx, pool, taskID, humanActor, "human approved the removed witnesses")
		if err := RunMergeOnApprove(ctx, pool, mCfg, prov, teamID, taskID); err != nil {
			refreshApproveStatus(pool, taskID, out)
			return out, err
		}
		out.Ran = true
		refreshApproveStatus(pool, taskID, out)
		return out, nil
	default:
		return out, nil
	}
}

// approvePending implements the only two exits from pending_approval
// (MAQ-364). Accept-head rematerializes the parked branch ONCE before the
// guarded flip; another-round deliberately leaves the branch alone for the
// fresh implementor.
func approvePending(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, prov TicketProvider, taskID, note string, opts ApproveOptions, out *ApproveOutcome) (*ApproveOutcome, error) {
	actor := strings.TrimSpace(opts.Actor)
	if actor == "" {
		actor = "approve"
	}
	if opts.Action == ApproveAnotherRound {
		if err := db.RequeueTask(pool, taskID, actor); err != nil {
			return out, err
		}
		msg := fmt.Sprintf("approve decision by %s: another round — re-dispatching the implementor (pending_approval→ready).", actor)
		if note != "" {
			msg += " " + note
		}
		db.AddObservation(pool, taskID, "merger", msg)
		notifyTaskf(ctx, pool, taskID, "🔁 Another round requested — %s: requested by %s — the implementor is re-dispatched on the same worktree/PR.",
			taskTitle(ctx, pool, taskID), actor)
		out.Reround = true
		out.Status = "ready"
		return out, nil
	}

	// Accept-head: rematerialize once (only when there is a branch + PR to
	// materialize). A failure leaves the task parked — never flip to
	// ready_to_merge over a branch we could not prepare.
	info, err := loadTaskMergeInfo(pool, taskID)
	if err != nil {
		return out, err
	}
	canRematerialize := info.WorktreePath != ""
	if mCfg.Mode == MergeModeGH {
		canRematerialize = canRematerialize && info.PRURL != "" && mCfg.Gh != nil
	}
	if canRematerialize {
		healed, err := RematerializeParkedBranch(ctx, pool, mCfg, mCfg.Gh, taskID, info.PRURL, info.WorktreePath)
		if err != nil {
			return out, err
		}
		out.Rematerialized = healed
	}
	accepted, err := db.AcceptTaskHead(pool, taskID, actor)
	if err != nil {
		return out, err
	}
	if !accepted {
		// Raced out of pending_approval (another decision won). Report the
		// state the winner left; never apply a second transition.
		if fresh, ferr := db.GetTask(pool, taskID); ferr == nil {
			out.Status = fresh.Status
		}
		return out, nil
	}
	recordHumanAssertionRemovalClear(ctx, pool, taskID, actor, "human accepted the head carrying removed witnesses")
	msg := fmt.Sprintf("approve decision by %s: accept current head — pending_approval→ready_to_merge (branch rematerialized=%v)", actor, out.Rematerialized)
	if note != "" {
		msg += ". " + note
	}
	db.AddObservation(pool, taskID, "merger", msg)
	notifyTaskf(ctx, pool, taskID, "✅ Current head accepted — %s: accepted by %s — the card moved to Ready to Merge (no implementor re-dispatch).",
		taskTitle(ctx, pool, taskID), actor)
	out.Accepted = true
	out.Status = "ready_to_merge"
	return out, nil
}

// refreshApproveStatus records the post-action task state so the shared
// operator-action result never reports the status the task had before the
// transition or merge attempt.
func refreshApproveStatus(pool *pgxpool.Pool, taskID string, out *ApproveOutcome) {
	if fresh, err := db.GetTask(pool, taskID); err == nil && fresh != nil {
		out.Status = fresh.Status
	}
}

// forceChangesRequestedToReady is the --force state transition: only
// changes_requested is liftable, guarded in one UPDATE. The open_pr intent
// mirrors applyVerdict's ready_to_merge obligation so a task whose PR row is
// missing can still be published by the drainer; uq_task_outbox_live makes
// the enqueue idempotent.
//
// The flip is not complete on its own: the round's fix episode and any live
// fixer belong to the changes_requested state being left. They are released
// in the SAME transaction (the guarded task UPDATE is the single winner), so
// a forced merge that later fails its gate returns to changes_requested with
// a clean episode a fresh fixer can claim, and no orphan fixer holds the
// task's unique live slot while the merge runs.
func forceChangesRequestedToReady(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, taskID, note string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var id string
	var round int
	err = tx.QueryRow(ctx, `
		UPDATE tasks
		SET status = 'ready_to_merge', claimed_by = NULL, claimed_at = NULL
		WHERE id = $1 AND status = 'changes_requested'
		RETURNING id, review_rounds
	`, taskID).Scan(&id, &round)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("pipeline: force approve %s: %w", taskID, err)
	}
	if note == "" {
		note = "force-approved from changes_requested"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'merger', 'observation', $2)
	`, taskID, note); err != nil {
		return false, err
	}

	// Snapshot the live fixers' pane bindings before retiring them (the
	// retire clears tmux_window), then release the round's fix episode.
	// fixerCandidatesSQL keys on that row; deleting it is what lets a gate
	// failure re-derive a fixer for this same round.
	type fixerLeg struct{ agentID, session, window string }
	rows, err := tx.Query(ctx, `
		SELECT id, COALESCE(tmux_session, ''), COALESCE(instance_ref, '')
		FROM agents
		WHERE task_id = $1 AND role = $2 AND status <> 'dead'
		FOR UPDATE
	`, taskID, fixerRole)
	if err != nil {
		return false, err
	}
	var fixers []fixerLeg
	for rows.Next() {
		var f fixerLeg
		if err := rows.Scan(&f.agentID, &f.session, &f.window); err != nil {
			rows.Close()
			return false, err
		}
		fixers = append(fixers, f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	for _, f := range fixers {
		when := fmt.Sprintf("force-approved: retired live fixer %s (round %d) before merging", f.agentID, round)
		if _, err := retireAgentRowTx(ctx, tx, f.agentID, taskID, when, "", nil); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM task_context
		WHERE task_id = $1 AND kind = 'fix' AND content = $2
	`, taskID, fmt.Sprintf("round %d", round)); err != nil {
		return false, err
	}
	// The baseline belongs to the episode being released. Leaving it behind
	// would let a re-derived fixer inherit a pre-force tip: a no-op fixer on
	// a branch that already carries the previous push would then be
	// misclassified as advanced and sent straight back to review instead of
	// spending the churn budget. The fresh episode records its own baseline
	// at spawn.
	if _, err := tx.Exec(ctx, `
		DELETE FROM task_context
		WHERE task_id = $1 AND kind = $2 AND content LIKE $3
	`, taskID, fixBaseKind, fmt.Sprintf("round %d %%", round)); err != nil {
		return false, err
	}

	if err := db.EnqueueOutboxIntent(ctx, tx, taskID, "open_pr"); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	// ADR-0032: the force path retires live fixers directly through
	// retireAgentRowTx, so capture their transcripts here before the caller
	// tears the panes down.
	for _, f := range fixers {
		captureTranscriptAtTransition(ctx, f.agentID, "stop")
	}
	for _, f := range fixers {
		killReviewerPane(mCfg.SessionName, f.session, f.window, mCfg.KillWindow)
	}
	notifyTaskf(ctx, pool, taskID, "✅ Force-approved — %s: lifted from changes_requested — bypassing the fixer loop by operator request.", taskTitle(ctx, pool, taskID))
	return true, nil
}

// RejectOutcome reports what RejectRef observed and did.
type RejectOutcome struct {
	TaskID   string // resolved (full) task id
	Status   string // task status observed before acting
	Rejected bool   // true when pending_approval -> rejected
	Reason   string
}

// RejectRef is the shared reject-verb arm (MAQ-432): the explicit terminal
// exit from pending_approval, reachable from the CLI, ticket comments, PR
// comments and Telegram. Only pending_approval rejects; any other status is a
// clean no-op (mirroring ApproveRef's no-op contract). The guarded UPDATE in
// db.RejectTask is the single-winner transition; a race out of
// pending_approval is reported as the observed status with no error.
func RejectRef(ctx context.Context, pool *pgxpool.Pool, taskRef, reason, actor string) (*RejectOutcome, error) {
	taskID, err := db.ResolvePartialID(pool, taskRef)
	if err != nil {
		return nil, err
	}
	t, err := db.GetTask(pool, taskID)
	if err != nil {
		return nil, err
	}
	out := &RejectOutcome{TaskID: taskID, Status: t.Status, Reason: strings.TrimSpace(reason)}
	if t.Status != "pending_approval" {
		return out, nil
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "reject"
	}
	if err := db.RejectTask(pool, taskID, out.Reason); err != nil {
		// Raced out of pending_approval (another decision won): report the
		// state the winner left instead of erroring on a no-op.
		if fresh, ferr := db.GetTask(pool, taskID); ferr == nil && fresh.Status != "pending_approval" {
			out.Status = fresh.Status
			return out, nil
		}
		return out, err
	}
	out.Rejected = true
	msg := fmt.Sprintf("reject decision by %s: pending_approval→rejected", actor)
	if out.Reason != "" {
		msg += " — " + out.Reason
	}
	if err := db.AddObservation(pool, taskID, actor, msg); err != nil {
		log.Printf("pipeline: reject %s: observation: %v", taskID, err)
	}
	suffix := ""
	if out.Reason != "" {
		suffix = " Reason: " + out.Reason
	}
	notifyTaskf(ctx, pool, taskID, "⛔ Rejected — %s: rejected by %s.%s",
		taskTitle(ctx, pool, taskID), actor, suffix)
	return out, nil
}

// shortTaskID is the display form used in approve hints: long enough to
// resolve unambiguously in practice, short enough to type on a phone.
func shortTaskID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// approveCommentRe matches the comment verb: exactly `approve`,
// `maquinista approve`, or the `maquina approve` abbreviation, optional
// leading slash, optional trailing punctuation, case-insensitive. Anything
// else is prose — a comment that merely mentions the word must never merge,
// so the whole body has to be the verb.
var approveCommentRe = regexp.MustCompile(`^(?:/?maquin(?:ista|a)\s+approve|/?approve)[.!]?$`)

// IsApproveComment reports whether a comment body is exactly the approve
// verb (line-anchored, whitespace/punctuation-tolerant).
func IsApproveComment(body string) bool {
	return approveCommentRe.MatchString(strings.ToLower(strings.TrimSpace(body)))
}

// IsAllowedApprover matches a comment author against the configured approver
// list (case-insensitive, email or display name). An empty list is
// fail-closed: nobody approves by comment until approvers are configured.
func IsAllowedApprover(author string, approvers []string) bool {
	if author == "" || len(approvers) == 0 {
		return false
	}
	a := strings.ToLower(strings.TrimSpace(author))
	for _, want := range approvers {
		if strings.ToLower(strings.TrimSpace(want)) == a {
			return true
		}
	}
	return false
}

// DecisionComment is a parsed human decision on a pending_approval task
// (MAQ-432): approve/head, approve/reround, or reject with optional reason.
type DecisionComment struct {
	Action string // "approve", "reround", or "reject"
	Reason string
}

var (
	approveDecisionRe  = regexp.MustCompile(`(?i)^(?:(?:/?maquin(?:ista|a)\s+)?approve)(?:\s+(head|reround))?[.!]?$`)
	explicitRejectRe   = regexp.MustCompile(`(?i)^(?:/?maquin(?:ista|a)\s+)?reject\s*[:\-]\s*(.+?)[.!]?$`)
	maquinistaRejectRe = regexp.MustCompile(`(?i)^/?maquin(?:ista|a)\s+reject(?:\s+(.+))?$`)
)

// ParseDecisionComment parses the human-decision comment vocabulary from a
// ticket/PR comment body. It is intentionally anchored to the WHOLE body (or
// the explicit maquinista/maquina verb) so prose mentioning approve/reject
// never applies a decision. approve/head is Action "approve"; approve/reround
// is Action "reround"; reject carries the optional reason text.
func ParseDecisionComment(body string) (DecisionComment, bool) {
	s := strings.TrimSpace(body)
	if s == "" {
		return DecisionComment{}, false
	}
	if m := approveDecisionRe.FindStringSubmatch(s); m != nil {
		action := "approve"
		if strings.EqualFold(m[1], "reround") {
			action = "reround"
		}
		return DecisionComment{Action: action}, true
	}
	if bareRejectRe.MatchString(s) {
		return DecisionComment{Action: "reject"}, true
	}
	if m := explicitRejectRe.FindStringSubmatch(s); m != nil {
		return DecisionComment{Action: "reject", Reason: strings.TrimSpace(m[1])}, true
	}
	if m := maquinistaRejectRe.FindStringSubmatch(s); m != nil {
		return DecisionComment{Action: "reject", Reason: strings.TrimSpace(m[1])}, true
	}
	return DecisionComment{}, false
}

// IsRejectComment reports whether body is a reject decision comment.
func IsRejectComment(body string) bool {
	dec, ok := ParseDecisionComment(body)
	return ok && dec.Action == "reject"
}

// commentApproveWindow is how far back each pass looks for comments. The
// consumed-comment ledger makes re-reads harmless; the window only bounds
// the provider query and covers a restart or API outage of this length
// without losing an approve.
const commentApproveWindow = 20 * time.Minute

// CommentApprover wires the comment-approve pass to the merge verb. The
// split keeps provider/gh wiring at the cmd layer; tests substitute fakes.
type CommentApprover struct {
	// Approvers: ticket-system identities allowed to approve (empty =
	// fail-closed).
	Approvers []string
	// Approve runs the approve verb for a resolved task id. May be nil in
	// tests that only exercise parsing/filtering (consumption still happens).
	Approve func(ctx context.Context, taskID, actor string) (*ApproveOutcome, error)
	// ApproveDecision is the decision-aware form (head vs reround). When set
	// it takes precedence over Approve for approve/reround comments.
	ApproveDecision func(ctx context.Context, taskID, actor, decision string) (*ApproveOutcome, error)
	// Reject runs the terminal reject verb for pending_approval tasks.
	Reject func(ctx context.Context, taskID, actor, reason string) (*RejectOutcome, error)
}

// CommentApprovalsOnce is one comment-approve pass: for every pipeline task
// in ready_to_merge that maps to a ticket issue, fetch recent comments via
// the provider (when it implements CommentFetcher) and run the approve verb
// for each well-formed comment from a configured approver. Non-allowed
// authors are ignored silently; comments on anything but a ready_to_merge
// candidate are ignored by construction. Returns the number of approves
// processed. The comment is consumed (ticket_comment_log) BEFORE the verb
// runs, so a second identical comment — or a pagination overlap — can never
// double-merge.
func CommentApprovalsOnce(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, ca CommentApprover) (int, error) {
	fetcher, ok := prov.(CommentFetcher)
	if !ok {
		return 0, nil
	}

	// Candidates: pipeline tasks waiting on an approve decision with a
	// ticket mapping — ready_to_merge (merge) or pending_approval (explicit
	// head/reround decision, MAQ-364).
	rows, err := pool.Query(ctx, `
		SELECT m.issue_id, m.task_id
		FROM   ticket_issue_map m
		JOIN   tasks t ON t.id = m.task_id
		WHERE  t.status IN ('ready_to_merge', 'pending_approval')
	`)
	if err != nil {
		return 0, fmt.Errorf("pipeline: comment approvals select: %w", err)
	}
	defer rows.Close()
	candidates := map[string]string{} // issue id → task id
	for rows.Next() {
		var issueID, taskID string
		if err := rows.Scan(&issueID, &taskID); err != nil {
			return 0, fmt.Errorf("pipeline: comment approvals scan: %w", err)
		}
		candidates[issueID] = taskID
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("pipeline: comment approvals rows: %w", err)
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	issueIDs := make([]string, 0, len(candidates))
	for id := range candidates {
		issueIDs = append(issueIDs, id)
	}
	comments, err := fetcher.RecentComments(ctx, issueIDs, time.Now().Add(-commentApproveWindow))
	if err != nil {
		return 0, fmt.Errorf("pipeline: comment approvals fetch: %w", err)
	}

	processed := 0
	for _, c := range comments {
		dec, ok := ParseDecisionComment(c.Body)
		if !ok {
			continue
		}
		taskID, ok := candidates[c.IssueID]
		if !ok {
			continue // stale comment on an issue whose task moved on
		}
		if !IsAllowedApprover(c.Author, ca.Approvers) {
			// Silent per spec — log at debug-ish detail only.
			log.Printf("pipeline: comment %s on task %s ignored (author not in approvers)", c.ID, taskID)
			continue
		}
		var claimed string
		err := pool.QueryRow(ctx, `
			INSERT INTO ticket_comment_log (comment_id, task_id, action, actor)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (comment_id) DO NOTHING
			RETURNING comment_id
		`, c.ID, taskID, dec.Action, c.Author).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // already consumed — never double-apply
		}
		if err != nil {
			return processed, fmt.Errorf("pipeline: consuming comment %s: %w", c.ID, err)
		}
		if dec.Action == "reject" {
			if ca.Reject == nil {
				processed++
				continue
			}
			out, err := ca.Reject(ctx, taskID, c.Author, dec.Reason)
			if err != nil {
				log.Printf("pipeline: comment reject %s (task %s by %s) failed: %v", c.ID, taskID, c.Author, err)
				continue
			}
			processed++
			log.Printf("pipeline: comment reject %s → task %s (status was %s, rejected=%v, by %s)",
				c.ID, taskID, out.Status, out.Rejected, c.Author)
			continue
		}
		if ca.ApproveDecision == nil && ca.Approve == nil {
			processed++
			continue
		}
		var out *ApproveOutcome
		if ca.ApproveDecision != nil {
			decision := "head"
			if dec.Action == "reround" {
				decision = "reround"
			}
			out, err = ca.ApproveDecision(ctx, taskID, c.Author, decision)
		} else {
			out, err = ca.Approve(ctx, taskID, c.Author)
		}
		if err != nil {
			// The comment stays consumed: the attempt happened, and the
			// operator can approve again (new comment or CLI). Logging the
			// failure here; the merge flow itself already notified when it
			// recorded its own outcome.
			log.Printf("pipeline: comment %s %s (task %s by %s) failed: %v", dec.Action, c.ID, taskID, c.Author, err)
			continue
		}
		processed++
		log.Printf("pipeline: comment %s %s → task %s (status now %s, ran=%v, by %s)",
			dec.Action, c.ID, taskID, out.Status, out.Ran, c.Author)
	}
	return processed, nil
}

// RunCommentApprovals polls for approve comments at the sync cadence (the
// same 10 s pass family as sync/dispatch) until ctx is cancelled. Per-pass
// errors are logged, never fatal. Providers without comment support log
// once and exit.
func RunCommentApprovals(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, interval time.Duration, ca CommentApprover) error {
	if _, ok := prov.(CommentFetcher); !ok {
		log.Printf("pipeline: comment approvals: provider %T has no comment support — skipping", prov)
		return nil
	}
	if interval <= 0 {
		interval = 10 * time.Second
	}
	// MAQ-27: an empty approver list is a config accident made invisible —
	// the poll runs green, nothing ever approves, no error anywhere. State
	// it loudly once per start so the inert feature shows in the journal.
	if len(ca.Approvers) == 0 {
		log.Println("pipeline: comment approvals: MAQUINISTA_TICKETS_APPROVERS is empty — approve-by-comment is INERT (fail-closed); add comma-separated Linear emails/usernames to .env and restart")
	}
	log.Printf("pipeline: comment approvals polling every %s (%d approver(s) configured)", interval, len(ca.Approvers))
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if n, err := CommentApprovalsOnce(ctx, pool, prov, teamID, ca); err != nil {
			log.Printf("pipeline: comment approvals tick: %v", err)
		} else if n > 0 {
			log.Printf("pipeline: comment approvals: processed %d approve comment(s)", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
