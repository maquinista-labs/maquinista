package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/maquinista-labs/maquinista/internal/tmux"
)

// ── shared query helpers ─────────────────────────────────────────────

func iso(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func jsonParam(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func isoPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return iso(*t)
}

func dashExcerpt(content []byte, max int) any {
	if content == nil {
		return nil
	}
	var v any
	_ = json.Unmarshal(content, &v)
	var out string
	switch x := v.(type) {
	case string:
		out = x
	case map[string]any:
		for _, k := range []string{"text", "body", "message", "summary"} {
			if s, ok := x[k].(string); ok && s != "" {
				out = s
				break
			}
		}
		if out == "" {
			b, _ := json.Marshal(x)
			out = string(b)
		}
	default:
		b, _ := json.Marshal(v)
		out = string(b)
	}
	if max > 0 {
		out = dashTruncate(out, max)
	}
	return out
}

// dashTruncate matches the former dashboard's excerptFromContent: keep at
// most max display units and end in an ellipsis when shortened.
func dashTruncate(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

type dashAgent struct {
	ID                string  `json:"id"`
	Handle            *string `json:"handle"`
	Runner            string  `json:"runner"`
	Model             *string `json:"model"`
	Role              string  `json:"role"`
	Status            string  `json:"status"`
	StopRequested     bool    `json:"stop_requested"`
	TmuxWindow        *string `json:"tmux_window"`
	StartedAt         string  `json:"started_at"`
	LastSeen          *string `json:"last_seen"`
	LastOutboxExcerpt any     `json:"last_outbox_excerpt"`
	LastOutboxAt      any     `json:"last_outbox_at"`
	UnreadInboxCount  int64   `json:"unread_inbox_count"`
	Persona           *string `json:"persona"`
	VM                any     `json:"vm"`
}

func (s *Server) dashListAgents(ctx context.Context) ([]dashAgent, error) {
	rows, err := s.pool.Query(ctx, `
		WITH latest_outbox AS (
			SELECT DISTINCT ON (agent_id) agent_id, content, created_at
			FROM agent_outbox ORDER BY agent_id, created_at DESC
		),
		inbox_counts AS (
			SELECT agent_id, COUNT(*)::int AS unread_count
			FROM agent_inbox WHERE status IN ('pending','processing')
			GROUP BY agent_id
		)
		SELECT a.id, a.handle, a.runner_type, a.model, a.role, a.status,
		       a.stop_requested, a.tmux_window, a.started_at, a.last_seen,
		       lo.content, lo.created_at,
		       COALESCE(ic.unread_count, 0), st.persona
		FROM agents a
		LEFT JOIN agent_settings st ON st.agent_id = a.id
		LEFT JOIN latest_outbox lo ON lo.agent_id = a.id
		LEFT JOIN inbox_counts ic ON ic.agent_id = a.id
		WHERE a.status <> 'archived' OR a.status IS NULL
		ORDER BY a.last_seen DESC NULLS LAST, a.started_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashAgent{}
	for rows.Next() {
		var a dashAgent
		var started time.Time
		var lastSeen, lastOutboxAt *time.Time
		var content []byte
		if err := rows.Scan(&a.ID, &a.Handle, &a.Runner, &a.Model, &a.Role,
			&a.Status, &a.StopRequested, &a.TmuxWindow, &started, &lastSeen,
			&content, &lastOutboxAt, &a.UnreadInboxCount, &a.Persona); err != nil {
			return nil, err
		}
		a.StartedAt = iso(started)
		if lastSeen != nil {
			v := iso(*lastSeen)
			a.LastSeen = &v
		}
		a.LastOutboxExcerpt = dashExcerpt(content, 120)
		a.LastOutboxAt = isoPtr(lastOutboxAt)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) dashGetAgent(ctx context.Context, id string) (*dashAgent, error) {
	all, err := s.dashListAgents(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].ID == id {
			a := all[i]
			return &a, nil
		}
	}
	return nil, nil
}

func (s *Server) handleDashAgentsList(w http.ResponseWriter, r *http.Request, _ *Client) error {
	agents, err := s.dashListAgents(r.Context())
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if err := s.dashAttachVM(r.Context(), agents); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"agents": agents})
	return nil
}

func (s *Server) handleDashAgentGet(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	a, err := s.dashGetAgent(r.Context(), id)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if a == nil {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "agent not found", "id": id})
		return nil
	}
	one := []dashAgent{*a}
	if err := s.dashAttachVM(r.Context(), one); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"agent": one[0]})
	return nil
}

// ── inbox / outbox / timeline ────────────────────────────────────────

type dashInboxRow struct {
	ID            string  `json:"id"`
	AgentID       string  `json:"agent_id"`
	FromKind      string  `json:"from_kind"`
	FromID        *string `json:"from_id"`
	Status        string  `json:"status"`
	OriginChannel *string `json:"origin_channel"`
	OriginUserID  *string `json:"origin_user_id"`
	Excerpt       any     `json:"excerpt"`
	EnqueuedAt    string  `json:"enqueued_at"`
}

type dashOutboxRow struct {
	ID        string  `json:"id"`
	AgentID   string  `json:"agent_id"`
	InReplyTo *string `json:"in_reply_to"`
	Status    string  `json:"status"`
	Excerpt   any     `json:"excerpt"`
	CreatedAt string  `json:"created_at"`
}

func (s *Server) dashListInbox(ctx context.Context, agentID string, limit int, before string) ([]dashInboxRow, error) {
	args := []any{agentID}
	where := "agent_id = $1"
	if before != "" {
		args = append(args, before)
		where += fmt.Sprintf(" AND enqueued_at < $%d", len(args))
	}
	args = append(args, limit)
	q := fmt.Sprintf(`
		SELECT id, agent_id, from_kind, from_id, status, origin_channel,
		       origin_user_id, content, enqueued_at
		FROM agent_inbox WHERE %s
		ORDER BY enqueued_at DESC LIMIT $%d`, where, len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashInboxRow{}
	for rows.Next() {
		var x dashInboxRow
		var content []byte
		var at time.Time
		if err := rows.Scan(&x.ID, &x.AgentID, &x.FromKind, &x.FromID, &x.Status,
			&x.OriginChannel, &x.OriginUserID, &content, &at); err != nil {
			return nil, err
		}
		x.Excerpt = dashExcerpt(content, 120)
		x.EnqueuedAt = iso(at)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Server) handleDashAgentInboxList(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	rows, err := s.dashListInbox(r.Context(), id, limit, r.URL.Query().Get("before"))
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	var next any
	if len(rows) == limit {
		next = rows[len(rows)-1].EnqueuedAt
	}
	writeNoStore(w, http.StatusOK, map[string]any{"rows": rows, "nextCursor": next})
	return nil
}

func (s *Server) dashListOutbox(ctx context.Context, agentID string, limit int, before string) ([]dashOutboxRow, error) {
	args := []any{agentID}
	where := "agent_id = $1"
	if before != "" {
		args = append(args, before)
		where += fmt.Sprintf(" AND created_at < $%d", len(args))
	}
	args = append(args, limit)
	q := fmt.Sprintf(`
		SELECT id, agent_id, in_reply_to, status, content, created_at
		FROM agent_outbox WHERE %s
		ORDER BY created_at DESC LIMIT $%d`, where, len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashOutboxRow{}
	for rows.Next() {
		var x dashOutboxRow
		var content []byte
		var at time.Time
		if err := rows.Scan(&x.ID, &x.AgentID, &x.InReplyTo, &x.Status, &content, &at); err != nil {
			return nil, err
		}
		x.Excerpt = dashExcerpt(content, 120)
		x.CreatedAt = iso(at)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Server) handleDashAgentOutboxList(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	rows, err := s.dashListOutbox(r.Context(), id, limit, r.URL.Query().Get("before"))
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	var next any
	if len(rows) == limit {
		next = rows[len(rows)-1].CreatedAt
	}
	writeNoStore(w, http.StatusOK, map[string]any{"rows": rows, "nextCursor": next})
	return nil
}

type dashConversationItem struct {
	Kind          string  `json:"kind"`
	ID            string  `json:"id"`
	// MessageID is the logical message behind a fan-out. Channel posts write
	// one inbox row per member agent, all sharing external_msg_id
	// "channel:<message>:<agent>"; the timeline strips the agent suffix and
	// collapses those rows so one operator post renders once.
	MessageID     string  `json:"message_id,omitempty"`
	AgentID       string  `json:"agent_id"`
	AgentHandle   *string `json:"agent_handle,omitempty"`
	AgentRole     *string `json:"agent_role,omitempty"`
	FromKind      *string `json:"from_kind,omitempty"`
	FromID        *string `json:"from_id,omitempty"`
	OriginChannel *string `json:"origin_channel,omitempty"`
	Status        string  `json:"status,omitempty"`
	Excerpt       any     `json:"excerpt"`
	At            string  `json:"at"`
}

func (s *Server) conversationItems(ctx context.Context, conversationID any, limit int) ([]dashConversationItem, error) {
	rows, err := s.pool.Query(ctx, `
		(
			SELECT 'inbox' AS kind, i.id, i.agent_id, a.handle AS agent_handle,
			       a.role AS agent_role, i.from_kind, i.from_id, i.origin_channel,
			       i.status, i.content, i.enqueued_at AS at
			FROM agent_inbox i LEFT JOIN agents a ON a.id = i.agent_id
			WHERE i.conversation_id = $1
		)
		UNION ALL
		(
			SELECT 'outbox', o.id, o.agent_id, a.handle, a.role,
			       NULL::text, NULL::text, NULL::text, o.status, o.content, o.created_at
			FROM agent_outbox o LEFT JOIN agents a ON a.id = o.agent_id
			WHERE o.conversation_id = $1
		)
		ORDER BY at ASC LIMIT $2`, conversationID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashConversationItem{}
	for rows.Next() {
		var x dashConversationItem
		var content []byte
		var at time.Time
		if err := rows.Scan(&x.Kind, &x.ID, &x.AgentID, &x.AgentHandle, &x.AgentRole,
			&x.FromKind, &x.FromID, &x.OriginChannel, &x.Status, &content, &at); err != nil {
			return nil, err
		}
		x.Excerpt = dashExcerpt(content, 20000)
		x.At = iso(at)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Server) dashAgentTimeline(ctx context.Context, agentID string, limit int) ([]dashConversationItem, error) {
	rows, err := s.pool.Query(ctx, `
		(
			SELECT 'inbox' AS kind, i.id, i.agent_id, a.handle AS agent_handle,
			       a.role AS agent_role, i.from_kind, i.from_id, i.origin_channel,
			       i.status, i.content, i.enqueued_at AS at
			FROM agent_inbox i LEFT JOIN agents a ON a.id = i.agent_id
			WHERE i.agent_id = $1
			ORDER BY i.enqueued_at DESC LIMIT $2
		)
		UNION ALL
		(
			SELECT 'outbox', o.id, o.agent_id, a.handle, a.role,
			       NULL::text, NULL::text, NULL::text, o.status, o.content, o.created_at
			FROM agent_outbox o LEFT JOIN agents a ON a.id = o.agent_id
			WHERE o.agent_id = $1
			ORDER BY o.created_at DESC LIMIT $2
		)
		ORDER BY at ASC`, agentID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashConversationItem{}
	for rows.Next() {
		var x dashConversationItem
		var content []byte
		var at time.Time
		if err := rows.Scan(&x.Kind, &x.ID, &x.AgentID, &x.AgentHandle, &x.AgentRole,
			&x.FromKind, &x.FromID, &x.OriginChannel, &x.Status, &content, &at); err != nil {
			return nil, err
		}
		x.Excerpt = dashExcerpt(content, 20000)
		x.At = iso(at)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Server) handleDashAgentTimeline(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	items, err := s.dashAgentTimeline(r.Context(), id, 100)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

// ── composer + control actions ───────────────────────────────────────

func (s *Server) handleDashAgentInboxPost(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	var text string
	var operator *string
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		body, ok := s.readBody(w, r)
		if !ok {
			return nil
		}
		var req struct {
			Text     string  `json:"text"`
			Operator *string `json:"operator"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "bad body")
			return nil
		}
		text, operator = req.Text, req.Operator
	} else {
		_ = r.ParseForm()
		text = r.FormValue("text")
		if op := r.FormValue("operator"); op != "" {
			operator = &op
		}
	}
	if strings.TrimSpace(text) == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return nil
	}
	var rowID string
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO agent_inbox
			(agent_id, from_kind, origin_channel, origin_user_id, content, status)
		VALUES ($1, 'user', 'dashboard', $2, $3, 'pending')
		RETURNING id`,
		id, operator, jsonParam(map[string]string{"text": strings.TrimSpace(text)})).Scan(&rowID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSONStatus(w, http.StatusCreated, map[string]any{"id": rowID})
	return nil
}

func (s *Server) handleDashAgentInterrupt(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	var operator *string
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		body, ok := s.readBody(w, r)
		if !ok {
			return nil
		}
		var req struct {
			Operator *string `json:"operator"`
		}
		_ = json.Unmarshal(body, &req)
		operator = req.Operator
	}
	var rowID string
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO agent_inbox
			(agent_id, from_kind, origin_channel, origin_user_id, content, status)
		VALUES ($1, 'system', 'dashboard', $2, $3, 'pending')
		RETURNING id`, id, operator, jsonParam(map[string]string{"control": "interrupt"})).Scan(&rowID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSONStatus(w, http.StatusCreated, map[string]any{"id": rowID})
	return nil
}

