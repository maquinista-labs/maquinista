// ADR-0031 VG-1/VG-2: the dirty-tree veto at done (D1) and its
// silent-success bypass (D2). EvaluateDone is the shared D1/D2 semantics;
// this file resolves the task inputs, records the VG-2 shadow row, and
// exposes the typed refusal the done sinks turn into a refusal ack/nudge.
package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
	"github.com/maquinista-labs/maquinista/internal/verification"
)

// DoneRefusedError is the typed D1 refusal MarkDone returns when the task's
// tracked worktree carries uncommitted modifications. The caller (the guest
// completion handler, or a direct MarkDone caller) uses DirtyFiles to name
// the work in the refusal ack/nudge; no task transition lands.
type DoneRefusedError struct {
	Worktree   string
	DirtyFiles []string
}

func (e *DoneRefusedError) Error() string {
	return fmt.Sprintf("done refused: tracked modifications not committed in %s: %s",
		e.Worktree, strings.Join(e.DirtyFiles, ", "))
}

// DoneVerdictForTask resolves the D1/D2 inputs for a task and evaluates them.
// hasWorktree=false is the plain-task case (nothing to inspect). Errors from
// git are carried on the verdict (v.Err) and never become a refusal: the
// gate is sound by construction, so an unreadable tree must not reject done.
func DoneVerdictForTask(ctx context.Context, pool *pgxpool.Pool, taskID string) (verification.DoneVerdict, bool) {
	if pool == nil || taskID == "" {
		return verification.DoneVerdict{}, false
	}
	var worktree *string
	var claimedAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT worktree_path, claimed_at FROM tasks WHERE id = $1
	`, taskID).Scan(&worktree, &claimedAt); err != nil {
		log.Printf("verification: done gate %s: task read failed: %v", taskID, err)
		return verification.DoneVerdict{}, false
	}
	wt := strings.TrimSpace(deref(worktree))
	if wt == "" {
		return verification.DoneVerdict{}, false // plain task: no worktree to inspect
	}

	episode := time.Time{}
	if claimedAt != nil {
		episode = *claimedAt
	}
	// A fixer round is its own episode; dispatch's silent-success signal
	// uses the latest fix context, so the gate uses the same start whenever
	// it is newer than the claim.
	var fixAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT MAX(created_at) FROM task_context
		WHERE task_id = $1 AND kind = 'fix'
	`, taskID).Scan(&fixAt); err != nil {
		log.Printf("verification: done gate %s: fix episode read failed: %v", taskID, err)
	}
	if fixAt != nil && fixAt.After(episode) {
		episode = *fixAt
	}

	var prHead *string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'pr_head'
		ORDER BY created_at DESC, id DESC LIMIT 1
	`, taskID).Scan(&prHead); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("verification: done gate %s: PR head read failed: %v", taskID, err)
	}

	return verification.EvaluateDone(wt, episode, deref(prHead)), true
}

// doneGateForClaim evaluates D1 only when the done attempt targets the live
// claim. A replay/stale envelope whose claim already moved must keep the
// existing no-op semantics instead of being refused for a tree it no longer
// owns. Returns the live verdict so MarkDone can write the pass/bypass event
// after the guarded transition commits; a refusal has no transition, so its
// event is recorded here.
func doneGateForClaim(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) (*DoneRefusedError, *verification.DoneVerdict) {
	var claimedBy *string
	if err := pool.QueryRow(ctx, `
		SELECT claimed_by FROM tasks WHERE id = $1
	`, taskID).Scan(&claimedBy); err != nil {
		return nil, nil // unknown task: MarkDone's guarded UPDATE owns the no-op
	}
	claim := deref(claimedBy)
	if claim != agentID && claim != "@"+agentID {
		return nil, nil
	}
	v, ok := DoneVerdictForTask(ctx, pool, taskID)
	if !ok {
		return nil, nil
	}
	switch v.Verdict {
	case verification.DoneWouldRefuse:
		// A refusal is a live gate interaction but leaves no transition: write
		// its event here. Pass/bypass events wait for MarkDone's guarded UPDATE
		// so a lost claim race or rolled-back tx cannot record a phantom event.
		recordDoneGateEvent(ctx, pool, taskID, agentID, v)
		if _, err := pool.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, $2, 'done_refused', $3)
		`, taskID, agentID, fmt.Sprintf("done refused: tracked modifications not committed; dirty_files=[%s]", strings.Join(v.DirtyFiles, ";"))); err != nil {
			log.Printf("verification: done refusal context %s: %v", taskID, err)
		}
		return &DoneRefusedError{Worktree: v.Worktree, DirtyFiles: v.DirtyFiles}, nil
	default:
		return nil, &v
	}
}

