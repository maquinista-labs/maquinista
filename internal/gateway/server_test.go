package gateway

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/a2a"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// setup provisions a fresh Postgres, applies every migration, seeds one
// agent (handle "atlas") and returns the pool.
func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		if _, err := db.RunMigrations(pool); err != nil {
			return fmt.Errorf("migrations: %w", err)
		}
		return nil
	})
	mustExec(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle) VALUES
			('atlas', 's', 'wa', 'atlas'),
			('beta',  's', 'wb', 'beta')
	`)
	return pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

// harness wires a Server into an httptest.Server with one client whose
// scopes are exactly `scopes`. Returns the client token, client id and
// the test server.
func harness(t *testing.T, pool *pgxpool.Pool, scopes []string) (token string, clientID uuid.UUID, srv *httptest.Server) {
	return harnessNamed(t, pool, "hermes", scopes)
}

// harnessNamed is harness with a caller-chosen client name. Tests that stand
// up more than one client use this so the actor recorded on a decision is
// deterministic instead of the unique-name fallback below.
func harnessNamed(t *testing.T, pool *pgxpool.Pool, name string, scopes []string) (token string, clientID uuid.UUID, srv *httptest.Server) {
	t.Helper()
	ctx := context.Background()
	// Keep the default client name for the single-client tests (they assert
	// from_id/client == "hermes"), but allow a test to stand up a second
	// client with different scopes in the same fresh database.
	token, clientID, err := CreateClient(ctx, pool, name, scopes)
	if err != nil && (strings.Contains(err.Error(), "23505") || strings.Contains(err.Error(), "duplicate key")) {
		token, clientID, err = CreateClient(ctx, pool, name+"-"+uuid.NewString(), scopes)
	}
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	s := New(pool, DefaultConfig(""))
	srv = httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return token, clientID, srv
}

func doJSON(t *testing.T, method, url, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var reader *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = strings.NewReader(string(b))
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

// ────────────────────────────────────────────────────────────────────
// token plumbing

func TestTokenGenerateHashValidate(t *testing.T) {
	tok, err := GenerateToken()
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if !strings.HasPrefix(tok, TokenPrefix) || !ValidToken(tok) {
		t.Fatalf("token %q not shaped as %s<hex48>", tok, TokenPrefix)
	}
	if ValidToken(tok+"x") || ValidToken("x"+tok) || ValidToken("") {
		t.Fatal("malformed tokens accepted")
	}
	// Hash is deterministic and does not contain the plaintext.
	h1, h2 := HashToken(tok), HashToken(tok)
	if h1 != h2 || strings.Contains(h1, tok) {
		t.Fatal("hash unstable or leaks plaintext")
	}
	// Distinct tokens, distinct hashes.
	other, _ := GenerateToken()
	if HashToken(other) == h1 {
		t.Fatal("token collision")
	}
}

func TestAuthenticate_UnknownAndRevoked(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	if _, err := Authenticate(ctx, pool, "garbage"); err == nil {
		t.Fatal("garbage token accepted")
	}
	token, _, err := CreateClient(ctx, pool, "revocable", AllScopes)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := Authenticate(ctx, pool, token); err != nil {
		t.Fatalf("authenticate live token: %v", err)
	}
	if ok, _ := RevokeClient(ctx, pool, "revocable"); !ok {
		t.Fatal("revoke reported no rows")
	}
	if _, err := Authenticate(ctx, pool, token); err == nil {
		t.Fatal("revoked token still authenticates")
	}
}

// ────────────────────────────────────────────────────────────────────
// auth middleware

func TestServer_AuthGate(t *testing.T) {
	pool := setup(t)
	token, _, srv := harness(t, pool, []string{ScopeInboxWrite})
	defer pool.Close()

	// healthz is unauthenticated.
	resp, _ := doJSON(t, http.MethodGet, srv.URL+"/healthz", "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %d", resp.StatusCode)
	}

	// No token → 401.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/inbox", "", map[string]any{"agent": "atlas", "text": "hi"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d (%v)", resp.StatusCode, body)
	}
	// Bad token → 401.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/inbox", TokenPrefix+"deadbeef", map[string]any{"agent": "atlas", "text": "hi"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	// Valid token, wrong scope → 403.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/a2a/ask", token, map[string]any{"to": "atlas", "question": "?"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ask without ask:run: %d (%v)", resp.StatusCode, body)
	}
	// Unknown path → 404 (authenticated).
	resp, _ = doJSON(t, http.MethodGet, srv.URL+"/nope", token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path: %d", resp.StatusCode)
	}
}

// ────────────────────────────────────────────────────────────────────
// POST /inbox

func TestInbox_EnqueuesAndCreatesConversation(t *testing.T) {
	pool := setup(t)
	token, _, srv := harness(t, pool, []string{ScopeInboxWrite})
	defer pool.Close()
	ctx := context.Background()

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{
		"agent": "atlas", "text": "please summarize MAQ-59",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status %d: %v", resp.StatusCode, body)
	}
	if body["inserted"] != true {
		t.Fatalf("expected inserted=true, got %v", body)
	}
	convoID, _ := body["conversation_id"].(string)
	if convoID == "" {
		t.Fatal("no conversation handle returned")
	}

	// Conveyor row: origin_channel='gateway', from_kind='user', thread stamped.
	var (
		originChannel, fromKind, fromID, contentText string
		convo                                        *string
	)
	err := pool.QueryRow(ctx, `
		SELECT origin_channel, from_kind, from_id, content->>'text', conversation_id::text
		FROM agent_inbox WHERE id = $1
	`, body["inbox_id"]).Scan(&originChannel, &fromKind, &fromID, &contentText, &convo)
	if err != nil {
		t.Fatalf("inbox row: %v", err)
	}
	if originChannel != "gateway" || fromKind != "user" || fromID != "hermes" || contentText != "please summarize MAQ-59" {
		t.Fatalf("inbox row wrong: %s %s %s %q", originChannel, fromKind, fromID, contentText)
	}
	if convo == nil || *convo != convoID {
		t.Fatalf("conversation_id not stamped: %v vs %s", convo, convoID)
	}
	// Conversation: kind='external', participant = the canonical agent.
	var kind string
	var participants []string
	if err := pool.QueryRow(ctx, `
		SELECT kind, participants FROM conversations WHERE id = $1
	`, convoID).Scan(&kind, &participants); err != nil {
		t.Fatalf("conversation row: %v", err)
	}
	if kind != "external" || len(participants) != 1 || participants[0] != "atlas" {
		t.Fatalf("conversation wrong: kind=%s participants=%v", kind, participants)
	}

	// Second call with no conversation_id reuses the open conversation.
	resp, body2 := doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{
		"agent": "atlas", "text": "second message",
	})
	if resp.StatusCode != http.StatusAccepted || body2["conversation_id"] != convoID {
		t.Fatalf("conversation reuse failed: %d %v", resp.StatusCode, body2)
	}

	// Idempotency: same external_msg_id collapses.
	doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{
		"agent": "atlas", "text": "exactly once", "external_msg_id": "k1",
	})
	resp, body3 := doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{
		"agent": "atlas", "text": "exactly once", "external_msg_id": "k1",
	})
	if resp.StatusCode != http.StatusAccepted || body3["inserted"] != false {
		t.Fatalf("replay not deduped: %d %v", resp.StatusCode, body3)
	}

	// Unknown agent → 404.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{"agent": "ghost", "text": "hi"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown agent: %d", resp.StatusCode)
	}
	// Missing fields → 400.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{"agent": "atlas"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing text: %d", resp.StatusCode)
	}
	// Unknown conversation → 404.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{
		"agent": "atlas", "text": "x", "conversation_id": uuid.NewString(),
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown conversation: %d", resp.StatusCode)
	}
}

// ────────────────────────────────────────────────────────────────────
// GET /conversations/{id}[/events]

func TestEvents_PaginationCursorExact(t *testing.T) {
	pool := setup(t)
	token, _, srv := harness(t, pool, []string{ScopeEventsRead})
	defer pool.Close()

	// Seed a conversation with 5 inbox + 5 outbox rows (shared timestamps
	// on purpose: the (at, id) cursor must not skip or repeat rows).
	mustExec(t, pool, `
		INSERT INTO conversations (id, kind, participants, pending_count)
		VALUES ('11111111-1111-1111-1111-111111111111', 'external', ARRAY['atlas'], 0)
	`)
	for i := 0; i < 5; i++ {
		mustExec(t, pool, `
			INSERT INTO agent_inbox (agent_id, conversation_id, from_kind, from_id, origin_channel, external_msg_id, content, enqueued_at)
			VALUES ('atlas', '11111111-1111-1111-1111-111111111111', 'user', 'hermes', 'gateway', $1, ('{"type":"text","text":"in-' || $1 || '"}')::jsonb, ('2026-12-06 12:00:0' || $2 || '+00')::timestamptz)
		`, fmt.Sprintf("e%d", i), fmt.Sprint(i))
		mustExec(t, pool, `
			INSERT INTO agent_outbox (agent_id, conversation_id, content, created_at)
			VALUES ('atlas', '11111111-1111-1111-1111-111111111111', ('{"type":"text","text":"out-' || $1 || '"}')::jsonb, ('2026-12-06 12:00:0' || $2 || '+00')::timestamptz)
		`, fmt.Sprintf("e%d", i), fmt.Sprint(i))
	}
	conv := "11111111-1111-1111-1111-111111111111"

	// Walk every page; the (at, id) cursor must hand back exactly the
	// 10 rows, once each, in order. First page: has_more=true, cursor set.
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		url := srv.URL + "/conversations/" + conv + "/events?limit=4"
		if cursor != "" {
			url += "&since=" + cursor
		}
		resp, page := doJSON(t, http.MethodGet, url, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("events page %d: %d %v", pages+1, resp.StatusCode, page)
		}
		pages++
		evs, _ := page["events"].([]any)
		for _, ev := range evs {
			id := ev.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate event %s across pages", id)
			}
			seen[id] = true
		}
		if page["has_more"] != true {
			break
		}
		cursor, _ = page["next_cursor"].(string)
		if cursor == "" {
			t.Fatal("has_more without a cursor")
		}
		if pages > 10 {
			t.Fatal("pagination does not terminate")
		}
	}
	if len(seen) != 10 {
		t.Fatalf("cursor pagination lost rows: saw %d/10", len(seen))
	}
	if pages != 3 {
		t.Fatalf("expected 3 pages of 4, got %d", pages)
	}

	// Full read: single page, no has_more, ascending (at, id) order —
	// timestamps collide by construction, so the ordering must be exact.
	resp, all := doJSON(t, http.MethodGet, srv.URL+"/conversations/"+conv+"/events", token, nil)
	if all["has_more"] != false {
		t.Fatal("single page should not claim has_more")
	}
	allEvs := all["events"].([]any)
	if len(allEvs) != 10 {
		t.Fatalf("full page: %d events", len(allEvs))
	}
	var prevAt time.Time
	var prevID string
	ins, outs := 0, 0
	for i, ev := range allEvs {
		m := ev.(map[string]any)
		at, err := time.Parse(time.RFC3339Nano, m["at"].(string))
		if err != nil {
			t.Fatalf("event %d timestamp: %v", i, err)
		}
		if i > 0 && (at.Before(prevAt) || (at.Equal(prevAt) && m["id"].(string) < prevID)) {
			t.Fatalf("event %d out of order (at=%v id=%s, prev id=%s)", i, at, m["id"], prevID)
		}
		prevAt, prevID = at, m["id"].(string)
		switch m["kind"] {
		case "message.in":
			ins++
		case "message.out":
			outs++
		default:
			t.Fatalf("event %d unknown kind %v", i, m["kind"])
		}
	}
	if ins != 5 || outs != 5 {
		t.Fatalf("kinds wrong: in=%d out=%d", ins, outs)
	}

	// from_id surfaces on inbox rows only (outbox rows carry no from).
	var inWithFrom bool
	for _, ev := range allEvs {
		m := ev.(map[string]any)
		if m["kind"] == "message.in" {
			if m["from"] != "hermes" {
				t.Fatalf("inbox row from=%v", m["from"])
			}
			inWithFrom = true
		} else if m["from"] != nil {
			t.Fatalf("outbox row carries from=%v", m["from"])
		}
	}
	if !inWithFrom {
		t.Fatal("no inbox row found")
	}

	// Turn-end contract: stamp agents.last_turn_end_at, expect it in the payload.
	mustExec(t, pool, `UPDATE agents SET last_turn_end_at = '2026-12-06 12:05:00+00' WHERE id='atlas'`)
	resp, all2 := doJSON(t, http.MethodGet, srv.URL+"/conversations/"+conv, token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("conversation read: %d", resp.StatusCode)
	}
	cmeta := all2["conversation"].(map[string]any)
	if cmeta["turn_end_at"] == nil {
		t.Fatalf("turn_end_at missing: %v", cmeta)
	}

	// Bad id / bad cursor → 400.
	resp, _ = doJSON(t, http.MethodGet, srv.URL+"/conversations/not-a-uuid/events", token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad id: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodGet, srv.URL+"/conversations/"+conv+"/events?since=nonsense", token, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad cursor: %d", resp.StatusCode)
	}
}

// ────────────────────────────────────────────────────────────────────
// POST /a2a/ask

func TestAsk_WrapsA2A(t *testing.T) {
	pool := setup(t)
	token, _, _ := harness(t, pool, []string{ScopeAskRun})
	defer pool.Close()

	s := New(pool, DefaultConfig(""))
	// Swap the a2a seam: no live agents in this test — the endpoint is a
	// 1:1 wrapper, so a canned Reply proves the mapping.
	var gotFrom, gotTo, gotQ string
	s.ask = func(ctx context.Context, p *pgxpool.Pool, from, to, question string, timeout time.Duration) (*a2a.Reply, error) {
		gotFrom, gotTo, gotQ = from, to, question
		return &a2a.Reply{Text: "42", ConversationID: uuid.MustParse("22222222-2222-2222-2222-222222222222"), InboxID: uuid.New(), OutboxID: uuid.New()}, nil
	}
	ts := httptest.NewServer(s)
	defer ts.Close()

	resp, body := doJSON(t, http.MethodPost, ts.URL+"/a2a/ask", token, map[string]any{
		"to": "atlas", "question": "meaning of life?", "timeout_ms": 30000,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ask: %d %v", resp.StatusCode, body)
	}
	if body["answer"] != "42" || body["conversation_id"] != "22222222-2222-2222-2222-222222222222" {
		t.Fatalf("reply mapping broken: %v", body)
	}
	// `from` defaulted to the client name.
	if gotFrom != "hermes" || gotTo != "atlas" || gotQ != "meaning of life?" {
		t.Fatalf("ask passthrough wrong: from=%q to=%q q=%q", gotFrom, gotTo, gotQ)
	}

	// Unknown agent surfaces as 404 (a2a.ErrUnknownAgent passthrough).
	s2 := New(pool, DefaultConfig(""))
	s2.ask = func(ctx context.Context, p *pgxpool.Pool, from, to, question string, timeout time.Duration) (*a2a.Reply, error) {
		return nil, fmt.Errorf("resolve target: %w", a2a.ErrUnknownAgent)
	}
	ts2 := httptest.NewServer(s2)
	defer ts2.Close()
	resp, _ = doJSON(t, http.MethodPost, ts2.URL+"/a2a/ask", token, map[string]any{"to": "ghost", "question": "?"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown agent ask: %d", resp.StatusCode)
	}

	// Timeout surfaces as 504.
	s3 := New(pool, DefaultConfig(""))
	s3.ask = func(ctx context.Context, p *pgxpool.Pool, from, to, question string, timeout time.Duration) (*a2a.Reply, error) {
		return nil, a2a.ErrTimeout
	}
	ts3 := httptest.NewServer(s3)
	defer ts3.Close()
	resp, _ = doJSON(t, http.MethodPost, ts3.URL+"/a2a/ask", token, map[string]any{"to": "atlas", "question": "?"})
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("timeout ask: %d", resp.StatusCode)
	}
}

// ────────────────────────────────────────────────────────────────────
// /webhooks — registration only (P4 fires)

func TestWebhooks_RegisterListDelete(t *testing.T) {
	pool := setup(t)
	token, clientID, srv := harness(t, pool, []string{ScopeWebhooksManage})
	defer pool.Close()
	ctx := context.Background()

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/webhooks", token, map[string]any{
		"url": "https://hermes.example/callback", "events": []string{"turn_end"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %v", resp.StatusCode, body)
	}
	hookID, _ := body["id"].(string)
	if hookID == "" {
		t.Fatal("no webhook id")
	}

	// Upsert: same URL updates instead of duplicating.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/webhooks", token, map[string]any{
		"url": "https://hermes.example/callback",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("re-register: %d", resp.StatusCode)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM gateway_webhooks WHERE client_id = $1`, clientID).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("duplicate registrations: %d", count)
	}

	// List shows only this client's rows.
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/webhooks", token, nil)
	if resp.StatusCode != http.StatusOK || len(body["webhooks"].([]any)) != 1 {
		t.Fatalf("list: %d %v", resp.StatusCode, body)
	}

	// Delete then confirm gone.
	resp, _ = doJSON(t, http.MethodDelete, srv.URL+"/webhooks/"+hookID, token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	resp, _ = doJSON(t, http.MethodDelete, srv.URL+"/webhooks/"+hookID, token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("double delete: %d", resp.StatusCode)
	}

	// Bad URL → 400.
	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/webhooks", token, map[string]any{"url": "ftp://nope"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad url: %d", resp.StatusCode)
	}
}