func (s *Server) handleDashAgentKill(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	tag, err := s.pool.Exec(r.Context(), `UPDATE agents SET stop_requested = TRUE WHERE id = $1`, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "agent not found", "id": id})
		return nil
	}
	writeJSON(w, map[string]any{"ok": true})
	return nil
}

func (s *Server) dashRespawn(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE agents
		SET tmux_window = '', stop_requested = FALSE, session_id = ''
		WHERE id = $1`, id)
	return tag.RowsAffected() > 0, err
}

func (s *Server) handleDashAgentRespawn(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	ok, err := s.dashRespawn(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if !ok {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "agent not found", "id": id})
		return nil
	}
	writeJSON(w, map[string]any{"ok": true})
	return nil
}

var dashHandleRE = regexp.MustCompile(`^[a-z0-9_-]{2,32}$`)

func dashValidHandle(h string) bool {
	return dashHandleRE.MatchString(h) && !strings.HasPrefix(h, "t-")
}

func (s *Server) handleDashAgentRename(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		Handle *string `json:"handle"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json")
		return nil
	}
	var handle *string
	if req.Handle != nil {
		trimmed := strings.TrimSpace(*req.Handle)
		if trimmed != "" {
			if !dashValidHandle(trimmed) {
				writeJSONStatus(w, http.StatusBadRequest, map[string]any{
					"error": "invalid_handle", "handle": trimmed,
				})
				return nil
			}
			handle = &trimmed
		}
	}
	tag, err := s.pool.Exec(r.Context(), `UPDATE agents SET handle = $2 WHERE id = $1`, id, handle)
	if err != nil {
		// Postgres unique violation.
		if strings.Contains(err.Error(), "23505") || strings.Contains(err.Error(), "duplicate key") {
			writeJSONStatus(w, http.StatusConflict, map[string]any{
				"error": "handle_taken", "handle": handle,
			})
			return nil
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if tag.RowsAffected() == 0 {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"error": "not_found", "id": id})
		return nil
	}
	writeJSON(w, map[string]any{"id": id, "handle": handle})
	return nil
}

