package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/a2a"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
)

// askFunc is the seam over internal/a2a.AskAgent — the ask endpoint is
// a 1:1 wrapper; tests substitute a fake to stay off live agents.
type askFunc func(ctx context.Context, pool *pgxpool.Pool, from, to, question string, timeout time.Duration) (*a2a.Reply, error)

// maxEventsLimit caps one events page; clients poll with the cursor.
const maxEventsLimit = 500

// ────────────────────────────────────────────────────────────────────
// POST /inbox — scope inbox:write
//
// Body: {"agent": "<id|handle>", "text": "...",
//
//	"conversation_id": "<uuid>?" (omit → find-or-create),
//	"external_msg_id": "<client-side idempotency key>?"}
//
// Writes ONE agent_inbox row through the ordinary conveyor —
// origin_channel='gateway', from_kind='user' (from_id = client name).
// NOTIFY agent_inbox_new drives the sidecar exactly as for Telegram /
// dashboard rows; inboxecho mirrors the row to the agent's Telegram
// topic because 'gateway' ∉ ('telegram','a2a').
//
// Returns 202 {inbox_id, conversation_id, agent_id, inserted} —
// conversation_id is the stable handle the client polls afterwards.
func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request, client *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		Agent          string `json:"agent"`
		Text           string `json:"text"`
		ConversationID string `json:"conversation_id"`
		ExternalMsgID  string `json:"external_msg_id"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		s.audit(r, client, "POST /inbox", "bad_json", http.StatusBadRequest, nil)
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	subject := map[string]any{"agent": req.Agent, "conversation_id": req.ConversationID}
	if req.Text == "" || strings.TrimSpace(req.Agent) == "" {
		s.audit(r, client, "POST /inbox", "missing_fields", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, `"agent" and "text" are required`)
		return nil
	}

	ctx := r.Context()
	agentID, err := resolveAgent(ctx, s.pool, req.Agent)
	if err != nil {
		s.audit(r, client, "POST /inbox", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("resolve agent %q: %w", req.Agent, err)
	}
	if agentID == "" {
		s.audit(r, client, "POST /inbox", "unknown_agent", http.StatusNotFound, subject)
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown agent %q", req.Agent))
		return nil
	}

	// Idempotency key is scoped per client: (origin_channel='gateway',
	// external_msg_id) is UNIQUE, so two clients reusing a key cannot
	// collide and one client replaying collapses to inserted=false.
	externalID := req.ExternalMsgID
	if externalID != "" {
		externalID = client.Name + ":" + externalID
	} else {
		externalID = "gw:" + uuid.New().String()
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.audit(r, client, "POST /inbox", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	convoID, err := ensureConversation(ctx, tx, agentID, req.ConversationID)
	if err != nil {
		if errors.Is(err, errUnknownConversation) {
			s.audit(r, client, "POST /inbox", "unknown_conversation", http.StatusNotFound, subject)
			writeError(w, http.StatusNotFound, fmt.Sprintf("unknown conversation %q", req.ConversationID))
			return nil
		}
		s.audit(r, client, "POST /inbox", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("ensure conversation: %w", err)
	}

	content, _ := json.Marshal(map[string]string{"type": "text", "text": req.Text})
	inboxID, inserted, err := mailbox.EnqueueInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:        agentID,
		ConversationID: &convoID,
		FromKind:       "user",
		FromID:         client.Name,
		OriginChannel:  "gateway",
		OriginUserID:   client.Name,
		ExternalMsgID:  externalID,
		Content:        content,
	})
	if err != nil {
		s.audit(r, client, "POST /inbox", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("enqueue: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		s.audit(r, client, "POST /inbox", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("commit: %w", err)
	}

	subject["inbox_id"] = inboxID.String()
	subject["inserted"] = inserted
	s.audit(r, client, "POST /inbox", "", http.StatusAccepted, subject)
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"inbox_id":        inboxID,
		"conversation_id": convoID,
		"agent_id":        agentID,
		"inserted":        inserted,
	})
	return nil
}

// errUnknownConversation marks the conversation-missing branch of
// ensureConversation.
var errUnknownConversation = errors.New("gateway: unknown conversation")

// ensureConversation resolves the conversation handle. Explicit id →
// verify it exists (any kind: Hermes may join the thread of an existing
// conversation). Omitted → find-or-create an open kind='external'
// conversation for this single agent (mirrors a2a's ensure helper).
func ensureConversation(ctx context.Context, tx pgx.Tx, agentID, conversationID string) (uuid.UUID, error) {
	if conversationID != "" {
		parsed, err := uuid.Parse(conversationID)
		if err != nil {
			return uuid.Nil, errUnknownConversation
		}
		var existing uuid.UUID
		err = tx.QueryRow(ctx, `SELECT id FROM conversations WHERE id = $1`, parsed).Scan(&existing)
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, errUnknownConversation
		}
		if err != nil {
			return uuid.Nil, err
		}
		return existing, nil
	}

	var existing uuid.UUID
	err := tx.QueryRow(ctx, `
		SELECT id FROM conversations
		WHERE kind = 'external'
		  AND closed_at IS NULL
		  AND participants @> ARRAY[$1]::text[]
		  AND participants <@ ARRAY[$1]::text[]
		ORDER BY created_at DESC
		LIMIT 1
	`, agentID).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("lookup conversation: %w", err)
	}
	var newID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO conversations (kind, participants, pending_count)
		VALUES ('external', ARRAY[$1]::text[], 0)
		RETURNING id
	`, agentID).Scan(&newID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("insert conversation: %w", err)
	}
	return newID, nil
}