// ────────────────────────────────────────────────────────────────────
// audit doctrine

func TestAudit_RecordsRequestNotValue(t *testing.T) {
	pool := setup(t)
	token, clientID, srv := harness(t, pool, []string{ScopeInboxWrite})
	defer pool.Close()
	ctx := context.Background()

	secretText := "SHOULD-NOT-APPEAR-IN-AUDIT"
	doJSON(t, http.MethodPost, srv.URL+"/inbox", token, map[string]any{
		"agent": "atlas", "text": secretText,
	})

	var subject []byte
	var action string
	err := pool.QueryRow(ctx, `
		SELECT action, subject FROM gateway_audit
		WHERE client_id = $1 AND ok ORDER BY at DESC LIMIT 1
	`, clientID).Scan(&action, &subject)
	if err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if action != "POST /inbox" {
		t.Fatalf("action=%q", action)
	}
	var subjMap map[string]any
	if err := json.Unmarshal(subject, &subjMap); err != nil {
		t.Fatalf("audit subject not JSON: %v", err)
	}
	if s, _ := subjMap["status"].(float64); s != 202 {
		t.Fatalf("audit status=%v", subjMap["status"])
	}
	if c, _ := subjMap["client"].(string); c != "hermes" {
		t.Fatalf("audit client=%v", subjMap["client"])
	}
	for k, v := range subjMap {
		if str, ok := v.(string); ok && strings.Contains(str, secretText) {
			t.Fatalf("audit leaks payload values in %s", k)
		}
	}
	if b, _ := json.Marshal(subjMap); strings.Contains(string(b), secretText) {
		t.Fatal("audit leaks payload values")
	}

	// Denied requests are audited too (scope enforcement is at the door).
	token2, _, err2 := CreateClient(ctx, pool, "scopeless", nil)
	if err2 != nil {
		t.Fatalf("create scopeless client: %v", err2)
	}
	srv2 := httptest.NewServer(New(pool, DefaultConfig("")))
	defer srv2.Close()
	resp, _ := doJSON(t, http.MethodPost, srv2.URL+"/inbox", token2, map[string]any{"agent": "atlas", "text": "x"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("scope denial: %d", resp.StatusCode)
	}
	var ok bool
	if err := pool.QueryRow(ctx, `
		SELECT ok FROM gateway_audit WHERE error = 'scope_denied:inbox:write' LIMIT 1
	`).Scan(&ok); err != nil || ok {
		t.Fatalf("denial not audited (err=%v ok=%v)", err, ok)
	}
}

// ────────────────────────────────────────────────────────────────────
// GET /stream — SSE passthrough proof

func TestServer_StreamSSE(t *testing.T) {
	pool := setup(t)
	token, _, srv := harness(t, pool, []string{ScopeEventsRead})
	defer pool.Close()

	// Auth is enforced before the stream opens.
	resp, _ := doJSON(t, http.MethodGet, srv.URL+"/stream", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /stream = %d; want 401", resp.StatusCode)
	}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q; want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read ready frame: %v", err)
	}
	if !strings.Contains(line, "event: ready") {
		t.Fatalf("first frame = %q; want event: ready", line)
	}
}

