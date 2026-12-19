package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Web channels + DMs (ADR-0012 F-1/F-2, S-3a).
//
// The gateway stays a thin wrapper: channels and channel_members are the
// durable objects, while every message is still an agent_inbox / agent_outbox
// row stamped with channel_id. No parallel message table exists. Telegram
// topics are not channels and keep flowing through the existing relay /
// dispatcher path untouched.

const dashChannelActor = "operator"

var dashChannelSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

func dashSlugifyChannel(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash && b.Len() > 0:
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 64 {
		out = strings.TrimRight(out[:64], "-")
	}
	return out
}

type dashChannelMember struct {
	MemberKind  string  `json:"member_kind"`
	MemberID    string  `json:"member_id"`
	Role        string  `json:"role"`
	JoinedAt    string  `json:"joined_at"`
	Handle      *string `json:"handle,omitempty"`
	Status      *string `json:"status,omitempty"`
	DisplayName string  `json:"display_name"`
}

type dashChannel struct {
	ID          string              `json:"id"`
	Slug        string              `json:"slug"`
	Name        string              `json:"name"`
	Kind        string              `json:"kind"`
	Description string              `json:"description"`
	CreatedBy   *string             `json:"created_by"`
	ArchivedAt  any                 `json:"archived_at"`
	CreatedAt   string              `json:"created_at"`
	UpdatedAt   string              `json:"updated_at"`
	Members     []dashChannelMember `json:"members"`
	MemberCount int                 `json:"member_count"`
	Joined      bool                `json:"joined"`
}

