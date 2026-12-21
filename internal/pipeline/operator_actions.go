package pipeline

// One canonical operator quick-action registry (MAQ-445).
//
// The same verbs power both surfaces: the inline keyboard on an origin-thread
// task card (Telegram) and the task view's action buttons (dashboard). They
// are deliberately NOT two implementations — both call ExecuteOperatorAction,
// which re-reads the task before acting and journals the decision.
//
// Contract:
//   - stale cards are rejected. Identity is status + status_since: Telegram
//     callbacks carry a short episode token derived from status_since, and the
//     dashboard sends the status_since it rendered. A card from a previous
//     episode is ErrOperatorActionStale (no decision row, no quiet success),
//     never a second transition or a duplicate side effect.
//   - identical bursts collapse. The short burst probe always runs, and the
//     decision-log insert is guarded by (task_id, verb, status+status_since);
//     the first click wins, a double tap returns the recorded result. A later
//     task transition gets a new key, so the same verb on a NEW episode still
//     runs.
//   - buttons carry no parameters. snooze is fixed at 24h; verbs that need a
//     parameter (reject reason, reround note, force merge confirmation) fall
//     back to the thread / UI form. snooze is one-per-episode: the idempotency
//     key is tied to the task's status@status_since, so re-snoozing an unchanged
//     parked episode returns duplicate even after the 24h window expires; a new
//     transition starts a fresh episode that can be snoozed again. force_merge
//     is intentionally absent from the catalog: the UI may offer it behind a
//     confirm dialog only, and Telegram never renders it as a one-tap button.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
)

const (
	OperatorActionApprove      = "approve"
	OperatorActionResolve      = "resolve"
	OperatorActionInvestigate  = "investigate"
	OperatorActionSnooze       = "snooze"
	OperatorActionRepair       = "repair"
	OperatorActionLink         = "link"
	OperatorActionForceMerge   = "force_merge"
	OperatorSnoozeDuration     = 24 * time.Hour
	// operatorActionBurstWindow collapses sequential double taps even when the
	// first click already changed the status (so the key derived from the NEW
	// status would otherwise look like a fresh episode). The probe always runs;
	// episode-bound cards additionally reject stale status_since values before
	// this point.
	operatorActionBurstWindow  = 10 * time.Second
	operatorActionSourceButton = "card"
)

// ErrOperatorActionConfirm is returned when a confirm-only verb (force_merge)
// is called without an explicit confirmation. The UI renders a dialog; the
// API refuses the action instead of treating a stray tap as consent.
var ErrOperatorActionConfirm = errors.New("operator action requires explicit confirmation")

// ErrOperatorActionStale marks a button/card whose rendered episode no longer
// matches the task's current episode. It is a refusal (no decision row), not a
// silent no-op: a stale card must never execute against a newer episode that
// happens to share the same status.
var ErrOperatorActionStale = errors.New("stale action")

