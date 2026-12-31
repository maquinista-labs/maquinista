package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/a2a"
	"github.com/maquinista-labs/maquinista/internal/artifact"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

const (
	identityHeaderName          = "X-Maquinista-Identity"
	identitySignatureHeaderName = "X-Maquinista-Identity-Signature"
)

// Config bundles the server knobs.
type Config struct {
	// Addr is the listen address ("host:port"). Default ":8901" —
	// same loopback discipline as the dashboard (8900). TLS terminates
	// in front of the gateway (tailscale/tunnel) in the house topology.
	Addr string
	// MaxBody bounds every request body. Default 1 MiB.
	MaxBody int64
	// Now overrides the clock (tests).
	Now func() time.Time
	// IdentitySecret is the shared HMAC key the router uses to sign the
	// verified operator identity. An unsigned identity header is advisory at
	// best and is never written to the audit log.
	IdentitySecret string
	// OperatorActions carries the process's wired approve/force-approve arms
	// for the shared MAQ-445 executor (the daemon supplies provider + gh so
	// dashboard actions behave like the Telegram approve path). A zero value
	// falls back to the guarded DB defaults.
	OperatorActions pipeline.OperatorActionDeps
	// KillLeg force-kills the substrate instance behind an agent row before
	// dashRespawn clears its handle (MAQ-463). The argument is the canonical
	// agents.instance_ref ("<backend>:<id>"); the cmd layer resolves it
	// through the sandbox provider so VM instance ids go through Destroyer
	// instead of a silent tmux kill-window. nil leaves the handle untouched
	// (tests / no provider); the reconcile tick still owns recovery.
	KillLeg func(agentID, instanceRef string) error
	// TranscriptCapture is the ADR-0032 host-side capture hook. The cmd
	// layer wires it to transcriptcapture.CaptureAgent; nil (tests / flag
	// off) makes stop/archive transitions skip capture. The monitor sweep
	// remains the backstop.
	TranscriptCapture func(ctx context.Context, agentID, reason string) error
}

// DefaultConfig returns production defaults.
func DefaultConfig(addr string) Config {
	return Config{Addr: addr, MaxBody: 1 << 20, Now: time.Now}
}

// Server is the gateway HTTP handler. Stateless besides the pool —
// per-client state (tokens, webhooks) lives in Postgres.
type Server struct {
	pool *pgxpool.Pool
	cfg  Config
	// ask is the internal/a2a.AskAgent seam (tests substitute a fake
	// so the ask path never touches a live agent).
	ask askFunc
	// decide is the human-decision seam over pipeline.ApplyDecision
	// (MAQ-433). New wires the production implementation; tests may
	// substitute a fake.
	decide DecisionFunc
}

