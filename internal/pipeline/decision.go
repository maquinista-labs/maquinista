package pipeline

// Human decision verbs on a parked task (MAQ-433). The gateway exposes the
// same decisions the Telegram card and the CLI already perform, but this file
// is the single source of truth: every surface routes through one of the
// existing transition arms below (ApproveRefWithOptions / db.RejectTask), so
// the gateway can never invent a second state-machine path.
//
// Verbs:
//
//	approve — accept the current head (pending_approval → ready_to_merge),
//	          or the explicit reround sub-decision (pending_approval → ready).
//	reject  — terminal rejection (pending_approval → rejected).
//	resume  — re-dispatch the implementor (pending_approval → ready); the
//	          same transition as `maquinista requeue` / approve --reround.
//	cancel  — terminal cancellation. The state machine has one terminal
//	          "stop this work" node today (rejected); cancel is an explicit
//	          spelling of that exit with its own audit reason, not a new
//	          status.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// Canonical decision verbs.
const (
	DecisionApprove = "approve"
	DecisionReject  = "reject"
	DecisionResume  = "resume"
	DecisionCancel  = "cancel"
)

// ErrUnknownDecisionVerb marks a verb the machine does not implement.
var ErrUnknownDecisionVerb = errors.New("pipeline: unknown decision verb")

// ErrDecisionState marks a decision that does not apply to the task's current
// status (the guarded transition would affect no row).
var ErrDecisionState = errors.New("pipeline: decision does not apply to the task's current status")

// DecisionOptions is one explicit human decision. Reason is optional audit
// prose; Actor is the verified human/client identity recorded on the
// transition. Decision only applies to approve: "head" (default) or
// "reround".
type DecisionOptions struct {
	Verb     string
	Decision string
	Reason   string
	Actor    string
	Force    bool
}

// DecisionOutcome reports what the shared transition arm saw and did. Status
// is always the task's state AFTER the call (freshly re-read), so a racing
// winner is reported honestly rather than as a stale pre-state.
type DecisionOutcome struct {
	TaskID         string
	Verb           string
	PreviousStatus string
	Status         string
	Action         string
	Applied        bool
	Approve        *ApproveOutcome
}

// NormalizeDecisionVerb accepts the canonical verbs plus the spellings the
// existing surfaces already use (approve --head/--reround, requeue, reject).
// Aliases map onto the four canonical verbs; nothing else is accepted.
func NormalizeDecisionVerb(verb string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(verb))
	v = strings.ReplaceAll(v, "-", "_")
	v = strings.ReplaceAll(v, " ", "_")
	switch v {
	case "approve", "accept", "head", "approve_head", "accept_head":
		return DecisionApprove, nil
	case "reject", "deny", "discard":
		return DecisionReject, nil
	case "resume", "requeue", "rearm", "reround", "another_round", "retry":
		return DecisionResume, nil
	case "cancel", "canceled", "cancelled", "abort", "stop":
		return DecisionCancel, nil
	default:
		return "", fmt.Errorf("%w %q (want approve, reject, resume or cancel)", ErrUnknownDecisionVerb, verb)
	}
}

// ApplyDecision executes one human decision through the existing transition
// arms. taskRef is a full id or unique prefix. The returned outcome always
// carries the fresh task status, even when the decision was a documented
// no-op (for example approve on a status with no approve transition).
func ApplyDecision(ctx context.Context, pool *pgxpool.Pool, mCfg MergeConfig, prov TicketProvider, teamID, taskRef string, opts DecisionOptions) (*DecisionOutcome, error) {
	verb, err := NormalizeDecisionVerb(opts.Verb)
	if err != nil {
		return nil, err
	}
	taskID, err := db.ResolvePartialID(pool, strings.TrimSpace(taskRef))
	if err != nil {
		return nil, err
	}
	t, err := db.GetTask(pool, taskID)
	if err != nil {
		return nil, err
	}
	actor := strings.TrimSpace(opts.Actor)
	if actor == "" {
		actor = "gateway"
	}
	note := strings.TrimSpace(opts.Reason)

	out := &DecisionOutcome{
		TaskID:         taskID,
		Verb:           verb,
		PreviousStatus: t.Status,
		Status:         t.Status,
	}
	switch verb {
	case DecisionApprove:
		action := ApproveAcceptHead
		if normalizeApproveDecision(opts.Decision) == "reround" {
			action = ApproveAnotherRound
		}
		out.Action = string(action)
		ao, err := ApproveRefWithOptions(ctx, pool, mCfg, prov, teamID, taskID, note, ApproveOptions{
			Action: action,
			Actor:  actor,
			Force:  opts.Force,
		})
		if err != nil {
			return out, err
		}
		out.Approve = ao
		out.Applied = ao != nil && (ao.Accepted || ao.Reround || ao.Ran || ao.Forced)

	case DecisionResume:
		// The explicit another-round exit is the sanctioned pending_approval →
		// ready transition already used by `approve --reround` and the card's
		// "Another round" button. It keeps the worktree/branch untouched.
		out.Action = string(ApproveAnotherRound)
		ao, err := ApproveRefWithOptions(ctx, pool, mCfg, prov, teamID, taskID, note, ApproveOptions{
			Action: ApproveAnotherRound,
			Actor:  actor,
		})
		if err != nil {
			return out, err
		}
		out.Approve = ao
		out.Applied = ao != nil && ao.Reround

	case DecisionReject, DecisionCancel:
		if t.Status != "pending_approval" {
			return out, fmt.Errorf("%w: task %s is %s, not pending_approval", ErrDecisionState, taskID, t.Status)
		}
		if err := db.RejectTask(pool, taskID, note); err != nil {
			return out, err
		}
		msg := fmt.Sprintf("%s decision by %s", verb, actor)
		if note != "" {
			msg += ": " + note
		}
		// The rejection_reason column carries the source reason; the journal
		// row records who decided and which spelling was used (reject/cancel).
		_ = db.AddObservation(pool, taskID, "merger", msg)
		out.Applied = true
	}

	// Report the state the task actually holds now. A failed re-read keeps
	// the last known state; the transition itself already succeeded/failed.
	if fresh, ferr := db.GetTask(pool, taskID); ferr == nil {
		out.Status = fresh.Status
	}
	return out, nil
}

// normalizeApproveDecision returns "reround" only for the explicit alternate
// spelling; everything else (including empty) is the accept-head default.
func normalizeApproveDecision(decision string) string {
	d := strings.ToLower(strings.TrimSpace(decision))
	d = strings.ReplaceAll(d, "-", "_")
	switch d {
	case "reround", "another_round", "round", "ready":
		return "reround"
	default:
		return "head"
	}
}