func (s *Server) handleDashAgentArchive(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	var got string
	err := s.pool.QueryRow(r.Context(), `
		UPDATE agents SET status = 'archived', stop_requested = TRUE, last_seen = NOW()
		WHERE id = $1 AND role = 'user' AND task_id IS NULL
		RETURNING id`, id).Scan(&got)
	if err == pgx.ErrNoRows {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{
			"error": "agent not found or not a persistent user agent", "id": id,
		})
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSON(w, map[string]any{"ok": true, "id": got})
	return nil
}

func (s *Server) handleDashAgentDelete(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	// Kill the tmux pane before dropping the row: reconcile only sees rows, so
	// a deleted agent would otherwise leave its runner alive as an orphan.
	// This mirrors the former Next.js handler (and the UI's "Kill" contract:
	// terminate the pane, then remove the agent permanently).
	var session, window string
	err := s.pool.QueryRow(r.Context(), `
		SELECT tmux_session, COALESCE(tmux_window, '')
		FROM agents WHERE id = $1 AND role = 'user' AND task_id IS NULL`, id).
		Scan(&session, &window)
	if err == pgx.ErrNoRows {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{
			"error": "agent not found or not a persistent user agent", "id": id,
		})
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if session != "" && window != "" {
		if err := tmux.KillWindow(session, window); err != nil {
			log.Printf("gateway: delete agent %s: kill tmux %s:%s: %v", id, session, window, err)
		}
	}

	var got string
	err = s.pool.QueryRow(r.Context(), `
		DELETE FROM agents WHERE id = $1 AND role = 'user' AND task_id IS NULL
		RETURNING id`, id).Scan(&got)
	if err == pgx.ErrNoRows {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{
			"error": "agent not found or not a persistent user agent", "id": id,
		})
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSON(w, map[string]any{"ok": true, "id": got})
	return nil
}

