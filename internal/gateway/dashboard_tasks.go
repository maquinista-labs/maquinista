package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// Task view + operator quick actions (MAQ-445, ADR-0027 follow-up).
//
// Reads and acts go through the same pipeline registry as the Telegram
// keyboard. The gateway is still thin: auth/scope/audit here, every decision
// in pipeline.ExecuteOperatorAction (fresh task read + idempotency guard).

type dashTaskDecision struct {
	ID        int64  `json:"id"`
	Verb      string `json:"verb"`
	Actor     string `json:"actor"`
	Source    string `json:"source"`
	Result    string `json:"result"`
	Detail    string `json:"detail,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (s *Server) handleDashTaskGet(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	ctx := r.Context()
	var (
		taskID, title, body, status string
		priority                    int
		projectID, claimedBy         *string
		ownerAgentID                *string
		originChannel               *string
		originChatID                *int64
		originThreadID              *string
		ticketURL, prURL            *string
		createdAt, statusSince      time.Time
		snoozedUntil                *time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT id, title, body, status, priority, project_id, claimed_by,
		       owner_agent_id, origin_channel, origin_chat_id, origin_thread_id,
		       metadata->>'ticket_url', pr_url, created_at, status_since,
		       operator_snoozed_until
		FROM   tasks WHERE id = $1
	`, id).Scan(&taskID, &title, &body, &status, &priority, &projectID, &claimedBy,
		&ownerAgentID, &originChannel, &originChatID, &originThreadID,
		&ticketURL, &prURL, &createdAt, &statusSince, &snoozedUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "task not found", "id": id})
		return nil
	}
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}

	// Snooze is a deferral. An expired timestamp must read exactly like an
	// unsnoozed task: the badge goes away and the decision verbs come back,
	// both driven by the same future-only predicate.
	snoozed := snoozedUntil != nil && snoozedUntil.After(time.Now())

	task := map[string]any{
		"id": taskID, "title": title, "body": body, "status": status,
		"priority": priority, "project_id": projectID, "claimed_by": claimedBy,
		"owner_agent_id": ownerAgentID, "origin_channel": originChannel,
		"origin_chat_id": originChatID, "origin_thread_id": originThreadID,
		"ticket_url": ticketURL, "pr_url": prURL,
		"created_at": iso(createdAt), "status_since": iso(statusSince),
	}
	if snoozed {
		task["snoozed_until"] = iso(*snoozedUntil)
	} else {
		task["snoozed_until"] = nil
	}

	link := ""
	if ticketURL != nil {
		link = *ticketURL
	}
	if link == "" && prURL != nil {
		link = *prURL
	}
	actions := []map[string]any{}
	// While the deferral is active the decision verbs stay hidden; the task
	// itself remains readable. The operator queue and origin projector apply
	// the same filter.
	if !snoozed {
		for _, d := range pipeline.OperatorActionsForStatus(status) {
			item := map[string]any{
				"verb": d.Verb, "label": d.Label, "description": d.Description,
			}
			if d.Verb == pipeline.OperatorActionLink {
				if link == "" {
					continue
				}
				item["url"] = link
			}
			actions = append(actions, item)
		}
		// Force merge is the one explicit-confirm action: offered by this UI
		// only, never by the Telegram keyboard (MAQ-445 constraint). A
		// pending_approval force only accepts the head (it cannot merge until
		// the task reaches ready_to_merge), so do not offer a merge-labelled
		// button for that state. changes_requested really lifts + merges.
		switch status {
		case "changes_requested", "ready_to_merge":
			actions = append(actions, map[string]any{
				"verb": pipeline.OperatorActionForceMerge, "label": "Force merge…",
				"description": "Lift changes_requested / merge the current head. Requires confirmation.",
				"confirm":     true,
			})
		}
	}

	decisions := []dashTaskDecision{}
	rows, err := s.pool.Query(ctx, `
		SELECT id, verb, actor, source, result, COALESCE(detail, ''), created_at
		FROM   task_operator_actions
		WHERE  task_id = $1
		ORDER  BY created_at DESC, id DESC
		LIMIT  25
	`, id)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d dashTaskDecision
		var at time.Time
		if err := rows.Scan(&d.ID, &d.Verb, &d.Actor, &d.Source, &d.Result, &d.Detail, &at); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		d.CreatedAt = iso(at)
		decisions = append(decisions, d)
	}
	if err := rows.Err(); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}

	writeNoStore(w, http.StatusOK, map[string]any{
		"task": task, "actions": actions, "decisions": decisions,
	})
	return nil
}

func (s *Server) handleDashTaskActionsGet(w http.ResponseWriter, r *http.Request, c *Client, id string) error {
	return s.handleDashTaskGet(w, r, c, id)
}

func (s *Server) handleDashTaskActionPost(w http.ResponseWriter, r *http.Request, client *Client, id, pathVerb string) error {
	var req struct {
		Verb                string `json:"verb"`
		Actor               string `json:"actor"`
		Confirm             bool   `json:"confirm"`
		ExpectedStatus      string `json:"expected_status"`
		ExpectedStatusSince string `json:"expected_status_since"`
	}
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeNoStore(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return nil
		}
	}
	verb := pathVerb
	if verb == "" {
		verb = req.Verb
	}
	if verb == "" {
		writeNoStore(w, http.StatusBadRequest, map[string]string{"error": `"verb" is required`})
		return nil
	}
	actor := s.verifiedIdentity(r)
	if actor == "" {
		actor = strings.TrimSpace(req.Actor)
	}
	if actor == "" {
		actor = client.Name
	}

	var expectedStatusSince *time.Time
	if raw := strings.TrimSpace(req.ExpectedStatusSince); raw != "" {
		since, parseErr := time.Parse(time.RFC3339Nano, raw)
		if parseErr != nil {
			writeNoStore(w, http.StatusBadRequest, map[string]string{"error": "invalid expected_status_since"})
			return nil
		}
		expectedStatusSince = &since
	}

	res, err := pipeline.ExecuteOperatorAction(r.Context(), s.pool, s.cfg.OperatorActions, pipeline.OperatorActionRequest{
		TaskID:              id,
		Verb:                verb,
		Actor:               actor,
		Source:              "dashboard",
		Confirm:             req.Confirm,
		ExpectedStatus:      req.ExpectedStatus,
		ExpectedStatusSince: expectedStatusSince,
	})
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, pipeline.ErrOperatorActionConfirm), errors.Is(err, pipeline.ErrOperatorActionStale):
			status = http.StatusConflict
		case strings.Contains(err.Error(), "not found"):
			status = http.StatusNotFound
		}
		writeNoStore(w, status, map[string]any{"error": err.Error(), "result": res})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"result": res})
	return nil
}
