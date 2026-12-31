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
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/maquinista-labs/maquinista/internal/render"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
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
	out = render.StripExpQuoteMarkers(out)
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
	ID                 string  `json:"id"`
	Handle             *string `json:"handle"`
	// MAQ-383: canonical agent→owner identity; empty on pre-migration rows
	// (the schema backfills them to "owner").
	OwnerUserID        string  `json:"owner_user_id"`
	Runner             string  `json:"runner"`
	Model              *string `json:"model"`
	Role               string  `json:"role"`
	Status             string  `json:"status"`
	StopRequested      bool    `json:"stop_requested"`
	TmuxWindow         *string `json:"tmux_window"`
	InstanceRef        *string `json:"instance_ref"`
	StartedAt          string  `json:"started_at"`
	LastSeen           *string `json:"last_seen"`
	LastOutboxExcerpt  any     `json:"last_outbox_excerpt"`
	LastOutboxAt       any     `json:"last_outbox_at"`
	UnreadInboxCount   int64   `json:"unread_inbox_count"`
	Persona            *string `json:"persona"`
	TaskID             *string `json:"task_id"`
	TaskRef            *string `json:"task_ref"`
	SpawnedRound       *int    `json:"spawned_round"`
	// FreezeCause is the latest watchdog retire observation for this leg
	// (true_freeze / first_token_stall / silent_success), or null when the
	// watchdog never retired it. The retire itself stamps agents.status=dead,
	// so without this signal a watchdog kill is indistinguishable from any
	// other dead row.
	FreezeCause        *string `json:"freeze_cause"`
	WatchdogRetired    bool    `json:"watchdog_retired"`
	VM                 any     `json:"vm"`
}

type dashAgentCursor struct {
	lastSeen *time.Time
	id       string
}

// dashAgentQuery is the filtered, keyset-paged read behind GET /agents.
// statuses/roles are already normalized to the SQL vocabulary (state labels
// map to one or more agents.status values); taskStatuses filter through the
// agent's task; q is a raw ILIKE term over handle, agent id, task id, or
// ticket key.
type dashAgentQuery struct {
	id           string
	statuses     []string
	roles        []string
	taskStatuses []string
	q            string
	since        *time.Time
	limit        int
	cursor       *dashAgentCursor
}

// state labels the UI/filter surface speaks, mapped onto the status
// vocabulary the daemons actually write. Running covers the live working
// statuses; failed covers both the terminal 'dead' rows and explicit
// failures. 'frozen' is accepted for callers that stamp it directly.
var dashAgentStateStatuses = map[string][]string{
	"running":  {"running", "working", "spawning"},
	"working":  {"running", "working", "spawning"},
	"idle":     {"idle"},
	"stopped":  {"stopped"},
	"failed":   {"failed", "dead", "crashed"},
	"dead":     {"failed", "dead", "crashed"},
	"frozen":   {"frozen"},
	"archived": {"archived"},
}

var dashAgentRoles = map[string]bool{
	"implementer": true,
	"implementor": true,
	"reviewer":    true,
	"fixer":       true,
	"merger":      true,
	"other":       true,
}

// dashAgentRoleSQL resolves a filter role from the handle prefix first
// (the interim identity source before ADR-0025 aliases), falling back to
// agents.role only for handle-less rows. Minted pipeline handles are
// <role>-<task>[-r<N>]; everything else is 'other'.
const dashAgentRoleSQL = `CASE
	WHEN SPLIT_PART(LOWER(COALESCE(a.handle, '')), '-', 1) IN ('implementer','implementor') THEN 'implementer'
	WHEN SPLIT_PART(LOWER(COALESCE(a.handle, '')), '-', 1) = 'reviewer' THEN 'reviewer'
	WHEN SPLIT_PART(LOWER(COALESCE(a.handle, '')), '-', 1) = 'fixer' THEN 'fixer'
	WHEN SPLIT_PART(LOWER(COALESCE(a.handle, '')), '-', 1) = 'merger' THEN 'merger'
	WHEN COALESCE(a.handle, '') = '' AND LOWER(a.role) IN ('implementer','implementor') THEN 'implementer'
	WHEN COALESCE(a.handle, '') = '' AND LOWER(a.role) = 'reviewer' THEN 'reviewer'
	WHEN COALESCE(a.handle, '') = '' AND LOWER(a.role) = 'fixer' THEN 'fixer'
	WHEN COALESCE(a.handle, '') = '' AND LOWER(a.role) = 'merger' THEN 'merger'
	ELSE 'other'
END`

