package gateway

// Decision endpoints (MAQ-433, ADR-0015 amendment).
//
// The Telegram card and the CLI already let a human decide a parked task;
// the gateway exposes the SAME transitions to the dashboard and external
// clients. This file is transport only: parse the request, enforce the
// decisions:write scope, call pipeline.ApplyDecision (which routes into the
// existing approve/reject/requeue arms) and audit the request. It never
// writes tasks.status itself.
//
// Canonical surface:
//
//	POST /decision
//	{"task_id":"<id|prefix>","verb":"approve|reject|resume|cancel",
//	 "reason":"optional", "decision":"head|reround" (approve only)}
//
// For clients that prefer path verbs, the same handler accepts
// POST /decisions, POST /decision/{verb}, and
// POST /tasks/{id}/{approve|reject|resume|cancel|decision}.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/gh"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// DecisionFunc is the seam over pipeline.ApplyDecision. Tests may substitute
// a fake; production uses the default wired in New.
type DecisionFunc func(ctx context.Context, taskRef string, opts pipeline.DecisionOptions) (*pipeline.DecisionOutcome, error)

// SetDecisionFunc overrides the decision backend (tests / embedding).
func (s *Server) SetDecisionFunc(fn DecisionFunc) { s.decide = fn }

// defaultDecision wires the gateway to the same env/provider/gh seam the CLI
// and the daemon use. The provider is optional: a missing ticket credential
// only degrades board sync, never the task transition itself.
func defaultDecision(pool *pgxpool.Pool) DecisionFunc {
	return func(ctx context.Context, taskRef string, opts pipeline.DecisionOptions) (*pipeline.DecisionOutcome, error) {
		tCfg := pipeline.FromEnv()
		prov, err := pipeline.NewProvider(tCfg.Provider, tCfg.APIKey, pool)
		if err != nil {
			prov = nil
		}
		mCfg := pipeline.MergeConfigFromEnv()
		mCfg.Gh = gh.New()
		return pipeline.ApplyDecision(ctx, pool, mCfg, prov, tCfg.TeamID, taskRef, opts)
	}
}

