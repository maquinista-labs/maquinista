package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// Jobs surface (scheduled_jobs + webhook_handlers). Thin CRUD/read wrappers
// over the same tables the dashboard used directly; the scheduler remains the
// only executor (run-now just moves next_run_at into the past).

type dashScheduledJob struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Kind              string  `json:"kind"`
	CronExpr          string  `json:"cron_expr"`
	Timezone          string  `json:"timezone"`
	AgentID           *string `json:"agent_id"`
	SoulTemplateID    *string `json:"soul_template_id"`
	SoulTemplateName  *string `json:"soul_template_name"`
	ContextMarkdown   string  `json:"context_markdown"`
	AgentCwd          string  `json:"agent_cwd"`
	Enabled           bool    `json:"enabled"`
	NextRunAt         string  `json:"next_run_at"`
	LastRunAt         any     `json:"last_run_at"`
	RunCount          int64   `json:"run_count"`
}

type dashWebhook struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Kind            string `json:"kind"`
	Path            string `json:"path"`
	AgentID         string `json:"agent_id"`
	Enabled         bool   `json:"enabled"`
	RateLimitPerMin int    `json:"rate_limit_per_min"`
}

func (s *Server) dashJobsList(ctx context.Context) (map[string]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT sj.id, sj.name, sj.cron_expr, sj.timezone,
		       sj.agent_id, sj.soul_template_id, st.name,
		       COALESCE(sj.context_markdown,''), COALESCE(sj.agent_cwd,''),
		       sj.enabled, sj.next_run_at, sj.last_run_at,
		       COUNT(je.id)::int
		FROM scheduled_jobs sj
		LEFT JOIN soul_templates st ON st.id = sj.soul_template_id
		LEFT JOIN job_executions je ON je.job_id = sj.id
		GROUP BY sj.id, st.name
		ORDER BY sj.enabled DESC, sj.next_run_at ASC`)
	if err != nil {
		return nil, err
	}
	scheduled := []dashScheduledJob{}
	for rows.Next() {
		var j dashScheduledJob
		var next time.Time
		var last *time.Time
		if err := rows.Scan(&j.ID, &j.Name, &j.CronExpr, &j.Timezone,
			&j.AgentID, &j.SoulTemplateID, &j.SoulTemplateName,
			&j.ContextMarkdown, &j.AgentCwd, &j.Enabled, &next, &last,
			&j.RunCount); err != nil {
			rows.Close()
			return nil, err
		}
		j.Kind = "scheduled"
		j.NextRunAt = iso(next)
		j.LastRunAt = isoPtr(last)
		scheduled = append(scheduled, j)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	wrows, err := s.pool.Query(ctx, `
		SELECT id, name, path, agent_id, enabled, rate_limit_per_min
		FROM webhook_handlers ORDER BY enabled DESC, name ASC`)
	if err != nil {
		return nil, err
	}
	defer wrows.Close()
	webhooks := []dashWebhook{}
	for wrows.Next() {
		var x dashWebhook
		if err := wrows.Scan(&x.ID, &x.Name, &x.Path, &x.AgentID, &x.Enabled,
			&x.RateLimitPerMin); err != nil {
			return nil, err
		}
		x.Kind = "webhook"
		webhooks = append(webhooks, x)
	}
	return map[string]any{"scheduled": scheduled, "webhooks": webhooks}, wrows.Err()
}

func (s *Server) handleDashJobsList(w http.ResponseWriter, r *http.Request, _ *Client) error {
	jobs, err := s.dashJobsList(r.Context())
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, jobs)
	return nil
}

func (s *Server) handleDashJobCreate(w http.ResponseWriter, r *http.Request, _ *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var b struct {
		Name           string  `json:"name"`
		CronExpr       string  `json:"cron_expr"`
		Timezone       string  `json:"timezone"`
		SoulTemplateID *string `json:"soul_template_id"`
		AgentID        *string `json:"agent_id"`
		Prompt         string  `json:"prompt"`
		ContextMarkdown string `json:"context_markdown"`
		AgentCwd       string  `json:"agent_cwd"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	if b.Name == "" {
		writeError(w, http.StatusBadRequest, "name required")
		return nil
	}
	if b.CronExpr == "" {
		writeError(w, http.StatusBadRequest, "cron_expr required")
		return nil
	}
	if (b.SoulTemplateID == nil || *b.SoulTemplateID == "") && (b.AgentID == nil || *b.AgentID == "") {
		writeError(w, http.StatusBadRequest, "soul_template_id or agent_id required")
		return nil
	}
	if b.Prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt required")
		return nil
	}
	if b.Timezone == "" {
		b.Timezone = "UTC"
	}
	var id string
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO scheduled_jobs
			(name, cron_expr, timezone, soul_template_id, agent_id,
			 prompt, context_markdown, agent_cwd, enabled, next_run_at)
		VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7,$8,true,NOW())
		RETURNING id`,
		b.Name, b.CronExpr, b.Timezone, b.SoulTemplateID, b.AgentID,
		jsonParam(map[string]string{"type": "text", "text": b.Prompt}),
		b.ContextMarkdown, b.AgentCwd).Scan(&id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSONStatus(w, http.StatusCreated, map[string]any{"id": id})
	return nil
}

func (s *Server) handleDashJobPatch(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var b map[string]json.RawMessage
	if err := json.Unmarshal(body, &b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	allowed := []string{"name", "cron_expr", "timezone", "soul_template_id", "agent_id", "prompt", "context_markdown", "agent_cwd", "enabled"}
	updates := []string{}
	values := []any{}
	for _, col := range allowed {
		raw, ok := b[col]
		if !ok {
			continue
		}
		var val any
		if col == "prompt" {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				writeError(w, http.StatusBadRequest, "invalid prompt")
				return nil
			}
			val = jsonParam(map[string]string{"type": "text", "text": text})
		} else if err := json.Unmarshal(raw, &val); err != nil {
			writeError(w, http.StatusBadRequest, "invalid "+col)
			return nil
		}
		values = append(values, val)
		expr := fmt.Sprintf("%s = $%d", col, len(values))
		if col == "prompt" {
			expr += "::jsonb"
		}
		updates = append(updates, expr)
	}
	if len(updates) == 0 {
		writeError(w, http.StatusBadRequest, "no fields to update")
		return nil
	}
	values = append(values, id)
	tag, err := s.pool.Exec(r.Context(),
		fmt.Sprintf("UPDATE scheduled_jobs SET %s WHERE id = $%d", joinStrings(updates, ", "), len(values)), values...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "not found")
		return nil
	}
	writeJSON(w, map[string]any{"ok": true})
	return nil
}

func joinStrings(parts []string, sep string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += sep
		}
		out += p
	}
	return out
}

func (s *Server) handleDashJobDelete(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	tag, err := s.pool.Exec(r.Context(), `DELETE FROM scheduled_jobs WHERE id = $1`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "not found")
		return nil
	}
	writeJSON(w, map[string]any{"ok": true})
	return nil
}

func (s *Server) handleDashJobToggle(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "enabled (boolean) required")
		return nil
	}
	tag, err := s.pool.Exec(r.Context(), `UPDATE scheduled_jobs SET enabled = $2 WHERE id = $1`, id, *req.Enabled)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "not found")
		return nil
	}
	writeJSON(w, map[string]any{"ok": true, "enabled": *req.Enabled})
	return nil
}

func (s *Server) handleDashJobRun(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	tag, err := s.pool.Exec(r.Context(), `
		UPDATE scheduled_jobs SET next_run_at = NOW() - INTERVAL '1 second'
		WHERE id = $1`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusNotFound, "not found")
		return nil
	}
	writeJSON(w, map[string]any{"ok": true, "queued": true})
	return nil
}

func (s *Server) handleDashJobExecutions(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	rows, err := s.pool.Query(r.Context(), `
		SELECT je.id, je.agent_id, je.started_at, je.ended_at,
		       a.status, a.tmux_window
		FROM job_executions je
		LEFT JOIN agents a ON a.id = je.agent_id
		WHERE je.job_id = $1
		ORDER BY je.started_at DESC LIMIT 25`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var eid string
		var agentID, agentStatus, tmuxWindow *string
		var started time.Time
		var ended *time.Time
		if err := rows.Scan(&eid, &agentID, &started, &ended, &agentStatus, &tmuxWindow); err != nil {
			if err == pgx.ErrNoRows {
				break
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		out = append(out, map[string]any{
			"id": eid, "agent_id": agentID, "started_at": iso(started),
			"ended_at": isoPtr(ended), "agent_status": agentStatus,
			"tmux_window": tmuxWindow,
		})
	}
	writeJSON(w, out)
	return rows.Err()
}