func splitDashFilter(raw string) []string {
	out := []string{}
	for _, p := range strings.Split(raw, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseDashAgentStates(raw string) ([]string, error) {
	var statuses []string
	seen := map[string]bool{}
	for _, state := range splitDashFilter(raw) {
		mapped, ok := dashAgentStateStatuses[state]
		if !ok {
			return nil, fmt.Errorf("unknown state %q", state)
		}
		for _, st := range mapped {
			if !seen[st] {
				seen[st] = true
				statuses = append(statuses, st)
			}
		}
	}
	return statuses, nil
}

func parseDashAgentRoles(raw string) ([]string, error) {
	var roles []string
	seen := map[string]bool{}
	for _, role := range splitDashFilter(raw) {
		if !dashAgentRoles[role] {
			return nil, fmt.Errorf("unknown role %q", role)
		}
		if role == "implementor" {
			role = "implementer"
		}
		if !seen[role] {
			seen[role] = true
			roles = append(roles, role)
		}
	}
	return roles, nil
}

// parseDashAgentSince accepts a duration ("7d", "24h", "30m") or an RFC3339
// timestamp for the active-window filter. The default UI view uses 7d so the
// list never starts with the whole historical fleet.
func parseDashAgentSince(raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return &t, nil
	}
	if strings.HasSuffix(raw, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(raw, "d"))
		if err != nil || days < 0 {
			return nil, fmt.Errorf("bad since %q", raw)
		}
		t := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
		return &t, nil
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		t := time.Now().Add(-d)
		return &t, nil
	}
	return nil, fmt.Errorf("bad since %q", raw)
}

func dashEncodeAgentCursor(a dashAgent) string {
	if a.LastSeen == nil {
		return "|" + a.ID
	}
	return *a.LastSeen + "|" + a.ID
}

func dashDecodeAgentCursor(raw string) (*dashAgentCursor, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	at, id, ok := strings.Cut(raw, "|")
	if !ok || id == "" {
		return nil, fmt.Errorf("bad cursor")
	}
	if at == "" {
		return &dashAgentCursor{id: id}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return nil, fmt.Errorf("bad cursor timestamp")
	}
	return &dashAgentCursor{lastSeen: &t, id: id}, nil
}