// ── spawn / catalogue ────────────────────────────────────────────────

type dashRunnerChoice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type dashModelChoice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var dashRunners = []dashRunnerChoice{
	{ID: "claude", Label: "Claude (Anthropic)"},
	{ID: "openclaude", Label: "Openclaude (z.ai / Minimax)"},
	{ID: "opencode", Label: "OpenCode"},
}

var dashModels = map[string][]dashModelChoice{
	"claude":     {{ID: "claude-opus-4-7", Label: "Opus 4.7 (default)"}, {ID: "claude-sonnet-4-6", Label: "Sonnet 4.6"}},
	"openclaude": {{ID: "GLM-5.1", Label: "GLM-5.1 (z.ai, default)"}, {ID: "minimax-m1", Label: "MiniMax M1"}},
	"opencode":   {{ID: "claude-sonnet-4-6", Label: "Sonnet 4.6 via opencode"}},
}

func dashKnownRunner(r string) bool {
	_, ok := dashModels[r]
	return ok
}

func dashKnownModel(runner, model string) bool {
	for _, m := range dashModels[runner] {
		if m.ID == model {
			return true
		}
	}
	return false
}

func dashDefaultModel(runner string) *string {
	list := dashModels[runner]
	if len(list) == 0 {
		return nil
	}
	id := list[0].ID
	return &id
}