// fetchToken was removed: each test client mints its own token via
// CreateClient with a unique name.

func signTestIdentity(secret, identity string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(identity))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestAudit_IdentityRequiresRouterSignature(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()
	token, clientID, err := CreateClient(ctx, pool, "identity-test", []string{ScopeInboxWrite})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	const secret = "shared-identity-secret"
	cfg := DefaultConfig("")
	cfg.IdentitySecret = secret
	srv := httptest.NewServer(New(pool, cfg))
	defer srv.Close()

	post := func(identity, signature string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/inbox",
			strings.NewReader(`{"agent":"atlas","text":"hi"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if identity != "" {
			req.Header.Set(identityHeaderName, identity)
		}
		if signature != "" {
			req.Header.Set(identitySignatureHeaderName, signature)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("status = %d; want 202", resp.StatusCode)
		}
	}

	readIdentity := func() (string, bool) {
		t.Helper()
		var subject []byte
		if err := pool.QueryRow(ctx, `
			SELECT subject FROM gateway_audit
			WHERE client_id = $1 ORDER BY at DESC LIMIT 1
		`, clientID).Scan(&subject); err != nil {
			t.Fatalf("audit row: %v", err)
		}
		var subj map[string]any
		if err := json.Unmarshal(subject, &subj); err != nil {
			t.Fatalf("audit subject: %v", err)
		}
		identity, ok := subj["identity"].(string)
		return identity, ok
	}

	// A direct mqn_ caller cannot forge an unsigned identity claim.
	post("forged", "")
	if identity, ok := readIdentity(); ok {
		t.Fatalf("unsigned identity %q was audited; want ignored", identity)
	}

	// Nor can it forge one with the wrong signing key.
	post("forged", signTestIdentity("wrong-secret", "forged"))
	if identity, ok := readIdentity(); ok {
		t.Fatalf("wrongly-signed identity %q was audited; want ignored", identity)
	}

	// The router's signed identity is recorded.
	post("operator", signTestIdentity(secret, "operator"))
	if identity, ok := readIdentity(); !ok || identity != "operator" {
		t.Fatalf("audited identity = %q (present=%v); want operator", identity, ok)
	}
}