// decisionBody accepts the documented keys plus the aliases clients use in
// the wild (task/task_ref/ref, action, note). task_id + verb is canonical.
type decisionBody struct {
	TaskID   string `json:"task_id"`
	Task     string `json:"task"`
	TaskRef  string `json:"task_ref"`
	Ref      string `json:"ref"`
	ID       string `json:"id"`
	Verb     string `json:"verb"`
	Action   string `json:"action"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Motivo   string `json:"motivo"`
	Note     string `json:"note"`
	Force    bool   `json:"force"`
}

func (b decisionBody) taskRef() string {
	for _, v := range []string{b.TaskID, b.Task, b.TaskRef, b.Ref, b.ID} {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// routeDecision matches the decision surface. The caller has already
// authenticated; the scope check is per-route. Returns true when the path
// belongs to this surface (including malformed subpaths, which 404 here
// rather than falling through).
func (s *Server) routeDecision(w http.ResponseWriter, r *http.Request, client *Client, action string) bool {
	if r.Method != http.MethodPost {
		return false
	}
	path := r.URL.Path

	handle := func(pathVerb, pathTask string) {
		s.requireScope(w, r, client, action, ScopeDecisionsWrite, func(w http.ResponseWriter, r *http.Request, c *Client) error {
			return s.handleDecision(w, r, c, action, pathVerb, pathTask)
		})
	}

	switch {
	case path == "/decision", path == "/decisions":
		handle("", "")
		return true
	case strings.HasPrefix(path, "/decision/"):
		handle(pathID(path, "/decision/"), "")
		return true
	case strings.HasPrefix(path, "/decisions/"):
		handle(pathID(path, "/decisions/"), "")
		return true
	case strings.HasPrefix(path, "/tasks/"):
		rest := strings.TrimPrefix(path, "/tasks/")
		id, sub, ok := strings.Cut(rest, "/")
		if !ok || id == "" || sub == "" {
			return false
		}
		switch sub {
		case "decision", "approve", "reject", "resume", "cancel", "reround":
			pathVerb := sub
			if sub == "decision" {
				pathVerb = ""
			}
			handle(pathVerb, id)
			return true
		default:
			return false
		}
	default:
		// Bare verb aliases: POST /approve, /reject, /resume, /cancel.
		for _, verb := range []string{"approve", "reject", "resume", "cancel"} {
			if path == "/"+verb {
				handle(verb, "")
				return true
			}
		}
		return false
	}
}

// handleDecision parses one decision request, executes it through the shared
// pipeline arm and returns the fresh task state. Audit happens on every exit
// path — denials included.
func (s *Server) handleDecision(w http.ResponseWriter, r *http.Request, client *Client, action, pathVerb, pathTask string) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req decisionBody
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			s.audit(r, client, action, "bad_json", http.StatusBadRequest, nil)
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return nil
		}
	}

	taskRef := strings.TrimSpace(pathTask)
	if taskRef == "" {
		taskRef = req.taskRef()
	}
	verb := strings.TrimSpace(pathVerb)
	if verb == "" {
		verb = strings.TrimSpace(req.Verb)
	}
	if verb == "" {
		verb = strings.TrimSpace(req.Action)
	}
	decision := strings.TrimSpace(req.Decision)
	// Accept {"decision":"head|reround"} as a shorthand for approve, and
	// {"decision":"approve|reject|resume|cancel"} as a verb alias for
	// clients that name the endpoint's payload field after the endpoint.
	if verb == "" {
		if norm := strings.ToLower(decision); norm == "head" || norm == "reround" || norm == "another_round" {
			verb = pipeline.DecisionApprove
		} else if norm, nerr := pipeline.NormalizeDecisionVerb(decision); nerr == nil {
			verb = norm
		}
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = strings.TrimSpace(req.Motivo)
	}
	if reason == "" {
		reason = strings.TrimSpace(req.Note)
	}
	subject := map[string]any{"task_id": taskRef, "verb": verb}
	if taskRef == "" || verb == "" {
		s.audit(r, client, action, "missing_fields", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, `"task_id" and "verb" are required`)
		return nil
	}

	actor := s.verifiedIdentity(r)
	if actor == "" {
		actor = client.Name
	}
	decide := s.decide
	if decide == nil {
		decide = defaultDecision(s.pool)
	}
	out, err := decide(r.Context(), taskRef, pipeline.DecisionOptions{
		Verb:     verb,
		Decision: decision,
		Reason:   reason,
		Actor:    actor,
		Force:    req.Force,
	})
	if err != nil {
		status := http.StatusInternalServerError
		errText := "decision_error"
		switch {
		case errors.Is(err, pipeline.ErrUnknownDecisionVerb):
			status, errText = http.StatusBadRequest, "unknown_verb"
		case errors.Is(err, pipeline.ErrDecisionState):
			status, errText = http.StatusConflict, "invalid_state"
		case isTaskNotFound(err):
			status, errText = http.StatusNotFound, "unknown_task"
		}
		if out != nil {
			subject["task_id"] = out.TaskID
			subject["verb"] = out.Verb
		}
		s.audit(r, client, action, errText, status, subject)
		writeError(w, status, err.Error())
		return fmt.Errorf("decision %s %s: %w", verb, taskRef, err)
	}

	subject["task_id"] = out.TaskID
	subject["verb"] = out.Verb
	subject["previous_status"] = out.PreviousStatus
	// s.audit owns the `status` key for the HTTP status; the task's new
	// state travels as task_status so the audit row carries both facts.
	subject["task_status"] = out.Status
	subject["applied"] = out.Applied
	s.audit(r, client, action, "", http.StatusOK, subject)
	writeJSON(w, map[string]any{
		"task_id":         out.TaskID,
		"task":            out.TaskID,
		"verb":            out.Verb,
		"previous_status": out.PreviousStatus,
		"status":          out.Status,
		"state":           out.Status,
		"applied":         out.Applied,
		"action":          out.Action,
	})
	return nil
}

// isTaskNotFound keeps the handler from turning a bad task reference into a
// 500. db.ResolvePartialID returns plain errors; both its shapes are stable.
func isTaskNotFound(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no task found matching") ||
		strings.Contains(msg, "ambiguous prefix")
}