// dashAgentWhere builds the filter predicate (excluding the cursor; the
// count must reflect the whole filtered set, not the remaining page).
func dashAgentWhere(q dashAgentQuery) (string, []any) {
	args := []any{}
	conds := []string{}
	if q.id != "" {
		args = append(args, q.id)
		conds = append(conds, fmt.Sprintf("a.id = $%d", len(args)))
	}
	if len(q.statuses) > 0 {
		args = append(args, q.statuses)
		conds = append(conds, fmt.Sprintf("a.status = ANY($%d::text[])", len(args)))
	} else {
		// Retain the old default: archived rows stay out unless explicitly
		// requested with state=archived.
		conds = append(conds, "(a.status <> 'archived' OR a.status IS NULL)")
	}
	if len(q.roles) > 0 {
		args = append(args, q.roles)
		conds = append(conds, fmt.Sprintf("%s = ANY($%d::text[])", dashAgentRoleSQL, len(args)))
	}
	if len(q.taskStatuses) > 0 {
		// Fleet Pulse's In review / Merge queue tiles filter through the
		// task attached to the agent (agents.task_id). EXISTS keeps the page
		// and total queries one-row-per-agent.
		args = append(args, q.taskStatuses)
		conds = append(conds, fmt.Sprintf("EXISTS (SELECT 1 FROM tasks tt WHERE tt.id = a.task_id AND tt.status = ANY($%d::text[]))", len(args)))
	}
	if q.q != "" {
		args = append(args, "%"+q.q+"%")
		term := len(args)
		// Search the operator-facing name (handle), the stable identifier
		// (agent id), and the task identity shown on pipeline cards (task id
		// and ticket key). The task legs use EXISTS so the predicate is still
		// one row per agent for both the page and the filtered count.
		conds = append(conds, fmt.Sprintf(`(
			COALESCE(a.handle, '') ILIKE $%d
			OR a.id ILIKE $%d
			OR COALESCE(a.task_id::text, '') ILIKE $%d
			OR EXISTS (
				SELECT 1 FROM tasks qt
				LEFT JOIN ticket_issue_map qm ON qm.task_id = qt.id
				WHERE qt.id = a.task_id
				  AND (COALESCE(qm.issue_key, '') ILIKE $%d
				       OR COALESCE(qt.metadata->>'issue_key', '') ILIKE $%d)
			)
		)`, term, term, term, term, term))
	}
	if q.since != nil {
		args = append(args, *q.since)
		// A recently spawned agent may not have last_seen yet; started_at is
		// the fallback so the default window never hides a live session.
		conds = append(conds, fmt.Sprintf("COALESCE(a.last_seen, a.started_at) >= $%d::timestamptz", len(args)))
	}
	return strings.Join(conds, " AND "), args
}

func dashAgentCursorWhere(where string, args []any, c *dashAgentCursor) (string, []any) {
	if c == nil {
		return where, args
	}
	var cond string
	if c.lastSeen != nil {
		args = append(args, *c.lastSeen, c.id)
		at := len(args) - 1
		// NULLS LAST: once the cursor is on a non-null row, the null
		// tail is still ahead of it, not behind it.
		cond = fmt.Sprintf("(a.last_seen IS NULL OR a.last_seen < $%d::timestamptz OR (a.last_seen = $%d::timestamptz AND a.id < $%d::text))", at, at, at+1)
	} else {
		args = append(args, c.id)
		cond = fmt.Sprintf("(a.last_seen IS NULL AND a.id < $%d::text)", len(args))
	}
	return where + " AND " + cond, args
}