// resolveAgent resolves an id or handle to the canonical agent id,
// "" when unknown (same semantics as internal/a2a).
func resolveAgent(ctx context.Context, pool *pgxpool.Pool, token string) (string, error) {
	if strings.TrimSpace(token) == "" {
		return "", nil
	}
	var id string
	err := pool.QueryRow(ctx, `
		SELECT id FROM agents
		WHERE id = $1 OR LOWER(handle) = LOWER($1)
		LIMIT 1
	`, token).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ────────────────────────────────────────────────────────────────────
// GET /conversations/{id}[/events] — scope events:read
//
// The v1 poll surface (ADR-0015: "v1 is poll"). One merged, time-ordered
// page over the conversation's inbox + outbox rows — the exact records
// the dashboard reads. `since` is an RFC3339 cursor (the previous
// response's `cursor`), `limit` defaults to 100 (≤500).
//
// The payload also carries agents.last_turn_end_at for the
// participating agent (ADR-0008 completion contract) so the client can
// distinguish "agent still typing" from "turn ended".
func (s *Server) handleConversationGet(w http.ResponseWriter, r *http.Request, client *Client) error {
	return s.serveEvents(w, r, client, pathID(r.URL.Path, "/conversations/"))
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, client *Client) error {
	return s.serveEvents(w, r, client, pathID(r.URL.Path, "/conversations/"))
}

type conversationEvent struct {
	Kind    string    `json:"kind"` // message.in | message.out
	ID      string    `json:"id"`
	AgentID string    `json:"agent_id"`
	From    string    `json:"from,omitempty"` // inbox rows only
	Text    string    `json:"text,omitempty"`
	Status  string    `json:"status,omitempty"`
	At      time.Time `json:"at"`
}

// encodeCursor / decodeCursor — the poll cursor is the row-value
// position (at, id) of the last event returned, opaque to the client.
// Row-value comparison in SQL makes pagination exact even when rows
// share a timestamp: nothing is skipped and nothing is re-served.
func encodeCursor(at time.Time, id string) string {
	return at.UTC().Format(time.RFC3339Nano) + "|" + id
}

func decodeCursor(s string) (time.Time, string, error) {
	atStr, idStr, ok := strings.Cut(s, "|")
	if !ok {
		return time.Time{}, "", fmt.Errorf("bad cursor")
	}
	t, err := time.Parse(time.RFC3339Nano, atStr)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("bad cursor timestamp")
	}
	return t, idStr, nil
}