// New constructs a Server.
func New(pool *pgxpool.Pool, cfg Config) *Server {
	if cfg.Addr == "" {
		cfg.Addr = ":8901"
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = 1 << 20
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{pool: pool, cfg: cfg, ask: a2a.AskAgent, decide: defaultDecision(pool)}
}

// ServeHTTP routes the v1 surface. Everything unauthenticated except
// /healthz 401s at the door.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// /dashboard/* and /api/* are aliases for the canonical prefix-free
	// surface. The router strips /api before proxying; /dashboard makes the
	// UI-facing contract explicit; and accepting /api directly keeps a
	// gateway-first UI/client working without a rewriting proxy.
	for _, prefix := range []string{"/dashboard", "/api"} {
		if norm, ok := strings.CutPrefix(r.URL.Path, prefix); ok && (norm == "" || norm[0] == '/') {
			if norm == "" {
				norm = "/"
			}
			r.URL.Path = norm
			break
		}
	}

	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	}

	// Hosting seam (MAQ-382): unauthenticated ONLY when the switch is
	// explicitly enabled. Disabled keeps the viewer as the product and makes
	// the forecast URL stub a 404, never a silent public route.
	if isHostedPath(r.URL.Path) {
		if !artifact.HostingEnabledFromEnv() {
			writeError(w, http.StatusNotFound, "artifact hosting is disabled")
			return
		}
		s.serveHosted(w, r)
		return
	}

	client, action := s.authenticate(w, r)
	if client == nil {
		return // authenticate already wrote 401 + audited
	}

	// Human decision surface (MAQ-433): approve/reject/resume/cancel on a
	// parked task, with its own decisions:write scope. Thin wrapper over the
	// same pipeline transition arms the Telegram card and CLI use.
	if s.routeDecision(w, r, client, action) {
		return
	}

	// Dashboard REST surface (MAQ-87). It mirrors the former Next.js
	// /api routes one-for-one; /conversations/{id} is served below by the
	// existing events handler, which also carries the dashboard's items.
	if s.routeDashboard(w, r, client, action) {
		return
	}

	// Conversation read paths share the events:read scope and the same
	// underlying query; /events is the poll form, /conversations/{id}
	// the convenience read.
	isEvents, isConvRead := false, false
	if rest, ok := strings.CutPrefix(r.URL.Path, "/conversations/"); ok && rest != "" {
		id, suffix, hasSuffix := strings.Cut(rest, "/")
		if !hasSuffix && id != "" {
			isConvRead = true
		} else if id != "" && suffix == "events" {
			isEvents = true
		}
	}

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/inbox":
		s.requireScope(w, r, client, action, ScopeInboxWrite, s.handleInbox)
	case r.Method == http.MethodGet && isConvRead:
		s.requireAnyScope(w, r, client, action, []string{ScopeEventsRead, ScopeDashboardRead}, s.handleConversationGet)
	case r.Method == http.MethodGet && isEvents:
		s.requireAnyScope(w, r, client, action, []string{ScopeEventsRead, ScopeDashboardRead}, s.handleEvents)
	case r.Method == http.MethodGet && r.URL.Path == "/stream":
		s.requireAnyScope(w, r, client, action, []string{ScopeEventsRead, ScopeDashboardRead}, s.handleStream)
	case r.Method == http.MethodPost && r.URL.Path == "/a2a/ask":
		s.requireScope(w, r, client, action, ScopeAskRun, s.handleAsk)
	case r.Method == http.MethodPost && r.URL.Path == "/webhooks":
		s.requireScope(w, r, client, action, ScopeWebhooksManage, s.handleWebhookRegister)
	case r.Method == http.MethodGet && r.URL.Path == "/webhooks":
		s.requireScope(w, r, client, action, ScopeWebhooksManage, s.handleWebhookList)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/webhooks/"):
		s.requireScope(w, r, client, action, ScopeWebhooksManage, s.handleWebhookDelete)
	default:
		s.audit(r, client, action, "not_found", http.StatusNotFound, nil)
		writeError(w, http.StatusNotFound, "not found")
	}
}

// authenticate extracts the Bearer token, resolves the client and
// computes the audit action ("<METHOD> <path>"). On failure it writes
// 401, audits, and returns nil.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (*Client, string) {
	action := r.Method + " " + r.URL.Path
	token := bearerToken(r)
	if token == "" {
		s.audit(r, nil, action, "missing_token", http.StatusUnauthorized, nil)
		w.Header().Set("WWW-Authenticate", `Bearer realm="maquinista-gateway"`)
		writeError(w, http.StatusUnauthorized, "missing bearer token")
		return nil, action
	}
	client, err := Authenticate(r.Context(), s.pool, token)
	if err != nil {
		if errors.Is(err, ErrUnknownToken) {
			s.audit(r, nil, action, "unknown_token", http.StatusUnauthorized, nil)
			writeError(w, http.StatusUnauthorized, "invalid token")
			return nil, action
		}
		log.Printf("gateway: auth lookup: %v", err)
		s.audit(r, nil, action, "auth_error", http.StatusInternalServerError, nil)
		writeError(w, http.StatusInternalServerError, "internal error")
		return nil, action
	}
	return client, action
}

// bearerToken parses "Authorization: Bearer mqn_…" (case-insensitive scheme).
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	scheme, rest, _ := strings.Cut(h, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(rest)
}

// requireScope enforces scope then runs the handler. 403s are audited.
func (s *Server) requireScope(w http.ResponseWriter, r *http.Request, client *Client, action, scope string, h func(http.ResponseWriter, *http.Request, *Client) error) {
	s.requireAnyScope(w, r, client, action, []string{scope}, h)
}