func (s *Server) handleDashCheckHandle(w http.ResponseWriter, r *http.Request, _ *Client) error {
	raw, ok := r.URL.Query()["h"]
	if !ok {
		writeNoStore(w, http.StatusBadRequest, map[string]string{"error": "missing_h"})
		return nil
	}
	handle := strings.TrimSpace(raw[0])
	if handle == "" || !dashValidHandle(handle) {
		writeNoStore(w, http.StatusOK, map[string]any{"available": false, "reason": "invalid"})
		return nil
	}
	var one int
	err := s.pool.QueryRow(r.Context(),
		`SELECT 1 FROM agents WHERE lower(handle) = lower($1) LIMIT 1`, handle).Scan(&one)
	if err == nil {
		writeNoStore(w, http.StatusOK, map[string]any{"available": false, "reason": "taken"})
		return nil
	}
	if err != pgx.ErrNoRows {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"available": true})
	return nil
}

func (s *Server) handleDashNewCatalog(w http.ResponseWriter, r *http.Request, _ *Client) error {
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, name, tagline FROM soul_templates ORDER BY id ASC`)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()
	type soul struct {
		ID      string  `json:"id"`
		Name    string  `json:"name"`
		Tagline *string `json:"tagline"`
	}
	souls := []soul{}
	for rows.Next() {
		var x soul
		if err := rows.Scan(&x.ID, &x.Name, &x.Tagline); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		souls = append(souls, x)
	}
	writeNoStore(w, http.StatusOK, map[string]any{
		"runners": dashRunners, "models": dashModels, "souls": souls,
	})
	return rows.Err()
}

func (s *Server) handleDashAgentSpawn(w http.ResponseWriter, r *http.Request, _ *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		Handle       string  `json:"handle"`
		Runner       string  `json:"runner"`
		Model        *string `json:"model"`
		SoulTemplate string  `json:"soul_template"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json")
		return nil
	}
	if req.Handle == "" || req.Runner == "" || req.SoulTemplate == "" {
		writeError(w, http.StatusBadRequest, "missing_fields")
		return nil
	}
	if !dashValidHandle(req.Handle) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"error": "invalid_handle", "handle": req.Handle,
		})
		return nil
	}
	if !dashKnownRunner(req.Runner) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"error": "invalid_runner", "runner": req.Runner,
		})
		return nil
	}
	model := req.Model
	if model != nil && *model != "" {
		if !dashKnownModel(req.Runner, *model) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{
				"error": "invalid_model", "model": *model,
			})
			return nil
		}
	} else {
		model = dashDefaultModel(req.Runner)
	}

	ctx := r.Context()
	var soulExists int
	err := s.pool.QueryRow(ctx, `SELECT 1 FROM soul_templates WHERE id = $1 LIMIT 1`, req.SoulTemplate).Scan(&soulExists)
	if err == pgx.ErrNoRows {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{
			"error": "invalid_soul_template", "soul_template": req.SoulTemplate,
		})
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}

	cwd, _ := os.Getwd()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer tx.Rollback(ctx)

	var taken int
	err = tx.QueryRow(ctx, `SELECT 1 FROM agents WHERE lower(handle) = lower($1) LIMIT 1`, req.Handle).Scan(&taken)
	if err == nil {
		writeJSONStatus(w, http.StatusConflict, map[string]any{
			"error": "handle_taken", "handle": req.Handle,
		})
		return nil
	}
	if err != pgx.ErrNoRows {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO agents
			(id, handle, tmux_session, tmux_window, role, status,
			 runner_type, model, cwd, window_name,
			 started_at, last_seen, stop_requested, workspace_scope)
		VALUES ($1, $1, 'maquinista', '', 'user', 'stopped',
			$2, $3, $4, $1, NOW(), NOW(), FALSE, 'shared')`,
		req.Handle, req.Runner, model, cwd)
	if err != nil {
		if strings.Contains(err.Error(), "23505") || strings.Contains(err.Error(), "duplicate key") {
			writeJSONStatus(w, http.StatusConflict, map[string]any{
				"error": "handle_taken", "handle": req.Handle,
			})
			return nil
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO agent_souls
			(agent_id, template_id, name, tagline, role, goal,
			 core_truths, boundaries, a2a_envelope, vibe, continuity, extras,
			 allow_delegation, max_iter, vcpus, mem_mib)
		SELECT $1, id, name, tagline, role, goal,
		       core_truths, boundaries, a2a_envelope, vibe, continuity, extras,
		       allow_delegation, max_iter, vcpus, mem_mib
		FROM soul_templates WHERE id = $2`, req.Handle, req.SoulTemplate)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"id": req.Handle, "handle": req.Handle, "runner": req.Runner, "model": model,
	})
	return nil
}