// dashListAgents returns one page plus the total size of the filtered set.
// Only the page rows touch agent_outbox / agent_inbox / agent_settings, so
// payload work is O(page size) rather than O(fleet + outbox).
func (s *Server) dashListAgents(ctx context.Context, q dashAgentQuery) ([]dashAgent, int64, string, error) {
	limit := q.limit
	if limit <= 0 {
		limit = 30
	}
	where, filterArgs := dashAgentWhere(q)

	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM agents a WHERE `+where, filterArgs...).Scan(&total); err != nil {
		return nil, 0, "", err
	}

	pageWhere, args := dashAgentCursorWhere(where, filterArgs, q.cursor)
	args = append(args, limit+1) // +1 → has-more probe
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		WITH page AS (
			SELECT a.id, a.handle, a.owner_user_id, a.runner_type, a.model, a.role, a.status,
			       a.stop_requested, a.tmux_window, a.instance_ref, a.started_at, a.last_seen,
			       a.task_id, a.spawned_round
			FROM agents a
			WHERE %s
			ORDER BY a.last_seen DESC NULLS LAST, a.id DESC
			LIMIT $%d
		)
		SELECT a.id, a.handle, a.owner_user_id, a.runner_type, a.model, a.role, a.status,
		       a.stop_requested, a.tmux_window, a.instance_ref, a.started_at, a.last_seen,
		       a.task_id, a.spawned_round,
		       COALESCE(m.issue_key, t.metadata->>'issue_key'),
		       wd.cause, COALESCE(wd.retired, false),
		       lo.content, lo.created_at,
		       COALESCE(ic.unread_count, 0), st.persona
		FROM page a
		LEFT JOIN tasks t ON t.id = a.task_id
		LEFT JOIN ticket_issue_map m ON m.task_id = a.task_id
		LEFT JOIN agent_settings st ON st.agent_id = a.id
		LEFT JOIN LATERAL (
			SELECT tc.cause, TRUE AS retired
			FROM task_context tc
			WHERE tc.task_id = a.task_id AND tc.agent_id = a.id
			  AND tc.kind = 'observation'
			  AND tc.content LIKE 'watchdog:%%'
			ORDER BY tc.created_at DESC LIMIT 1
		) wd ON TRUE
		LEFT JOIN LATERAL (
			SELECT content, created_at FROM agent_outbox o
			WHERE o.agent_id = a.id
			ORDER BY o.created_at DESC LIMIT 1
		) lo ON TRUE
		LEFT JOIN LATERAL (
			SELECT COUNT(*)::int AS unread_count FROM agent_inbox i
			WHERE i.agent_id = a.id AND i.status IN ('pending','processing')
		) ic ON TRUE
		ORDER BY a.last_seen DESC NULLS LAST, a.id DESC`, pageWhere, len(args)), args...)
	if err != nil {
		return nil, 0, "", err
	}
	defer rows.Close()
	out := []dashAgent{}
	for rows.Next() {
		var a dashAgent
		var started time.Time
		var lastSeen, lastOutboxAt *time.Time
		var content []byte
		if err := rows.Scan(&a.ID, &a.Handle, &a.OwnerUserID, &a.Runner, &a.Model, &a.Role,
			&a.Status, &a.StopRequested, &a.TmuxWindow, &a.InstanceRef, &started, &lastSeen,
			&a.TaskID, &a.SpawnedRound, &a.TaskRef,
			&a.FreezeCause, &a.WatchdogRetired,
			&content, &lastOutboxAt, &a.UnreadInboxCount, &a.Persona); err != nil {
			return nil, 0, "", err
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
		return nil, 0, "", err
	}
	var nextCursor string
	if len(out) > limit {
		out = out[:limit]
		nextCursor = dashEncodeAgentCursor(out[len(out)-1])
	}
	return out, total, nextCursor, nil
}

func (s *Server) dashGetAgent(ctx context.Context, id string) (*dashAgent, error) {
	agents, _, _, err := s.dashListAgents(ctx, dashAgentQuery{id: id, limit: 1})
	if err != nil {
		return nil, err
	}
	if len(agents) == 0 {
		return nil, nil
	}
	return &agents[0], nil
}