func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, client *Client, convID string) error {
	subject := map[string]any{"conversation_id": convID}
	conversationID, err := uuid.Parse(convID)
	if err != nil {
		s.audit(r, client, "GET conversation", "bad_id", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, "conversation id must be a UUID")
		return nil
	}
	q := r.URL.Query()
	limit := 100
	if v := q.Get("limit"); v != "" {
		limit, err = strconv.Atoi(v)
		if err != nil || limit <= 0 {
			s.audit(r, client, "GET conversation", "bad_limit", http.StatusBadRequest, subject)
			writeError(w, http.StatusBadRequest, `"limit" must be a positive integer`)
			return nil
		}
		limit = min(limit, maxEventsLimit)
	}
	sinceAt := time.Time{}
	sinceID := ""
	if v := q.Get("since"); v != "" {
		sinceAt, sinceID, err = decodeCursor(v)
		if err != nil {
			s.audit(r, client, "GET conversation", "bad_since", http.StatusBadRequest, subject)
			writeError(w, http.StatusBadRequest, `"since" must be a cursor returned by a previous call`)
			return nil
		}
	}

	rows, err := s.pool.Query(r.Context(), `
		SELECT kind, id, agent_id, from_id, content, status, at FROM (
			SELECT 'message.in' AS kind, id::text, agent_id, from_id, content,
			       status, enqueued_at AS at
			FROM agent_inbox
			WHERE conversation_id = $1
			UNION ALL
			SELECT 'message.out', id::text, agent_id, NULL, content,
			       status, created_at
			FROM agent_outbox
			WHERE conversation_id = $1
		) m
		WHERE ($2::timestamptz IS NULL OR (at, id) > ($2::timestamptz, $3::text))
		ORDER BY at ASC, id ASC
		LIMIT $4
	`, conversationID, nullableTime(sinceAt), nullableID(sinceID), limit+1) // +1 → has-more probe
	if err != nil {
		s.audit(r, client, "GET conversation", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("events query: %w", err)
	}
	defer rows.Close()

	events := []conversationEvent{}
	for rows.Next() {
		var ev conversationEvent
		var fromID, status *string
		var content []byte
		if err := rows.Scan(&ev.Kind, &ev.ID, &ev.AgentID, &fromID, &content, &status, &ev.At); err != nil {
			s.audit(r, client, "GET conversation", "db_error", http.StatusInternalServerError, subject)
			writeError(w, http.StatusInternalServerError, "internal error")
			return fmt.Errorf("events scan: %w", err)
		}
		if fromID != nil {
			ev.From = *fromID
		}
		if status != nil {
			ev.Status = *status
		}
		ev.Text = textFromContent(content)
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		s.audit(r, client, "GET conversation", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("events rows: %w", err)
	}

	// The last row of a full page is the has-more probe: drop it and
	// advance the cursor to the last event actually RETURNED. Row-value
	// (at, id) comparison keeps the next page exact — no skips, no dupes.
	hasMore := len(events) > limit
	if hasMore {
		events = events[:limit]
	}
	var nextCursor string
	if len(events) > 0 {
		last := events[len(events)-1]
		nextCursor = encodeCursor(last.At, last.ID)
	}

	// Conversation liveness + turn-end contract (ADR-0008), best-effort.
	var closedAt *time.Time
	var turnEndAt *time.Time
	_ = s.pool.QueryRow(r.Context(), `
		SELECT c.closed_at,
		       (SELECT MAX(last_turn_end_at) FROM agents
		        WHERE id = ANY(c.participants))
		FROM conversations c WHERE c.id = $1
	`, conversationID).Scan(&closedAt, &turnEndAt)

	// The dashboard (and any UI client) reads the same conversation through
	// the flat inbox/outbox projection instead of the event envelope. It is
	// a second view over the same rows — no extra business logic.
	items, err := s.conversationItems(r.Context(), conversationID, 100)
	if err != nil {
		s.audit(r, client, "GET conversation", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("conversation items: %w", err)
	}

	subject["events"] = len(events)
	s.audit(r, client, "GET conversation", "", http.StatusOK, subject)
	writeJSON(w, map[string]any{
		"conversation": map[string]any{
			"id":          conversationID,
			"closed_at":   closedAt,
			"turn_end_at": turnEndAt,
		},
		"events":      events,
		"items":       items,
		"has_more":    hasMore,
		"next_cursor": nextCursor,
	})
	return nil
}

// ────────────────────────────────────────────────────────────────────
// GET /stream — scope events:read
//
// Transport-level SSE endpoint used by the UI edge to prove and maintain a
// long-lived stream through the router. It emits one `ready` frame and then a
// comment keepalive every 15s; conversation data remains on the poll surface
// in v1. No server write timeout is set (newHTTPServer only bounds headers).
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request, client *Client) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	s.audit(r, client, "GET /stream", "", http.StatusOK, nil)
	if _, err := io.WriteString(w, "event: ready\ndata: {\"status\":\"ready\"}\n\n"); err != nil {
		return nil
	}
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil {
		return nil
	}

	// The UI's live-update path multiplexes pg NOTIFY channels over this one
	// SSE connection. That is transport, not business logic: the gateway
	// listens and forwards the same channels the old Next.js handler did.
	// The dedicated connection prevents a LISTEN session from occupying a
	// pooled query connection; it is released (after UNLISTEN) on disconnect.
	channels := []string{
		"agent_inbox_new", "agent_outbox_new", "channel_delivery_new",
		"agent_stop", "tool_event", "agent_status", "agent_turn_cost_new",
		"task_events", "scheduled_jobs_change", "webhook_handlers_change",
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	notifications := make(chan *pgconn.Notification, 64)
	// Open a dedicated raw connection instead of checking one out of the
	// pool. An SSE client lives for minutes or hours; holding a pooled member
	// that long would starve every other gateway query once a handful of
	// dashboard tabs are open.
	if conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig); err == nil {
		allListening := true
		for _, ch := range channels {
			if _, err := conn.Exec(ctx, "LISTEN "+ch); err != nil {
				allListening = false
				break
			}
		}
		var listenerDone chan struct{}
		if allListening {
			listenerDone = make(chan struct{})
			go func() {
				defer close(listenerDone)
				for {
					n, err := conn.WaitForNotification(ctx)
					if err != nil {
						return
					}
					select {
					case notifications <- n:
					case <-ctx.Done():
						return
					}
				}
			}()
		}
		defer func() {
			cancel()
			if listenerDone != nil {
				<-listenerDone // no concurrent use of the LISTEN connection
			}
			uctx, ucancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer ucancel()
			for _, ch := range channels {
				_, _ = conn.Exec(uctx, "UNLISTEN "+ch)
			}
			_ = conn.Close(uctx)
		}()
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	healthTick := time.NewTicker(5 * time.Second)
	defer healthTick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case n := <-notifications:
			body, _ := json.Marshal(map[string]string{"payload": n.Payload})
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\nid: %d\n\n",
				n.Channel, body, time.Now().UnixMilli()); err != nil {
				return nil
			}
			if err := rc.Flush(); err != nil {
				return nil
			}
		case <-healthTick.C:
			if _, err := fmt.Fprintf(w, "event: dash.health_tick\ndata: {\"at\":%d}\n\n", time.Now().UnixMilli()); err != nil {
				return nil
			}
			if err := rc.Flush(); err != nil {
				return nil
			}
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return nil
			}
			if err := rc.Flush(); err != nil {
				return nil
			}
		}
	}
}