// ── KPIs / global inbox / soul templates ─────────────────────────────

func (s *Server) handleDashKPIs(w http.ResponseWriter, r *http.Request, _ *Client) error {
	var active, total, inFlight int64
	var inputToday, outputToday, centsToday, centsMonth int64
	var byModel []byte
	err := s.pool.QueryRow(r.Context(), `
		WITH a AS (
			SELECT COUNT(*) FILTER (WHERE status = 'working') AS active,
			       COUNT(*) AS total
			FROM agents WHERE status <> 'archived' OR status IS NULL
		), msgs AS (
			SELECT (SELECT COUNT(*) FROM agent_inbox WHERE status IN ('pending','processing'))
			     + (SELECT COUNT(*) FROM agent_outbox WHERE status = 'pending') AS in_flight
		), tc AS (
			SELECT COALESCE(SUM(input_tokens),0)::bigint AS input_today,
			       COALESCE(SUM(output_tokens),0)::bigint AS output_today,
			       COALESCE(SUM(input_usd_cents + output_usd_cents),0)::int AS cents_today
			FROM agent_turn_costs WHERE finished_at >= date_trunc('day', NOW())
		), tm AS (
			SELECT COALESCE(SUM(input_usd_cents + output_usd_cents),0)::int AS cents_month
			FROM agent_turn_costs WHERE finished_at >= date_trunc('month', NOW())
		), donut AS (
			SELECT model, COALESCE(SUM(input_usd_cents + output_usd_cents),0)::int AS cents
			FROM agent_turn_costs WHERE finished_at >= date_trunc('day', NOW())
			GROUP BY model
		)
		SELECT a.active, a.total, msgs.in_flight, tc.input_today, tc.output_today,
		       tc.cents_today, tm.cents_month,
		       COALESCE((SELECT json_agg(row_to_json(donut)) FROM donut), '[]')
		FROM a, msgs, tc, tm`).Scan(&active, &total, &inFlight, &inputToday,
		&outputToday, &centsToday, &centsMonth, &byModel)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	daysElapsed := int(math.Ceil(now.Sub(start).Hours() / 24))
	if daysElapsed < 1 {
		daysElapsed = 1
	}
	daysInMonth := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, now.Location()).Day()
	projection := int64(0)
	if daysElapsed > 0 {
		projection = int64(math.Round(float64(centsMonth) / float64(daysElapsed) * float64(daysInMonth)))
	}
	var models []map[string]any
	_ = json.Unmarshal(byModel, &models)
	outModels := make([]map[string]any, 0, len(models))
	for _, m := range models {
		outModels = append(outModels, map[string]any{
			"model": m["model"], "cents": m["cents"],
		})
	}
	writeNoStore(w, http.StatusOK, map[string]any{
		"active_agents": active, "total_agents": total, "messages": inFlight,
		"tokens_today":     map[string]int64{"input": inputToday, "output": outputToday},
		"cost_today_cents": centsToday, "cost_month_projected_cents": projection,
		"cost_by_model": outModels,
	})
	return nil
}