func (s *Server) handleDashAgentsList(w http.ResponseWriter, r *http.Request, _ *Client) error {
	// Accept the canonical cursor plus the inbox/outbox "before" spelling
	// (and "after"/"next_cursor" aliases) so paging clients can use one
	// convention. "since" is special: a duration/timestamp is the active-window
	// filter, while a cursor-shaped value (timestamp|id) keeps the old alias.
	sinceRaw := r.URL.Query().Get("seen_since")
	if sinceRaw == "" {
		if v := r.URL.Query().Get("since"); v != "" {
			if _, err := parseDashAgentSince(v); err == nil {
				sinceRaw = v
			}
		}
	}
	since, err := parseDashAgentSince(sinceRaw)
	if err != nil {
		writeNoStore(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return nil
	}
	rawCursor := r.URL.Query().Get("cursor")
	for _, key := range []string{"before", "after", "next_cursor"} {
		if rawCursor != "" {
			break
		}
		rawCursor = r.URL.Query().Get(key)
	}
	if rawCursor == "" {
		if v := r.URL.Query().Get("since"); v != "" {
			if _, err := parseDashAgentSince(v); err != nil {
				rawCursor = v
			}
		}
	}
	cursor, err := dashDecodeAgentCursor(rawCursor)
	if err != nil {
		writeNoStore(w, http.StatusBadRequest, map[string]string{"error": "bad cursor"})
		return nil
	}
	states, err := parseDashAgentStates(r.URL.Query().Get("state"))
	if err != nil {
		writeNoStore(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return nil
	}
	roles, err := parseDashAgentRoles(r.URL.Query().Get("role"))
	if err != nil {
		writeNoStore(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return nil
	}
	agents, total, nextCursor, err := s.dashListAgents(r.Context(), dashAgentQuery{
		statuses:     states,
		roles:        roles,
		taskStatuses: splitDashFilter(r.URL.Query().Get("task_status")),
		q:            strings.TrimSpace(r.URL.Query().Get("q")),
		since:        since,
		limit:        parseLimit(r.URL.Query().Get("limit"), 30, 100),
		cursor:       cursor,
	})
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if err := s.dashAttachVM(r.Context(), agents); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	var next any
	if nextCursor != "" {
		next = nextCursor
	}
	writeNoStore(w, http.StatusOK, map[string]any{
		"agents": agents,
		// nextCursor keeps the wire spelling used by the inbox/outbox pages;
		// ADR-0029's canonical name is next_cursor.
		"next_cursor": next,
		"nextCursor":  next,
		"total":       total,
	})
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

// captureAgentTranscriptAtTransition invokes the ADR-0032 hook before the
// caller tears a leg down. Best-effort: capture failure never blocks the
// operator action; the monitor sweep retries.
func (s *Server) captureAgentTranscriptAtTransition(ctx context.Context, agentID, reason string) {
	if s.cfg.TranscriptCapture == nil {
		return
	}
	if err := s.cfg.TranscriptCapture(ctx, agentID, reason); err != nil {
		log.Printf("gateway: transcript capture agent=%s reason=%s: %v", agentID, reason, err)
	}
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
	s.captureAgentTranscriptAtTransition(r.Context(), id, "stop")
	writeJSON(w, map[string]any{"ok": true})
	return nil
}

func (s *Server) dashRespawn(ctx context.Context, id string) (bool, error) {
	// Tear the old substrate instance down BEFORE clearing its handle:
	// losing the canonical ref lets reconcile's Spawn hit "instance already
	// running" (which then feeds the MAQ-463 respawn breaker). A row already
	// parked with an empty ref can still own a live VM; KillLeg receives the
	// agent id so it can Destroy by the substrate's id convention.
	var instanceRef string
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(instance_ref,'') FROM agents WHERE id = $1
	`, id).Scan(&instanceRef); err != nil {
		if err == pgx.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	// ADR-0032: a respawn ends the old leg too — capture its host-side
	// transcript before the substrate teardown, not after.
	s.captureAgentTranscriptAtTransition(ctx, id, "leg-end")
	if s.cfg.KillLeg != nil {
		if err := s.cfg.KillLeg(id, instanceRef); err != nil {
			return false, fmt.Errorf("teardown agent instance: %w", err)
		}
	}
	tag, err := s.pool.Exec(ctx, `UPDATE agents
		SET instance_ref = '', tmux_window = '', stop_requested = FALSE, session_id = '',
		    status = CASE WHEN status IN ('stopped','dead') THEN 'provisioning' ELSE status END,
		    respawn_failures = 0, respawn_failed_at = NULL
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
	s.captureAgentTranscriptAtTransition(r.Context(), got, "archive")
	writeJSON(w, map[string]any{"ok": true, "id": got})
	return nil
}

func (s *Server) handleDashAgentDelete(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	// Kill the substrate instance before dropping the row: reconcile only sees
	// rows, so a deleted agent would otherwise leave its runner alive as an
	// orphan. The canonical instance_ref goes through the same KillLeg seam as
	// respawn, so VM rows are destroyed instead of silently tmux-killed.
	var instanceRef string
	err := s.pool.QueryRow(r.Context(), `
		SELECT COALESCE(instance_ref, '')
		FROM agents WHERE id = $1 AND role = 'user' AND task_id IS NULL`, id).
		Scan(&instanceRef)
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
	// ADR-0032: capture before the hard delete so the post-mortem record
	// outlives the agents row.
	s.captureAgentTranscriptAtTransition(r.Context(), id, "archive")
	if instanceRef != "" && s.cfg.KillLeg != nil {
		if err := s.cfg.KillLeg(id, instanceRef); err != nil {
			log.Printf("gateway: delete agent %s: kill leg %s: %v", id, instanceRef, err)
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

func (s *Server) handleDashAgentSpawn(w http.ResponseWriter, r *http.Request, client *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		Handle       string  `json:"handle"`
		Runner       string  `json:"runner"`
		Model        *string `json:"model"`
		SoulTemplate string  `json:"soul_template"`
		// Goal is optional: when set, spawn binds it as the agent's first
		// dashboard inbox message so the agent boots straight into work.
		Goal string `json:"goal"`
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
		VALUES ($1, $1, 'maquinista', '', 'user', 'provisioning',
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

	// Optional goal binding: one pending operator inbox row, inserted in the
	// same transaction as the agent so the booted sidecar sees work waiting.
	// Empty/whitespace goal preserves the existing idle-spawn behavior.
	goal := strings.TrimSpace(req.Goal)
	if goal != "" {
		_, err = tx.Exec(ctx, `
			INSERT INTO agent_inbox
				(agent_id, from_kind, origin_channel, origin_user_id, content, status)
			VALUES ($1, 'user', 'dashboard', $2, $3, 'pending')`,
			req.Handle, client.Name, jsonParam(map[string]string{"text": goal}))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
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

// ── fleet pulse / legacy KPIs / global inbox / soul templates ────────

// dashFleetPulse is the /fleet payload: the five work-state counts the
// agents-page top band renders (ADR-0029 D1). Cost aggregates are
// deliberately absent — raw token columns stay in the DB, but the fleet
// endpoint no longer surfaces spend. SSE agent/task events invalidate this
// query client-side.
//
// /kpis keeps returning the pre-ADR-0029 cost payload for one release so
// the gateway can deploy ahead of the UI (ADR-0029 Consequences). The
// dashboard switches to /fleet in OS-3, then the legacy handler and its
// route can be deleted.
type dashFleetPulse struct {
	Running    int64 `json:"running"`
	NeedsHuman int64 `json:"needs_human"`
	InReview   int64 `json:"in_review"`
	MergeQueue int64 `json:"merge_queue"`
	Failed24h  int64 `json:"failed_24h"`
	// AgentMail is the pending+processing agent_inbox backlog across every
	// agent (all from_kinds). It is mail queued TO agents, not the external
	// signal feed the bottom-nav Inbox badge counts (MAQ-474).
	AgentMail int64 `json:"agent_mail_count"`
}

// dashFleetPulseSQL computes the four work-state counts that do not need
// host liveness. Running is counted separately by dashFleetRunning: a
// hibernated VM keeps its pre-suspend live status in agents, so the status
// set alone would count a leg with no FC process. The dashboard's snapshot
// marker (dashHibernatedVMs) is the authoritative liveness correction.
//
// needs_human reads the shared dashNeedsHumanSourceCTE
// (dashboard_needs_human.go), the same source the Operator page renders. A
// parked task that also has an open operator card or an active operator-queue
// row is one human decision, not two; the pill count is therefore exactly the
// number of rows the Needs-human tile deep-links to.
//
// failed_24h counts failures as events, not one row per task: a failed task
// transition plus each watchdog retirement observation. An infra stop writes
// both a failed task transition (metadata stop_reason=infra) and the retire's
// `watchdog:` observation in the same transaction, so that task transition is
// excluded when a recent watchdog observation already accounts for it — one
// event, one count. Watchdog retirements that do not fail the task (parked,
// silent success) still count on their own.
// Every `watchdog:` task_context row is written inside a retire transaction
// (RetireFrozenAgentCause or parkMergerConflict), including the
// park-needs-human and silent-success dispositions; there are no
// informational watchdog rows in this ledger. The partial index in
// migration 070 keeps the 24h scan off the full ledger.
const dashFleetPulseSQL = dashNeedsHumanSourceCTE + `
	SELECT
		(SELECT COUNT(*) FROM needs_human) AS needs_human,
		(SELECT COUNT(*) FROM tasks WHERE status = 'review') AS in_review,
		(SELECT COUNT(*) FROM tasks WHERE status = 'ready_to_merge') AS merge_queue,
		(SELECT COUNT(*) FROM tasks t
		 WHERE t.status = 'failed' AND t.status_since >= NOW() - INTERVAL '24 hours'
		   AND NOT (COALESCE(t.metadata->>'stop_reason', '') = 'infra' AND EXISTS (
		       SELECT 1 FROM task_context tc
		       WHERE tc.task_id = t.id AND tc.kind = 'observation'
		         AND tc.content LIKE 'watchdog:%'
		         AND tc.created_at >= NOW() - INTERVAL '24 hours')))
			+ (SELECT COUNT(*) FROM task_context
			   WHERE kind = 'observation' AND content LIKE 'watchdog:%'
			     AND created_at >= NOW() - INTERVAL '24 hours') AS failed_24h,
		(SELECT COUNT(*) FROM agent_inbox
		 WHERE status IN ('pending','processing')) AS agent_mail
`

// dashFleetRunning counts the statuses the rest of the daemon treats as live
// (running/idle/working/spawning), minus VM legs that now hold a hibernation
// snapshot. Suspend does not rewrite agents.status, so without this check a
// hibernated VM would inflate the fleet tile.
func (s *Server) dashFleetRunning(ctx context.Context) (int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, runner_type, COALESCE(instance_ref, '')
		FROM agents
		WHERE status IN ('running','idle','working','spawning')
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	hibernated := dashHibernatedVMs(dashRunDir())
	var running int64
	for rows.Next() {
		var id, runner, ref string
		if err := rows.Scan(&id, &runner, &ref); err != nil {
			return 0, err
		}
		instanceID := id
		if _, resolvedID, ok := sandbox.SplitInstanceRef(ref); ok {
			instanceID = resolvedID
		}
		if runner == "vm" && hibernated[instanceID] {
			continue
		}
		running++
	}
	return running, rows.Err()
}

func (s *Server) handleDashFleet(w http.ResponseWriter, r *http.Request, _ *Client) error {
	var out dashFleetPulse
	if err := s.pool.QueryRow(r.Context(), dashFleetPulseSQL).Scan(
		&out.NeedsHuman, &out.InReview, &out.MergeQueue, &out.Failed24h,
		&out.AgentMail,
	); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	running, err := s.dashFleetRunning(r.Context())
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	out.Running = running
	writeNoStore(w, http.StatusOK, out)
	return nil
}

// handleDashLegacyKPIs is the pre-ADR-0029 /kpis contract. It stays for one
// release while the UI still reads the cost strip; /fleet is the forward
// endpoint. Do not add new consumers.
func (s *Server) handleDashLegacyKPIs(w http.ResponseWriter, r *http.Request, _ *Client) error {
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

// dashExternalInboxStatuses is the default /inbox status set: external signals
// that still need attention or have failed. Historical 'processed' rows are
// only returned when explicitly requested with ?status=processed.
var dashExternalInboxStatuses = []string{"pending", "processing", "failed", "dead"}

// dashExternalInboxPredicate mirrors GET /inbox's default WHERE clause so the
// bottom-nav badge can never drift from the page it labels (MAQ-474).
const dashExternalInboxPredicate = `status IN ('pending','processing','failed','dead')
	AND from_kind NOT IN ('user','agent','system')`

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
			statuses = append(statuses, dashExternalInboxStatuses...)
		}
	} else {
		statuses = append(statuses, dashExternalInboxStatuses...)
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
		SELECT COUNT(*)::int FROM agent_inbox WHERE `+dashExternalInboxPredicate,
	).Scan(&n); err != nil {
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