// textFromContent extracts the human text from a mailbox content JSONB
// ({type:"text",text:...} or {parts:[{type:"text",text:...}]}).
func textFromContent(content []byte) string {
	var body struct {
		Text  string `json:"text"`
		Parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"parts"`
	}
	_ = json.Unmarshal(content, &body)
	if body.Text != "" {
		return body.Text
	}
	var sb strings.Builder
	for _, p := range body.Parts {
		if p.Type == "text" && p.Text != "" {
			sb.WriteString(p.Text)
			sb.WriteString("\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// ────────────────────────────────────────────────────────────────────
// POST /a2a/ask — scope ask:run
//
// Thin synchronous wrapper over internal/a2a.AskAgent. Body:
// {"to": "<agent>", "question": "...", "from"?: "<label>",
//
//	"timeout_ms"?: n}. `from` defaults to the client name (Hermes is not
//
// an agent; the label lands on the inbox row's from_id for audit).
func (s *Server) handleAsk(w http.ResponseWriter, r *http.Request, client *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Question  string `json:"question"`
		TimeoutMs int64  `json:"timeout_ms"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		s.audit(r, client, "POST /a2a/ask", "bad_json", http.StatusBadRequest, nil)
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	subject := map[string]any{"to": req.To, "from": req.From}
	if req.Question == "" || strings.TrimSpace(req.To) == "" {
		s.audit(r, client, "POST /a2a/ask", "missing_fields", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, `"to" and "question" are required`)
		return nil
	}
	from := req.From
	if strings.TrimSpace(from) == "" {
		from = client.Name
	}
	timeout := time.Duration(req.TimeoutMs) * time.Millisecond

	subject["timeout_ms"] = req.TimeoutMs
	rep, err := s.ask(r.Context(), s.pool, from, req.To, req.Question, timeout)
	if err != nil {
		if errors.Is(err, a2a.ErrTimeout) {
			s.audit(r, client, "POST /a2a/ask", "timeout", http.StatusGatewayTimeout, subject)
			writeError(w, http.StatusGatewayTimeout, "agent did not reply within the timeout")
			return nil
		}
		if errors.Is(err, a2a.ErrUnknownAgent) {
			s.audit(r, client, "POST /a2a/ask", "unknown_agent", http.StatusNotFound, subject)
			writeError(w, http.StatusNotFound, fmt.Sprintf("unknown agent %q", req.To))
			return nil
		}
		if errors.Is(err, a2a.ErrLoopGuardTripped) {
			s.audit(r, client, "POST /a2a/ask", "loop_guard_tripped", http.StatusTooManyRequests, subject)
			writeError(w, http.StatusTooManyRequests, "a2a loop guard tripped: consecutive pair message cap reached")
			return nil
		}
		s.audit(r, client, "POST /a2a/ask", "ask_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("ask: %w", err)
	}

	subject["conversation_id"] = rep.ConversationID.String()
	s.audit(r, client, "POST /a2a/ask", "", http.StatusOK, subject)
	writeJSON(w, map[string]any{
		"answer":          rep.Text,
		"conversation_id": rep.ConversationID,
		"outbox_id":       rep.OutboxID,
		"inbox_id":        rep.InboxID,
	})
	return nil
}

// readBody reads and bounds the request body. Returns (nil, false)
// after writing the error response.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			if !dashHandlerAudits(r) {
				s.audit(r, nil, r.Method+" "+r.URL.Path, "body_too_large", http.StatusRequestEntityTooLarge, nil)
			}
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return nil, false
		}
		if !dashHandlerAudits(r) {
			s.audit(r, nil, r.Method+" "+r.URL.Path, "body_read", http.StatusBadRequest, nil)
		}
		writeError(w, http.StatusBadRequest, "could not read request body")
		return nil, false
	}
	return body, true
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func nullableID(s string) *uuid.UUID {
	if s == "" {
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil
	}
	return &id
}