// recordDoneGateEvent appends the VG-5 gate_event row for a live done-gate
// evaluation. Best-effort, like ShadowDoneCheck: instrumentation must never
// turn a clean done into a refusal, and a pass/bypass row is only written
// after the guarded done transition has committed.
func recordDoneGateEvent(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string, v verification.DoneVerdict) {
	ev := telemetry.Event{Gate: telemetry.GateDone, SHA: v.WorktreeHead}
	switch {
	case v.Err != "":
		ev.Outcome = telemetry.OutcomeError
		ev.Detail = v.Err
	case v.Verdict == verification.DoneWouldRefuse:
		ev.Outcome = telemetry.OutcomeRefuse
		ev.Detail = "dirty_files=" + strings.Join(v.DirtyFiles, ";")
	case v.Verdict == verification.DoneBypassed:
		ev.Outcome = telemetry.OutcomeBypass
		ev.Detail = v.Bypass
	default:
		ev.Outcome = telemetry.OutcomePass
	}
	if err := telemetry.Record(ctx, pool, taskID, agentID, ev); err != nil {
		log.Printf("verification: gate telemetry %s done/%s: %v", taskID, ev.Outcome, err)
	}
}

// SilentSuccessNote is the task_context verdict written when a dirty done
// attempt is accepted through the D2 bypass. The work is on the branch; the
// task still goes through the normal review route, but the ledger names why
// no dirty-tree refusal happened.
func SilentSuccessNote(v verification.DoneVerdict) string {
	reason := v.Bypass
	if reason == "" {
		reason = "branch already carries fresh work"
	}
	return fmt.Sprintf("silent_success: worktree dirty at done but the branch already carries fresh work (%s); done accepted, routed to review (no nudge, no refusal)", reason)
}

// ShadowDoneCheck evaluates D1/D2 for a done attempt and records the result.
// It is best-effort: a read/write failure must never affect the real done
// transition, so every error is logged and swallowed. VG-1 keeps recording
// the shadow row now that the gate is live, so the weekly precision review
// can compare hypothetical and enforced verdicts.
func ShadowDoneCheck(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) {
	if pool == nil || taskID == "" {
		return
	}
	v, ok := DoneVerdictForTask(ctx, pool, taskID)
	if !ok {
		return
	}
	row := map[string]any{
		"verdict":          v.Verdict,
		"worktree":         v.Worktree,
		"dirty_files":      v.DirtyFiles,
		"bypass":           v.Bypass,
		"episode_start":    v.EpisodeStart.Format(time.RFC3339),
		"worktree_head":    v.WorktreeHead,
		"recorded_pr_head": v.RecordedPRHead,
	}
	if v.Err != "" {
		row["error"] = v.Err
	}
	payload, _ := json.Marshal(row)
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'shadow_done', $3)
	`, taskID, agentID, string(payload)); err != nil {
		log.Printf("verification: shadow done %s: record failed: %v", taskID, err)
	}
	log.Printf("verification: shadow done task=%s agent=%s verdict=%s bypass=%s dirty=%d%s",
		taskID, agentID, v.Verdict, v.Bypass, len(v.DirtyFiles),
		dirtyList(v.DirtyFiles))
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

func dirtyList(files []string) string {
	if len(files) == 0 {
		return ""
	}
	return " files=" + strings.Join(files, ",")
}