// requireAnyScope accepts any one of scopes. It exists for routes shared by
// the external surface and the dashboard surface (notably /stream, which the
// router reaches with dashboard:read while Hermes uses events:read).
func (s *Server) requireAnyScope(w http.ResponseWriter, r *http.Request, client *Client, action string, scopes []string, h func(http.ResponseWriter, *http.Request, *Client) error) {
	allowed := false
	for _, scope := range scopes {
		if clientHasScope(r.Context(), s.pool, client.ID, scope) {
			allowed = true
			break
		}
	}
	if !allowed {
		s.audit(r, client, action, "scope_denied:"+strings.Join(scopes, "|"), http.StatusForbidden, nil)
		writeError(w, http.StatusForbidden, "missing scope "+strings.Join(scopes, " or "))
		return
	}
	if err := h(w, r, client); err != nil {
		// Handler already wrote the status; log server-side only.
		log.Printf("gateway: %s %s (client=%s): %v", r.Method, r.URL.Path, client.Name, err)
	}
}

// clientHasScope reads the client's LIVE scope set (the row is
// re-read on every request: a revoke takes effect immediately, and a
// deleted row fails closed → 403). A DB error also fails closed —
// the handlers need the pool anyway, so an unreachable DB yields 403
// before any state is touched.
func clientHasScope(ctx context.Context, pool *pgxpool.Pool, clientID uuid.UUID, scope string) bool {
	var ok bool
	err := pool.QueryRow(ctx, `
		SELECT $2 = ANY(scopes) FROM gateway_clients
		WHERE id = $1 AND revoked_at IS NULL
	`, clientID, scope).Scan(&ok)
	if err != nil {
		log.Printf("gateway: scope check (fail closed): %v", err)
		return false
	}
	return ok
}

// ────────────────────────────────────────────────────────────────────

// writeError writes the JSON error protocol: {"error": "…"} + status.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeJSON writes a 200 JSON body.
func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

// audit records one request decision. The subject carries ids and
// shape — never payload values (ADR-0011: audit the request, not the
// value). Audit failures are logged, never surfaced to the client.
func (s *Server) audit(r *http.Request, client *Client, action, errText string, status int, subject map[string]any) {
	if subject == nil {
		subject = map[string]any{}
	}
	subject["status"] = status
	subject["path"] = r.URL.Path
	subject["method"] = r.Method
	// The router signs the verified dashboard identity with a dedicated
	// shared secret (MAQ-383). Without a valid HMAC the header is just a
	// caller-supplied claim and is deliberately ignored.
	if identity := s.verifiedIdentity(r); identity != "" {
		subject["identity"] = identity
	}
	var clientID *string
	if client != nil {
		id := client.ID.String()
		clientID = &id
		subject["client"] = client.Name
	}
	ip := clientIP(r)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := s.pool.Exec(ctx, `
		INSERT INTO gateway_audit (client_id, action, subject, ok, error, ip, ua)
		VALUES ($1, $2, $3::jsonb, $4, NULLIF($5,''), NULLIF($6,'')::inet, NULLIF($7,''))
	`, clientID, action, marshalSubject(subject), status < 400, errText, ip, r.UserAgent())
	if err != nil {
		log.Printf("gateway: audit write failed: %v", err)
	}
}

func marshalSubject(v map[string]any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// verifiedIdentity returns the router-attested identity only when the value
// carries a valid HMAC-SHA256 signature made with the shared identity secret.
// A direct gateway caller holding an mqn_ token cannot forge an operator
// identity without also holding that separate secret.
func (s *Server) verifiedIdentity(r *http.Request) string {
	identity := strings.TrimSpace(r.Header.Get(identityHeaderName))
	if identity == "" || s.cfg.IdentitySecret == "" {
		return ""
	}
	sig, err := hex.DecodeString(strings.TrimSpace(r.Header.Get(identitySignatureHeaderName)))
	if err != nil || len(sig) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(s.cfg.IdentitySecret))
	_, _ = mac.Write([]byte(identity))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return ""
	}
	return identity
}

// clientIP takes the last-hop address (X-Forwarded-For first value when
// present — the tunnel/proxy in front of the gateway sets it).
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			return strings.TrimSpace(first)
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := splitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func splitHostPort(addr string) (string, string, error) {
	i := strings.LastIndexByte(addr, ':')
	if i < 0 {
		return "", "", fmt.Errorf("no port in %q", addr)
	}
	return addr[:i], addr[i+1:], nil
}

// Run binds cfg.Addr and blocks until ctx is cancelled.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	srv := newHTTPServer(pool, cfg)
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newHTTPServer(pool *pgxpool.Pool, cfg Config) *http.Server {
	return &http.Server{Addr: cfg.Addr, Handler: New(pool, cfg), ReadHeaderTimeout: 10 * time.Second}
}