func (s *Server) handleDashGlobalInbox(w http.ResponseWriter, r *http.Request, _ *Client) error {
	limit := parseLimit(r.URL.Query().Get("limit"), 100, 200)
	valid := map[string]bool{"pending": true, "processing": true, "processed": true, "failed": true, "dead": true}
	statuses := []string{}
	if rawStatus, ok := r.URL.Query()["status"]; ok {
		for _, p := range strings.Split(rawStatus[0], ",") {
			p = strings.TrimSpace(p)
			if valid[p] {
				statuses = append(statuses, p)
			}
		}
		// The former handler filtered an unrecognised status list to
		// empty, then listGlobalInbox fell back to its own default (which
		// excludes the historical 'processed' rows). Keep that behaviour.
		if len(statuses) == 0 {
			statuses = []string{"pending", "processing", "failed", "dead"}
		}
	} else {
		statuses = []string{"pending", "processing", "processed", "failed", "dead"}
	}
	rows, err := s.pool.Query(r.Context(), `
		SELECT i.id, i.agent_id, a.handle, i.from_kind, i.from_id, i.status,
		       i.origin_channel, i.origin_user_id, i.content, i.enqueued_at
		FROM agent_inbox i JOIN agents a ON a.id = i.agent_id
		WHERE i.status = ANY($1::text[])
		  AND i.from_kind NOT IN ('user','agent','system')
		ORDER BY i.enqueued_at DESC LIMIT $2`, statuses, limit)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, agentID, fromKind, status string
		var handle, fromID, originChannel, originUserID *string
		var content []byte
		var at time.Time
		if err := rows.Scan(&id, &agentID, &handle, &fromKind, &fromID, &status,
			&originChannel, &originUserID, &content, &at); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		items = append(items, map[string]any{
			"id": id, "agent_id": agentID, "agent_handle": handle,
			"from_kind": fromKind, "from_id": fromID, "status": status,
			"origin_channel": originChannel, "origin_user_id": originUserID,
			"excerpt": dashExcerpt(content, 120), "enqueued_at": iso(at),
		})
	}
	writeNoStore(w, http.StatusOK, map[string]any{"items": items})
	return rows.Err()
}

