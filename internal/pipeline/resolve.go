package pipeline

// MAQ-533: the CLI resolve transition. Pipeline park messages have always
// told operators to run `maquinista resolve`; the command did not exist, so
// a parked task (notably one whose PR was already squash-merged) had no
// sanctioned way out except hand SQL. This verb closes that door.
//
// It is deliberately state-machine-first:
//   - pending_approval + already-merged PR: accept the current head (the
//     rematerialization is a no-op for a merged PR) and drive the merge
//     path's already-merged short-circuit to the guarded done flip.
//   - pending_approval otherwise: re-arm the task through the same
//     RequeueParkedClaim used by the operator Resolve action.
//   - failed: reopen through the guarded failed→ready transition.
//   - ready_to_merge: run the normal approve merge arm.
//
// No branch surgery or task-status UPDATE happens here.

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// ResolveOutcome reports which guarded transition the resolve verb took.
type ResolveOutcome struct {
	TaskID   string
	Status   string // task status after the action
	Merged   bool   // the task reached done via the already-merged/merge path
	Rearmed  bool   // pending_approval -> ready
	Reopened bool   // failed -> ready
}

// ResolveTask is the `maquinista resolve` arm shared by the CLI (and any
// future surface). taskRef may be a full or partial task id.
func ResolveTask(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, prov TicketProvider, teamID, taskRef, actor string) (*ResolveOutcome, error) {
	taskID, err := db.ResolvePartialID(pool, taskRef)
	if err != nil {
		return nil, err
	}
	if actor == "" {
		actor = "cli"
	}
	t, err := db.GetTask(pool, taskID)
	if err != nil {
		return nil, err
	}
	out := &ResolveOutcome{TaskID: taskID, Status: t.Status}

	switch t.Status {
	case "pending_approval":
		info, err := loadTaskMergeInfo(pool, taskID)
		if err != nil {
			return out, err
		}
		ghMode := cfg.Mode == MergeModeGH && cfg.Gh != nil
		merged := false
		if ghMode && info.PRURL != "" {
			if pr, perr := prFromPullURL(info.PRURL); perr == nil {
				merged = prAlreadyMerged(ctx, cfg.Gh, pr)
			}
		}
		if merged {
			// Accept the head (rematerialization skips a merged PR) and run
			// the merge arm, whose pickup state check completes the done flip.
			approved, err := ApproveRefWithOptions(ctx, pool, cfg, prov, teamID, taskID,
				fmt.Sprintf("resolve by %s: PR already merged — completing the done transition", actor),
				ApproveOptions{Action: ApproveAcceptHead, Actor: actor})
			if err != nil {
				if approved != nil {
					refreshApproveStatus(pool, taskID, approved)
				}
				return out, err
			}
			if approved == nil {
				return out, fmt.Errorf("pipeline: resolve %s: approve returned no outcome", taskID)
			}
			if approved.Accepted || approved.Status == "ready_to_merge" {
				if err := RunMergeOnApprove(ctx, pool, cfg, prov, teamID, taskID); err != nil {
					refreshApproveStatus(pool, taskID, approved)
					out.Status = approved.Status
					return out, err
				}
			}
			out.Status = approved.Status
			if fresh, ferr := db.GetTask(pool, taskID); ferr == nil {
				out.Status = fresh.Status
			}
			out.Merged = out.Status == "done"
			return out, nil
		}
		// Not merged: release the needs-human park through the same guarded
		// transition the operator Resolve action uses.
		if _, err := RequeueParkedClaim(ctx, pool, taskID, actor); err != nil {
			return out, err
		}
		out.Rearmed = true
		out.Status = "ready"
		return out, nil

	case "failed":
		changed, err := db.ReopenFailedTask(pool, taskID, actor, "operator resolve")
		if err != nil {
			return out, err
		}
		if changed {
			out.Reopened = true
			out.Status = "ready"
		}
		return out, nil

	case "ready_to_merge":
		if cfg.Mode != MergeModeGH || cfg.Gh == nil {
			return out, fmt.Errorf("pipeline: resolve %s: task is ready_to_merge; use approve (resolve only re-arms a parked task outside gh merge mode)", taskID)
		}
		if err := RunMergeOnApprove(ctx, pool, cfg, prov, teamID, taskID); err != nil {
			return out, err
		}
		if fresh, ferr := db.GetTask(pool, taskID); ferr == nil {
			out.Status = fresh.Status
		}
		out.Merged = out.Status == "done"
		return out, nil

	default:
		return out, fmt.Errorf("pipeline: resolve %s: task is %s; resolve applies to pending_approval, failed, or ready_to_merge", taskID, t.Status)
	}
}