// OperatorActionDefinition is the wire/button shape shared by Telegram and
// the dashboard. Label is the human button text; Description is the hover /
// secondary line in the UI.
type OperatorActionDefinition struct {
	Verb        string `json:"verb"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Confirm     bool   `json:"confirm,omitempty"`
}

// OperatorActionCatalog is the fixed operator verb set. The order is the
// render order on both surfaces. force_merge is deliberately not here.
func OperatorActionCatalog() []OperatorActionDefinition {
	return []OperatorActionDefinition{
		{Verb: OperatorActionApprove, Label: "Approve", Description: "Accept the current head (pending approval → ready to merge)."},
		{Verb: OperatorActionResolve, Label: "Resolve", Description: "Re-arm the task / start a resolve session."},
		{Verb: OperatorActionInvestigate, Label: "Investigate", Description: "Ask the owner to investigate the parked task."},
		{Verb: OperatorActionSnooze, Label: "Snooze 24h", Description: "Hide this decision for 24 hours; task state is unchanged."},
		{Verb: OperatorActionRepair, Label: "Repair card", Description: "Repair/re-arm the parked task through the state machine."},
		{Verb: OperatorActionLink, Label: "Linear", Description: "Open the ticket (or PR) in the browser."},
	}
}

// OperatorActionsForStatus returns the verbs a human-actionable task card
// carries. Non-actionable states (created/claimed/review/done/...) carry no
// keyboard. All human-actionable states show the same fixed set; the executor
// re-checks applicability, so a verb that is meaningless for the observed
// state is a logged no-op rather than a hidden button.
func OperatorActionsForStatus(status string) []OperatorActionDefinition {
	switch status {
	case "pending_approval", "changes_requested", "failed":
		return OperatorActionCatalog()
	default:
		return nil
	}
}

func operatorActionDefinition(verb string) (OperatorActionDefinition, bool) {
	for _, d := range OperatorActionCatalog() {
		if d.Verb == verb {
			return d, true
		}
	}
	return OperatorActionDefinition{}, false
}

// OperatorActionRequest is one button/action execution.
type OperatorActionRequest struct {
	TaskID string
	Verb   string
	Actor  string
	Source string // telegram | dashboard | cli
	// Confirm is required only for confirm-only verbs (force_merge).
	Confirm bool
	// ExpectedStatus is the status the rendered card showed (the compact token
	// in Telegram callback data).
	ExpectedStatus string
	// ExpectedStatusSince is the exact transition timestamp the dashboard
	// rendered. Together with ExpectedStatus it binds the button to one episode.
	ExpectedStatusSince *time.Time
	// ExpectedEpisode is the short status_since token embedded in Telegram
	// callback data. Telegram cannot carry the full timestamp inside its
	// 64-byte callback limit.
	ExpectedEpisode string
}

// OperatorActionResult is the durable verb result. Result is one of
// executed / noop / duplicate / stale / error; Status is the state observed
// before acting (stale buttons therefore report where the task actually is).
type OperatorActionResult struct {
	TaskID    string `json:"task_id"`
	Verb      string `json:"verb"`
	Status    string `json:"status"`
	Result    string `json:"result"`
	Changed   bool   `json:"changed"`
	Duplicate bool   `json:"duplicate,omitempty"`
	Message   string `json:"message,omitempty"`
	URL       string `json:"url,omitempty"`
	Decision  int64  `json:"decision_id,omitempty"`
}

// OperatorActionDeps lets each process wire the same registry to the
// strongest available implementation without duplicating decision logic.
// Nil functions select the guarded DB defaults below. cmd_start supplies the
// gh/provider-backed approve + resolver spawn; the standalone gateway uses
// the defaults (still guarded state-machine transitions, never hand SQL from
// the caller).
type OperatorActionDeps struct {
	// Approve accepts the current head (and merges a ready_to_merge task
	// when the deployment is in gh mode).
	Approve func(ctx context.Context, taskID, actor string) (changed bool, status string, err error)
	// ForceApprove is the confirmed UI-only escape. It is never wired to a
	// Telegram button.
	ForceApprove func(ctx context.Context, taskID, actor string) (changed bool, status string, err error)
	// Resolve starts the resolve/merger session for a pending_approval task.
	Resolve func(ctx context.Context, taskID, actor string) error
	// Repair re-provisions/re-arms a pending_approval task.
	Repair func(ctx context.Context, taskID, actor string) (changed bool, err error)
	Now    func() time.Time
}

// ExecuteOperatorAction is THE entry point for both channels. It re-reads the
// task, claims the decision-log key, executes the guarded transition/action,
// and records actor + task + verb + result in one place.
func ExecuteOperatorAction(ctx context.Context, pool *pgxpool.Pool, deps OperatorActionDeps, req OperatorActionRequest) (OperatorActionResult, error) {
	verb := strings.ToLower(strings.TrimSpace(req.Verb))
	if verb == OperatorActionForceMerge {
		if !req.Confirm {
			return OperatorActionResult{TaskID: req.TaskID, Verb: verb, Result: "error", Message: ErrOperatorActionConfirm.Error()}, ErrOperatorActionConfirm
		}
	} else if _, ok := operatorActionDefinition(verb); !ok {
		return OperatorActionResult{TaskID: req.TaskID, Verb: verb, Result: "error"}, fmt.Errorf("unknown operator action %q", req.Verb)
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "operator"
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = operatorActionSourceButton
	}

	var (
		status      string
		statusSince time.Time
		ticketURL   string
		prURL       string
		snoozedTill *time.Time
	)
	err := pool.QueryRow(ctx, `
		SELECT status, status_since,
		       COALESCE(metadata->>'ticket_url', ''),
		       COALESCE(pr_url, ''),
		       operator_snoozed_until
		FROM   tasks
		WHERE  id = $1
	`, req.TaskID).Scan(&status, &statusSince, &ticketURL, &prURL, &snoozedTill)
	if errors.Is(err, pgx.ErrNoRows) {
		return OperatorActionResult{TaskID: req.TaskID, Verb: verb, Result: "error"}, fmt.Errorf("task %q not found", req.TaskID)
	}
	if err != nil {
		return OperatorActionResult{TaskID: req.TaskID, Verb: verb, Result: "error"}, fmt.Errorf("loading task %q: %w", req.TaskID, err)
	}

	currentEpisode := operatorActionEpisodeToken(statusSince)
	if req.ExpectedStatus != "" && req.ExpectedStatus != status {
		return staleOperatorAction(req.TaskID, verb, status,
			fmt.Sprintf("card showed %s but task is now %s@%s", req.ExpectedStatus, status, statusSince.UTC().Format(time.RFC3339Nano)))
	}
	// A card that names a status but carries no episode identity cannot be
	// trusted: it may be an old callback from a previous episode with the same
	// status. Reject it explicitly instead of letting it act on the new one.
	if req.ExpectedStatus != "" && req.ExpectedStatusSince == nil && req.ExpectedEpisode == "" {
		return staleOperatorAction(req.TaskID, verb, status,
			fmt.Sprintf("card showed %s without an episode token; task is now %s@%s", req.ExpectedStatus, status, statusSince.UTC().Format(time.RFC3339Nano)))
	}
	if req.ExpectedStatusSince != nil && !req.ExpectedStatusSince.Equal(statusSince) {
		return staleOperatorAction(req.TaskID, verb, status,
			fmt.Sprintf("card showed %s@%s but task is now %s@%s", req.ExpectedStatus,
				req.ExpectedStatusSince.UTC().Format(time.RFC3339Nano), status, statusSince.UTC().Format(time.RFC3339Nano)))
	}
	if req.ExpectedEpisode != "" && req.ExpectedEpisode != currentEpisode {
		return staleOperatorAction(req.TaskID, verb, status,
			fmt.Sprintf("card episode %s no longer matches %s", req.ExpectedEpisode, currentEpisode))
	}

	// The burst probe always runs, but for a card that names its episode it
	// only collapses a decision from that same episode. Without this bound a
	// fast pending_approval -> failed -> pending_approval cycle would let the
	// previous episode's recent row swallow the new episode's legitimate tap.
	// Episode-less callers keep the plain verb+window probe: they cannot tell
	// us which transition their tap belongs to, so proximity is the only
	// signal available for a double-tap.
	var burstSince *time.Time
	if req.ExpectedStatus != "" && (req.ExpectedStatusSince != nil || req.ExpectedEpisode != "") {
		burstSince = &statusSince
	}
	if recent, rerr := recentOperatorAction(ctx, pool, req.TaskID, verb, status, burstSince); rerr != nil {
		log.Printf("pipeline: operator action %s/%s: burst probe: %v", req.TaskID, verb, rerr)
	} else if recent != nil {
		recent.Result = "duplicate"
		return *recent, nil
	}

	key := status + "@" + statusSince.UTC().Format(time.RFC3339Nano)
	decisionID, duplicate, err := claimOperatorAction(ctx, pool, req.TaskID, verb, actor, source, key)
	if err != nil {
		return OperatorActionResult{TaskID: req.TaskID, Verb: verb, Status: status, Result: "error"}, err
	}
	if duplicate {
		prev, derr := duplicateOperatorActionResult(ctx, pool, req.TaskID, verb, status, key)
		if derr != nil {
			return prev, derr
		}
		// A failed execution must stay retryable: the first tap claimed the
		// burst guard but produced no side effect. Reset only the error row;
		// a live/completed decision still collapses.
		if prev.Result == "error" {
			tag, rerr := pool.Exec(ctx, `
				UPDATE task_operator_actions
				SET    result = 'running', actor = $2, source = $3, updated_at = NOW()
				WHERE  id = $1 AND result = 'error'
			`, prev.Decision, actor, source)
			if rerr != nil {
				return prev, fmt.Errorf("retry operator action: %w", rerr)
			}
			if tag.RowsAffected() == 1 {
				decisionID = prev.Decision
				duplicate = false
			}
		}
		if duplicate {
			prev.Result = "duplicate"
			return prev, nil
		}
	}

	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	res := OperatorActionResult{TaskID: req.TaskID, Verb: verb, Status: status, Result: "noop", Decision: decisionID}

	finish := func(changed bool, result, message string, actionErr error) (OperatorActionResult, error) {
		res.Changed = changed
		res.Result = result
		res.Message = message
		if actionErr != nil {
			res.Result = "error"
		}
		if err := finalizeOperatorAction(ctx, pool, decisionID, res.Result, message); err != nil {
			log.Printf("pipeline: operator action %s/%s: finalize decision: %v", req.TaskID, verb, err)
		}
		if result == "executed" || changed {
			note := fmt.Sprintf("operator action %s by %s (%s): %s", verb, actor, source, message)
			if err := db.AddObservation(pool, req.TaskID, actor, note); err != nil {
				log.Printf("pipeline: operator action %s/%s: observation: %v", req.TaskID, verb, err)
			}
		}
		return res, actionErr
	}

	switch verb {
	case OperatorActionApprove:
		if status != "pending_approval" && status != "ready_to_merge" {
			return finish(false, "noop", fmt.Sprintf("approve does not apply to a %s task", status), nil)
		}
		var changed bool
		var after string
		if deps.Approve != nil {
			changed, after, err = deps.Approve(ctx, req.TaskID, actor)
		} else {
			changed, after, err = defaultOperatorApprove(ctx, pool, req.TaskID, actor)
		}
		if err != nil {
			return finish(false, "error", "approve failed: "+err.Error(), err)
		}
		if !changed {
			return finish(false, "noop", fmt.Sprintf("approve was a no-op; task is %s", after), nil)
		}
		return finish(true, "executed", fmt.Sprintf("approved by %s; task is now %s", actor, after), nil)

	case OperatorActionResolve:
		switch status {
		case "pending_approval":
			if deps.Resolve != nil {
				if err := deps.Resolve(ctx, req.TaskID, actor); err != nil {
					return finish(false, "error", "resolve failed: "+err.Error(), err)
				}
				return finish(true, "executed", "resolve session requested by "+actor, nil)
			}
			out, err := RequeueParkedClaim(ctx, pool, req.TaskID, actor)
			if err != nil {
				return finish(false, "error", "resolve failed: "+err.Error(), err)
			}
			msg := "re-armed by " + actor
			if out.Provisioned {
				msg += " (worktree provisioned from repo:" + out.RepoSlug + ")"
			}
			return finish(true, "executed", msg, nil)
		case "failed":
			changed, err := db.ReopenFailedTask(pool, req.TaskID, actor, "operator resolve")
			if err != nil {
				return finish(false, "error", "resolve failed: "+err.Error(), err)
			}
			if !changed {
				return finish(false, "noop", "task left failed before resolve could apply", nil)
			}
			NotifyTaskf(ctx, pool, req.TaskID, "🔧 Resolve requested — %s: reopened failed→ready by %s.", TaskTitle(ctx, pool, req.TaskID), actor)
			return finish(true, "executed", "reopened failed task by "+actor, nil)
		default:
			return finish(false, "noop", fmt.Sprintf("resolve does not apply to a %s task", status), nil)
		}

	case OperatorActionInvestigate:
		if !operatorHumanActionable(status) {
			return finish(false, "noop", fmt.Sprintf("investigate does not apply to a %s task", status), nil)
		}
		if err := requestInvestigation(ctx, pool, req.TaskID, actor, key, status); err != nil {
			return finish(false, "error", "investigate failed: "+err.Error(), err)
		}
		return finish(false, "executed", "investigation requested by "+actor, nil)

	case OperatorActionSnooze:
		// One snooze per parked episode (key = status@status_since). A second
		// tap on the same episode is recorded as duplicate; only a new
		// transition starts a fresh episode that can be snoozed again.
		if !operatorHumanActionable(status) {
			return finish(false, "noop", fmt.Sprintf("snooze does not apply to a %s task", status), nil)
		}
		until := now().Add(OperatorSnoozeDuration)
		tag, err := pool.Exec(ctx, `
			UPDATE tasks
			SET    operator_snoozed_until = $2
			WHERE  id = $1 AND status = $3
		`, req.TaskID, until, status)
		if err != nil {
			return finish(false, "error", "snooze failed: "+err.Error(), err)
		}
		if tag.RowsAffected() == 0 {
			return finish(false, "noop", "task moved out of its state before snooze could apply", nil)
		}
		return finish(true, "executed", "snoozed for 24h (until "+until.UTC().Format(time.RFC3339)+")", nil)

	case OperatorActionRepair:
		switch status {
		case "pending_approval":
			if deps.Repair != nil {
				changed, err := deps.Repair(ctx, req.TaskID, actor)
				if err != nil {
					return finish(false, "error", "repair failed: "+err.Error(), err)
				}
				if !changed {
					return finish(false, "noop", "repair was a no-op", nil)
				}
				return finish(true, "executed", "card repaired by "+actor, nil)
			}
			out, err := RequeueParkedClaim(ctx, pool, req.TaskID, actor)
			if err != nil {
				return finish(false, "error", "repair failed: "+err.Error(), err)
			}
			msg := "card repaired/re-armed by " + actor
			if out.Provisioned {
				msg += " (worktree provisioned from repo:" + out.RepoSlug + ")"
			}
			return finish(true, "executed", msg, nil)
		case "failed":
			changed, err := db.ReopenFailedTask(pool, req.TaskID, actor, "operator card repair")
			if err != nil {
				return finish(false, "error", "repair failed: "+err.Error(), err)
			}
			if !changed {
				return finish(false, "noop", "task left failed before repair could apply", nil)
			}
			NotifyTaskf(ctx, pool, req.TaskID, "🩹 Card repaired — %s: failed→ready by %s.", TaskTitle(ctx, pool, req.TaskID), actor)
			return finish(true, "executed", "repaired failed task by "+actor, nil)
		default:
			return finish(false, "noop", fmt.Sprintf("repair does not apply to a %s task", status), nil)
		}

	case OperatorActionLink:
		url := ticketURL
		if url == "" {
			url = prURL
		}
		res.URL = url
		if url == "" {
			return finish(false, "noop", "task has no ticket or PR link", nil)
		}
		return finish(false, "executed", "link: "+url, nil)

	case OperatorActionForceMerge:
		if status != "changes_requested" && status != "ready_to_merge" && status != "pending_approval" {
			return finish(false, "noop", fmt.Sprintf("force merge does not apply to a %s task", status), nil)
		}
		var changed bool
		var after string
		if deps.ForceApprove != nil {
			changed, after, err = deps.ForceApprove(ctx, req.TaskID, actor)
		} else {
			changed, after, err = defaultOperatorForceApprove(ctx, pool, req.TaskID, actor)
		}
		if err != nil {
			return finish(false, "error", "force merge failed: "+err.Error(), err)
		}
		if !changed {
			return finish(false, "noop", fmt.Sprintf("force merge was a no-op; task is %s", after), nil)
		}
		return finish(true, "executed", fmt.Sprintf("force-merged by %s; task is now %s", actor, after), nil)
	}

	return res, nil
}

// staleOperatorAction is the one refusal path for a card whose status or
// episode no longer matches the live task. It runs before the decision claim,
// so a replay leaves no new row behind.
func staleOperatorAction(taskID, verb, status, detail string) (OperatorActionResult, error) {
	msg := "stale action: " + detail
	return OperatorActionResult{
		TaskID: taskID, Verb: verb, Status: status, Result: "stale", Message: msg,
	}, fmt.Errorf("%w: %s", ErrOperatorActionStale, detail)
}

// operatorActionEpisodeToken is a short (8 hex chars) fingerprint of the
// trigger-maintained status_since. It fits Telegram's 64-byte callback_data
// limit next to a UUID + verb, and it distinguishes two episodes that share a
// status (for example pending_approval → failed → pending_approval).
func operatorActionEpisodeToken(statusSince time.Time) string {
	sum := sha256.Sum256([]byte(statusSince.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:4])
}

// operatorStatusToken is the compact, callback-safe spelling of a status.
// Telegram caps callback_data at 64 bytes; a UUID plus a verb plus one of
// these tokens stays inside the cap.
func operatorStatusToken(status string) string {
	switch status {
	case "pending_approval":
		return "p"
	case "changes_requested":
		return "c"
	case "failed":
		return "f"
	default:
		return ""
	}
}

func operatorHumanActionable(status string) bool {
	switch status {
	case "pending_approval", "changes_requested", "failed":
		return true
	default:
		return false
	}
}

// recentOperatorAction is the short-burst guard. It deliberately ignores
// failed rows so a retry after an infrastructure error still runs. When
// since is non-nil the probe is episode-bound: only a decision created at or
// after that episode began can collapse the request.
func recentOperatorAction(ctx context.Context, pool *pgxpool.Pool, taskID, verb, status string, since *time.Time) (*OperatorActionResult, error) {
	var id int64
	var result, detail string
	episodeFilter := ""
	args := []any{taskID, verb, operatorActionBurstWindow.Milliseconds()}
	if since != nil {
		episodeFilter = "AND created_at >= $4"
		args = append(args, *since)
	}
	err := pool.QueryRow(ctx, `
		SELECT id, result, COALESCE(detail, '')
		FROM   task_operator_actions
		WHERE  task_id = $1 AND verb = $2 AND result <> 'error'
		  AND  created_at > NOW() - ($3::bigint * INTERVAL '1 millisecond')
		  `+episodeFilter+`
		ORDER  BY created_at DESC, id DESC
		LIMIT  1
	`, args...).Scan(&id, &result, &detail)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &OperatorActionResult{
		TaskID: taskID, Verb: verb, Status: status, Result: result,
		Duplicate: true, Message: detail, Decision: id,
	}, nil
}

// claimOperatorAction inserts the decision-log row. (task_id, verb, key) is
// the burst guard; the insert itself is the claim, so two concurrent taps
// cannot both execute.
func claimOperatorAction(ctx context.Context, pool *pgxpool.Pool, taskID, verb, actor, source, key string) (int64, bool, error) {
	var id int64
	err := pool.QueryRow(ctx, `
		INSERT INTO task_operator_actions (task_id, verb, actor, source, result, idempotency_key)
		VALUES ($1, $2, $3, $4, 'running', $5)
		ON CONFLICT (task_id, verb, idempotency_key) DO NOTHING
		RETURNING id
	`, taskID, verb, actor, source, key).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, false, fmt.Errorf("claim operator action: %w", err)
	}
	return 0, true, nil
}

func duplicateOperatorActionResult(ctx context.Context, pool *pgxpool.Pool, taskID, verb, status, key string) (OperatorActionResult, error) {
	var id int64
	var result, detail string
	err := pool.QueryRow(ctx, `
		SELECT id, result, COALESCE(detail, '')
		FROM   task_operator_actions
		WHERE  task_id = $1 AND verb = $2 AND idempotency_key = $3
	`, taskID, verb, key).Scan(&id, &result, &detail)
	if err != nil {
		return OperatorActionResult{TaskID: taskID, Verb: verb, Status: status, Result: "duplicate"}, fmt.Errorf("read duplicate operator action: %w", err)
	}
	return OperatorActionResult{
		TaskID: taskID, Verb: verb, Status: status,
		Result: result, Duplicate: true, Message: detail, Decision: id,
	}, nil
}

func finalizeOperatorAction(ctx context.Context, pool *pgxpool.Pool, id int64, result, detail string) error {
	_, err := pool.Exec(ctx, `
		UPDATE task_operator_actions
		SET    result = $2, detail = NULLIF($3, ''), updated_at = NOW()
		WHERE  id = $1
	`, id, result, detail)
	return err
}

// requestInvestigation asks the task's durable owner to investigate without
// changing task state. The inbox row rides the normal conveyor (sidecar,
// echo mirror, retries); the task observation is the audit copy. No owner ⇒
// the observation alone is the request (the operator can still resolve/
// repair the card explicitly).
func requestInvestigation(ctx context.Context, pool *pgxpool.Pool, taskID, actor, key, status string) error {
	var owner string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(owner_agent_id, '') FROM tasks WHERE id = $1
	`, taskID).Scan(&owner); err != nil || owner == "" {
		return nil
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents WHERE id = $1)`, owner).Scan(&exists); err != nil || !exists {
		return nil
	}
	content, err := json.Marshal(map[string]string{
		"type":    "text",
		"task_id": taskID,
		"text":    fmt.Sprintf("🔎 Operator requested an investigation of task %s (%s). Inspect the task/PR and report what is blocking it; do not merge.", taskID, status),
	})
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, _, err = mailbox.EnqueueInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:       owner,
		FromKind:      "system",
		FromID:        "operator",
		OriginChannel: "task",
		ExternalMsgID: "operator-investigate:" + taskID + ":" + key,
		Content:       content,
	})
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func defaultOperatorApprove(ctx context.Context, pool *pgxpool.Pool, taskID, actor string) (bool, string, error) {
	out, err := ApproveRefWithOptions(ctx, pool, MergeConfigFromEnv(), nil, "", taskID,
		fmt.Sprintf("operator quick action by %s", actor), ApproveOptions{
			Action: ApproveAcceptHead,
			Actor:  actor,
		})
	if err != nil {
		return false, "", err
	}
	changed := out.Accepted || out.Ran || out.Forced || out.Reround
	return changed, out.Status, nil
}

func defaultOperatorForceApprove(ctx context.Context, pool *pgxpool.Pool, taskID, actor string) (bool, string, error) {
	out, err := ApproveRefWithOptions(ctx, pool, MergeConfigFromEnv(), nil, "", taskID,
		fmt.Sprintf("operator confirmed force-merge by %s", actor), ApproveOptions{
			Action: ApproveAcceptHead,
			Actor:  actor,
			Force:  true,
		})
	if err != nil {
		return false, "", err
	}
	changed := out.Forced || out.Ran || out.Accepted
	return changed, out.Status, nil
}