func (s *Server) handleDashInboxCount(w http.ResponseWriter, r *http.Request, _ *Client) error {
	var n int
	if err := s.pool.QueryRow(r.Context(), `
		SELECT COUNT(*)::int FROM agent_inbox WHERE status IN ('pending','processing')
	`).Scan(&n); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"count": n})
	return nil
}

func (s *Server) handleDashSoulTemplatesList(w http.ResponseWriter, r *http.Request, _ *Client) error {
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, name, role, tagline FROM soul_templates ORDER BY name`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer rows.Close()
	type soul struct {
		ID      string  `json:"id"`
		Name    string  `json:"name"`
		Role    string  `json:"role"`
		Tagline *string `json:"tagline"`
	}
	out := []soul{}
	for rows.Next() {
		var x soul
		if err := rows.Scan(&x.ID, &x.Name, &x.Role, &x.Tagline); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		out = append(out, x)
	}
	writeJSON(w, out)
	return rows.Err()
}

const dashCanonicalEnvelope = "- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.\n- A self-mention is dropped by the relay; never envelope yourself.\n- A reply without an envelope kills the chain: the peer receives nothing to answer."

func (s *Server) handleDashSoulTemplateCreate(w http.ResponseWriter, r *http.Request, _ *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var b struct {
		ID              string  `json:"id"`
		Name            string  `json:"name"`
		Tagline         *string `json:"tagline"`
		Role            string  `json:"role"`
		Goal            string  `json:"goal"`
		CoreTruths      string  `json:"core_truths"`
		Boundaries      string  `json:"boundaries"`
		A2AEnvelope     string  `json:"a2a_envelope"`
		Vibe            string  `json:"vibe"`
		Continuity      string  `json:"continuity"`
		AllowDelegation bool    `json:"allow_delegation"`
		MaxIter         int     `json:"max_iter"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	if b.ID == "" {
		writeError(w, http.StatusBadRequest, "missing_or_invalid_id")
		return nil
	}
	if b.Name == "" {
		writeError(w, http.StatusBadRequest, "missing_or_invalid_name")
		return nil
	}
	if b.Role == "" {
		writeError(w, http.StatusBadRequest, "missing_or_invalid_role")
		return nil
	}
	if b.Goal == "" {
		writeError(w, http.StatusBadRequest, "missing_or_invalid_goal")
		return nil
	}
	var exists int
	err := s.pool.QueryRow(r.Context(), `SELECT 1 FROM soul_templates WHERE id = $1`, b.ID).Scan(&exists)
	if err == nil {
		writeJSONStatus(w, http.StatusConflict, map[string]any{
			"error": "template_already_exists", "existing_id": b.ID,
		})
		return nil
	}
	if err != pgx.ErrNoRows {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	envelope := b.A2AEnvelope
	if strings.TrimSpace(envelope) == "" {
		envelope = dashCanonicalEnvelope
	}
	if b.MaxIter == 0 {
		b.MaxIter = 25
	}
	// The former Next.js handler stored an empty tagline as NULL
	// (`tagline || null`). Preserve that contract instead of writing ''.
	if b.Tagline != nil && *b.Tagline == "" {
		b.Tagline = nil
	}
	_, err = s.pool.Exec(r.Context(), `
		INSERT INTO soul_templates
			(id, name, tagline, role, goal, core_truths, boundaries,
			 a2a_envelope, vibe, continuity, allow_delegation, max_iter)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		b.ID, b.Name, b.Tagline, b.Role, b.Goal, b.CoreTruths, b.Boundaries,
		envelope, b.Vibe, b.Continuity, b.AllowDelegation, b.MaxIter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"id": b.ID, "name": b.Name, "tagline": b.Tagline, "role": b.Role, "goal": b.Goal,
	})
	return nil
}