func (s *Server) dashChannelMembers(ctx context.Context, channelID string) ([]dashChannelMember, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT m.member_kind, m.member_id, m.role, m.joined_at,
		       a.handle, a.status
		FROM channel_members m
		LEFT JOIN agents a ON m.member_kind = 'agent' AND a.id = m.member_id
		WHERE m.channel_id = $1
		ORDER BY CASE m.member_kind WHEN 'user' THEN 0 ELSE 1 END,
		         COALESCE(a.handle, m.member_id)
	`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashChannelMember{}
	for rows.Next() {
		var m dashChannelMember
		var joined time.Time
		if err := rows.Scan(&m.MemberKind, &m.MemberID, &m.Role, &joined,
			&m.Handle, &m.Status); err != nil {
			return nil, err
		}
		m.JoinedAt = iso(joined)
		if m.MemberKind == "agent" {
			if m.Handle != nil && *m.Handle != "" {
				m.DisplayName = *m.Handle
			} else {
				m.DisplayName = m.MemberID
			}
		} else {
			m.DisplayName = m.MemberID
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Server) dashSetChannelMembers(ctx context.Context, ch *dashChannel) error {
	members, err := s.dashChannelMembers(ctx, ch.ID)
	if err != nil {
		return err
	}
	ch.Members = members
	ch.MemberCount = len(members)
	for _, m := range members {
		if m.MemberKind == "user" && m.MemberID == dashChannelActor {
			ch.Joined = true
			break
		}
	}
	return nil
}

func (s *Server) dashGetChannel(ctx context.Context, ref string) (*dashChannel, error) {
	var ch dashChannel
	var archived *time.Time
	var created, updated time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, slug, name, kind, COALESCE(description, ''),
		       created_by, archived_at, created_at, updated_at
		FROM channels
		WHERE id::text = $1 OR slug = $1
		LIMIT 1
	`, ref).Scan(&ch.ID, &ch.Slug, &ch.Name, &ch.Kind, &ch.Description,
		&ch.CreatedBy, &archived, &created, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ch.ArchivedAt = isoPtr(archived)
	ch.CreatedAt = iso(created)
	ch.UpdatedAt = iso(updated)
	if err := s.dashSetChannelMembers(ctx, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

func (s *Server) dashListChannels(ctx context.Context) ([]dashChannel, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, slug, name, kind, COALESCE(description, ''),
		       created_by, archived_at, created_at, updated_at
		FROM channels
		WHERE archived_at IS NULL
		ORDER BY updated_at DESC, created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	out := []dashChannel{}
	for rows.Next() {
		var ch dashChannel
		var archived *time.Time
		var created, updated time.Time
		if err := rows.Scan(&ch.ID, &ch.Slug, &ch.Name, &ch.Kind,
			&ch.Description, &ch.CreatedBy, &archived, &created, &updated); err != nil {
			rows.Close()
			return nil, err
		}
		ch.ArchivedAt = isoPtr(archived)
		ch.CreatedAt = iso(created)
		ch.UpdatedAt = iso(updated)
		out = append(out, ch)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for i := range out {
		if err := s.dashSetChannelMembers(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Server) handleDashChannelsList(w http.ResponseWriter, r *http.Request, _ *Client) error {
	channels, err := s.dashListChannels(r.Context())
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"channels": channels})
	return nil
}

func (s *Server) handleDashChannelGet(w http.ResponseWriter, r *http.Request, _ *Client, ref string) error {
	ch, err := s.dashGetChannel(r.Context(), ref)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if ch == nil {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "channel not found", "channel": ref})
		return nil
	}
	writeNoStore(w, http.StatusOK, map[string]any{"channel": ch})
	return nil
}

type dashChannelCreateReq struct {
	Name        string   `json:"name"`
	Slug        string   `json:"slug"`
	Description string   `json:"description"`
	CreatedBy   string   `json:"created_by"`
	AgentIDs    []string `json:"agent_ids"`
	Agents      []string `json:"agents"`
	MemberIDs   []string `json:"member_ids"`
}

func resolveAgentInTx(ctx context.Context, tx pgx.Tx, token string) (string, error) {
	if strings.TrimSpace(token) == "" {
		return "", nil
	}
	var id string
	err := tx.QueryRow(ctx, `
		SELECT id FROM agents
		WHERE id = $1 OR LOWER(handle) = LOWER($1)
		LIMIT 1
	`, token).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Server) handleDashChannelCreate(w http.ResponseWriter, r *http.Request, _ *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req dashChannelCreateReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return nil
	}
	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = dashSlugifyChannel(req.Name)
	} else {
		slug = strings.ToLower(slug)
	}
	if !dashChannelSlugRE.MatchString(slug) {
		writeError(w, http.StatusBadRequest, "invalid channel slug")
		return nil
	}
	actor := strings.TrimSpace(req.CreatedBy)
	if actor == "" {
		actor = dashChannelActor
	}
	agentIDs := req.AgentIDs
	if len(agentIDs) == 0 {
		agentIDs = req.Agents
	}
	if len(agentIDs) == 0 {
		agentIDs = req.MemberIDs
	}
	autoAgents := req.AgentIDs == nil && req.Agents == nil && req.MemberIDs == nil

	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer tx.Rollback(ctx)

	var channelID string
	err = tx.QueryRow(ctx, `
		INSERT INTO channels (slug, name, kind, description, created_by)
		VALUES ($1, $2, 'channel', NULLIF($3, ''), $4)
		RETURNING id::text
	`, slug, req.Name, strings.TrimSpace(req.Description), actor).Scan(&channelID)
	if err != nil {
		if strings.Contains(err.Error(), "23505") || strings.Contains(err.Error(), "duplicate key") {
			writeNoStore(w, http.StatusConflict, map[string]any{
				"error": "channel_slug_taken", "slug": slug,
			})
			return nil
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO channel_members (channel_id, member_kind, member_id, role)
		VALUES ($1, 'user', $2, 'owner')
		ON CONFLICT (channel_id, member_kind, member_id) DO NOTHING
	`, channelID, actor); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}

	if autoAgents {
		// A newly created channel starts with the live fleet as members so
		// "create → message" works without an extra setup step. Synthetic
		// notifier agents and task-scoped workers are excluded.
		rows, err := tx.Query(ctx, `
			SELECT id FROM agents
			WHERE COALESCE(status, '') <> 'archived'
			  AND COALESCE(role, '') <> 'notifier'
			  AND task_id IS NULL
			ORDER BY id
		`)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				writeError(w, http.StatusInternalServerError, err.Error())
				return err
			}
			agentIDs = append(agentIDs, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
	}

	seen := map[string]bool{}
	for _, token := range agentIDs {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		id, err := resolveAgentInTx(ctx, tx, token)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		if id == "" {
			writeNoStore(w, http.StatusBadRequest, map[string]any{
				"error": "unknown_agent", "agent": token,
			})
			return nil
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		if _, err := tx.Exec(ctx, `
			INSERT INTO channel_members (channel_id, member_kind, member_id, role)
			VALUES ($1, 'agent', $2, 'member')
			ON CONFLICT (channel_id, member_kind, member_id) DO NOTHING
		`, channelID, id); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	ch, err := s.dashGetChannel(ctx, channelID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeNoStore(w, http.StatusCreated, map[string]any{"channel": ch})
	return nil
}

type dashChannelMemberReq struct {
	MemberKind string `json:"member_kind"`
	MemberID   string `json:"member_id"`
	Role       string `json:"role"`
	AgentID    string `json:"agent_id"`
	Agent      string `json:"agent"`
	UserID     string `json:"user_id"`
	Operator   string `json:"operator"`
}

func (s *Server) handleDashChannelJoin(w http.ResponseWriter, r *http.Request, _ *Client, ref string) error {
	ctx := r.Context()
	ch, err := s.dashGetChannel(ctx, ref)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if ch == nil {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "channel not found", "channel": ref})
		return nil
	}
	var req dashChannelMemberReq
	if strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		body, ok := s.readBody(w, r)
		if !ok {
			return nil
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid JSON body")
				return nil
			}
		}
	}
	kind := strings.TrimSpace(req.MemberKind)
	memberID := strings.TrimSpace(req.MemberID)
	agentToken := strings.TrimSpace(req.AgentID)
	if agentToken == "" {
		agentToken = strings.TrimSpace(req.Agent)
	}
	if agentToken != "" {
		kind = "agent"
		memberID = agentToken
	} else if strings.TrimSpace(req.UserID) != "" {
		kind = "user"
		memberID = strings.TrimSpace(req.UserID)
	} else if strings.TrimSpace(req.Operator) != "" && kind == "" {
		kind = "user"
		memberID = strings.TrimSpace(req.Operator)
	}
	if kind == "" && memberID == "" {
		kind = "user"
		memberID = dashChannelActor
	}
	if kind != "user" && kind != "agent" {
		writeError(w, http.StatusBadRequest, "member_kind must be user or agent")
		return nil
	}
	if memberID == "" {
		writeError(w, http.StatusBadRequest, "member_id is required")
		return nil
	}
	if kind == "agent" {
		id, err := resolveAgentInTx(ctx, s.poolDirectTx(ctx), memberID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		if id == "" {
			writeNoStore(w, http.StatusBadRequest, map[string]any{
				"error": "unknown_agent", "agent": memberID,
			})
			return nil
		}
		memberID = id
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO channel_members (channel_id, member_kind, member_id, role)
		VALUES ($1, $2, $3, 'member')
		ON CONFLICT (channel_id, member_kind, member_id) DO NOTHING
	`, ch.ID, kind, memberID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE channels SET updated_at = NOW() WHERE id = $1`, ch.ID)
	updated, err := s.dashGetChannel(ctx, ch.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"channel": updated})
	return nil
}

// poolDirectTx is a tiny adapter used where a helper expects pgx.Tx but only
// a pool is handy. The gateway's pgxpool.Pool satisfies Begin, but not Tx.
// Instead of faking transactions, this is only used in read-only resolve calls
// through poolQueryRow below.
func (s *Server) poolDirectTx(ctx context.Context) pgx.Tx {
	return &singleTx{pool: s.pool, ctx: ctx}
}

// singleTx is intentionally minimal: it forwards QueryRow to the pool so the
// shared resolver can be used outside an explicit transaction. Any other Tx
// method panics if someone tries to write through it.
type singleTx struct {
	pgx.Tx
	pool interface {
		QueryRow(context.Context, string, ...any) pgx.Row
	}
	ctx context.Context
}

func (t *singleTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return t.pool.QueryRow(ctx, sql, args...)
}

func (s *Server) handleDashChannelMemberAdd(w http.ResponseWriter, r *http.Request, c *Client, ref string) error {
	return s.handleDashChannelJoin(w, r, c, ref)
}

func (s *Server) handleDashChannelMemberRemove(w http.ResponseWriter, r *http.Request, _ *Client, ref, kind, memberID string) error {
	ctx := r.Context()
	ch, err := s.dashGetChannel(ctx, ref)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if ch == nil {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "channel not found", "channel": ref})
		return nil
	}
	if kind != "user" && kind != "agent" || memberID == "" {
		writeError(w, http.StatusBadRequest, "member_kind and member_id are required")
		return nil
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM channel_members
		WHERE channel_id = $1 AND member_kind = $2 AND member_id = $3
	`, ch.ID, kind, memberID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE channels SET updated_at = NOW() WHERE id = $1`, ch.ID)
	updated, err := s.dashGetChannel(ctx, ch.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"channel": updated})
	return nil
}

func (s *Server) handleDashChannelLeave(w http.ResponseWriter, r *http.Request, c *Client, ref string) error {
	return s.handleDashChannelMemberRemove(w, r, c, ref, "user", dashChannelActor)
}

func (s *Server) handleDashChannelTimeline(w http.ResponseWriter, r *http.Request, _ *Client, ref string) error {
	ctx := r.Context()
	ch, err := s.dashGetChannel(ctx, ref)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if ch == nil {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "channel not found", "channel": ref})
		return nil
	}
	limit := parseLimit(r.URL.Query().Get("limit"), 200, 500)
	rows, err := s.pool.Query(ctx, `
		(
			SELECT 'inbox' AS kind, i.id, i.agent_id,
			       a.handle AS agent_handle, a.role AS agent_role,
			       i.from_kind, i.from_id, i.origin_channel,
			       CASE WHEN i.external_msg_id LIKE 'channel:%'
			            THEN regexp_replace(i.external_msg_id, ':[^:]+$', '')
			            ELSE i.id::text END AS message_id,
			       i.content, i.status, i.enqueued_at AS at
			FROM agent_inbox i
			LEFT JOIN agents a ON a.id = i.agent_id
			WHERE i.channel_id = $1
			ORDER BY i.enqueued_at DESC, i.id DESC
			LIMIT $2
		)
		UNION ALL
		(
			SELECT 'outbox' AS kind, o.id, o.agent_id,
			       a.handle AS agent_handle, a.role AS agent_role,
			       NULL::text AS from_kind, NULL::text AS from_id,
			       NULL::text AS origin_channel,
			       o.id::text AS message_id,
			       o.content, o.status, o.created_at AS at
			FROM agent_outbox o
			LEFT JOIN agents a ON a.id = o.agent_id
			WHERE o.channel_id = $1
			ORDER BY o.created_at DESC, o.id DESC
			LIMIT $2
		)
		ORDER BY at ASC, id ASC
	`, ch.ID, limit)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()
	items := []dashConversationItem{}
	// One operator post fans out to one inbox row per member agent. Collapse
	// those rows by their logical message_id so the channel renders a single
	// bubble; an A2A row has its own message_id and is never merged here.
	seenMessage := map[string]bool{}
	for rows.Next() {
		var x dashConversationItem
		var content []byte
		var at time.Time
		if err := rows.Scan(&x.Kind, &x.ID, &x.AgentID, &x.AgentHandle,
			&x.AgentRole, &x.FromKind, &x.FromID, &x.OriginChannel,
			&x.MessageID, &content, &x.Status, &at); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		if x.Kind == "inbox" && x.MessageID != "" {
			if seenMessage[x.MessageID] {
				continue
			}
			seenMessage[x.MessageID] = true
		}
		x.Excerpt = dashExcerpt(content, 20000)
		x.At = iso(at)
		items = append(items, x)
	}
	if err := rows.Err(); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{
		"channel_id": ch.ID,
		"items":      items,
	})
	return nil
}

type dashChannelMessageReq struct {
	Text     string `json:"text"`
	AgentID  string `json:"agent_id"`
	Operator string `json:"operator"`
}

func (s *Server) handleDashChannelMessagePost(w http.ResponseWriter, r *http.Request, _ *Client, ref string) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req dashChannelMessageReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return nil
	}
	actor := strings.TrimSpace(req.Operator)
	if actor == "" {
		actor = dashChannelActor
	}
	ctx := r.Context()
	ch, err := s.dashGetChannel(ctx, ref)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if ch == nil {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "channel not found", "channel": ref})
		return nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer tx.Rollback(ctx)

	// Sending implies membership for the single operator identity until F-5
	// supplies real users.
	if _, err := tx.Exec(ctx, `
		INSERT INTO channel_members (channel_id, member_kind, member_id, role)
		VALUES ($1, 'user', $2, 'member')
		ON CONFLICT (channel_id, member_kind, member_id) DO NOTHING
	`, ch.ID, actor); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}

	var agents []string
	if strings.TrimSpace(req.AgentID) != "" {
		id, err := resolveAgentInTx(ctx, tx, strings.TrimSpace(req.AgentID))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		if id == "" {
			writeNoStore(w, http.StatusBadRequest, map[string]any{
				"error": "unknown_agent", "agent": req.AgentID,
			})
			return nil
		}
		var member bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM channel_members
				WHERE channel_id = $1 AND member_kind = 'agent' AND member_id = $2
			)
		`, ch.ID, id).Scan(&member); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		if !member {
			writeNoStore(w, http.StatusBadRequest, map[string]any{
				"error": "agent_not_member", "agent": id,
			})
			return nil
		}
		agents = append(agents, id)
	} else {
		rows, err := tx.Query(ctx, `
			SELECT m.member_id
			FROM channel_members m
			JOIN agents a ON a.id = m.member_id
			WHERE m.channel_id = $1
			  AND m.member_kind = 'agent'
			  AND COALESCE(a.status, '') <> 'archived'
			  AND COALESCE(a.role, '') <> 'notifier'
			ORDER BY m.member_id
		`, ch.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				writeError(w, http.StatusInternalServerError, err.Error())
				return err
			}
			agents = append(agents, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
	}
	if len(agents) == 0 {
		writeNoStore(w, http.StatusBadRequest, map[string]any{
			"error": "channel has no agent members",
		})
		return nil
	}

	msgID := uuid.New().String()
	content, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	inboxIDs := make([]string, 0, len(agents))
	for _, agentID := range agents {
		var id string
		externalID := "channel:" + msgID + ":" + agentID
		if err := tx.QueryRow(ctx, `
			INSERT INTO agent_inbox
				(agent_id, from_kind, from_id, origin_channel, origin_user_id,
				 external_msg_id, content, status, channel_id)
			VALUES ($1, 'user', $2, 'dashboard', $2, $3, $4::jsonb, 'pending', $5)
			RETURNING id::text
		`, agentID, actor, externalID, content, ch.ID).Scan(&id); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		inboxIDs = append(inboxIDs, id)
	}
	if _, err := tx.Exec(ctx, `UPDATE channels SET updated_at = NOW() WHERE id = $1`, ch.ID); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	writeNoStore(w, http.StatusCreated, map[string]any{
		"id":         inboxIDs[0],
		"inbox_ids":  inboxIDs,
		"agent_ids":  agents,
		"channel_id": ch.ID,
	})
	return nil
}