// pathID extracts the {id} segment after prefix ("…/{id}[/suffix]").
func pathID(path, prefix string) string {
	rest := strings.TrimPrefix(path, prefix)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// ────────────────────────────────────────────────────────────────────
// /webhooks — scope webhooks:manage — REGISTRATION ONLY
//
// ADR-0015 §webhooks (decided 01/12): v1 ships poll; the signed
// maquinista→client push fires at P4 together with the web channels.
// These endpoints persist the callback registration so it survives
// until the P4 receiver lands; nothing consumes the table yet.
//
//	POST   /webhooks      {"url": "...", "events"?: ["turn_end", …]}
//	GET    /webhooks      list the calling client's registrations
//	DELETE /webhooks/{id} remove one registration
type webhookRow struct {
	ID        uuid.UUID `json:"id"`
	URL       string    `json:"url"`
	Events    []string  `json:"events"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) handleWebhookRegister(w http.ResponseWriter, r *http.Request, client *Client) error {
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	var req struct {
		URL    string   `json:"url"`
		Events []string `json:"events"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		s.audit(r, client, "POST /webhooks", "bad_json", http.StatusBadRequest, nil)
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return nil
	}
	subject := map[string]any{"url": req.URL}
	if !strings.HasPrefix(req.URL, "https://") && !strings.HasPrefix(req.URL, "http://") {
		s.audit(r, client, "POST /webhooks", "bad_url", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, `"url" must be an http(s) URL`)
		return nil
	}
	if len(req.Events) == 0 {
		req.Events = []string{"turn_end"}
	}
	if len(req.Events) > 16 {
		s.audit(r, client, "POST /webhooks", "too_many_events", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, `"events" accepts at most 16 entries`)
		return nil
	}

	var id uuid.UUID
	err := s.pool.QueryRow(r.Context(), `
		INSERT INTO gateway_webhooks (client_id, url, events)
		VALUES ($1, $2, $3::text[])
		ON CONFLICT (client_id, url) DO UPDATE
		    SET events = EXCLUDED.events, enabled = TRUE
		RETURNING id
	`, client.ID, req.URL, req.Events).Scan(&id)
	if err != nil {
		s.audit(r, client, "POST /webhooks", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("register webhook: %w", err)
	}

	subject["webhook_id"] = id.String()
	s.audit(r, client, "POST /webhooks", "", http.StatusCreated, subject)
	writeJSONStatus(w, http.StatusCreated, map[string]any{
		"id":     id,
		"url":    req.URL,
		"events": req.Events,
		"note":   "registered; signed push fires at P4 (ADR-0015) — poll GET /conversations/{id}/events until then",
	})
	return nil
}

func (s *Server) handleWebhookList(w http.ResponseWriter, r *http.Request, client *Client) error {
	rows, err := s.pool.Query(r.Context(), `
		SELECT id, url, events, enabled, created_at
		FROM gateway_webhooks
		WHERE client_id = $1
		ORDER BY created_at
	`, client.ID)
	if err != nil {
		s.audit(r, client, "GET /webhooks", "db_error", http.StatusInternalServerError, nil)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("list webhooks: %w", err)
	}
	defer rows.Close()
	out := []webhookRow{}
	for rows.Next() {
		var h webhookRow
		if err := rows.Scan(&h.ID, &h.URL, &h.Events, &h.Enabled, &h.CreatedAt); err != nil {
			s.audit(r, client, "GET /webhooks", "db_error", http.StatusInternalServerError, nil)
			writeError(w, http.StatusInternalServerError, "internal error")
			return err
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		s.audit(r, client, "GET /webhooks", "db_error", http.StatusInternalServerError, nil)
		writeError(w, http.StatusInternalServerError, "internal error")
		return err
	}
	s.audit(r, client, "GET /webhooks", "", http.StatusOK, map[string]any{"count": len(out)})
	writeJSON(w, map[string]any{"webhooks": out})
	return nil
}

func (s *Server) handleWebhookDelete(w http.ResponseWriter, r *http.Request, client *Client) error {
	id, err := uuid.Parse(pathID(r.URL.Path, "/webhooks/"))
	subject := map[string]any{"webhook_id": pathID(r.URL.Path, "/webhooks/")}
	if err != nil {
		s.audit(r, client, "DELETE /webhooks", "bad_id", http.StatusBadRequest, subject)
		writeError(w, http.StatusBadRequest, "webhook id must be a UUID")
		return nil
	}
	tag, err := s.pool.Exec(r.Context(), `
		DELETE FROM gateway_webhooks WHERE id = $1 AND client_id = $2
	`, id, client.ID)
	if err != nil {
		s.audit(r, client, "DELETE /webhooks", "db_error", http.StatusInternalServerError, subject)
		writeError(w, http.StatusInternalServerError, "internal error")
		return fmt.Errorf("delete webhook: %w", err)
	}
	if tag.RowsAffected() == 0 {
		s.audit(r, client, "DELETE /webhooks", "unknown_webhook", http.StatusNotFound, subject)
		writeError(w, http.StatusNotFound, "no such webhook for this client")
		return nil
	}
	s.audit(r, client, "DELETE /webhooks", "", http.StatusOK, subject)
	writeJSON(w, map[string]any{"deleted": id})
	return nil
}

// writeJSONStatus writes a JSON body with a non-200 status.
func writeJSONStatus(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
