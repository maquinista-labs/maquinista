// The router's HTTP surface: local probes + operator auth + the gateway proxy.
//
// The proxy is deliberately boring. It maps /api/* to the gateway's canonical
// paths and strips browser credentials; the router's own mqn_ token is the only
// upstream credential. SSE needs no special endpoint: FlushInterval=-1 keeps
// proxy writes unbuffered and the client sees frames as the gateway emits them.
package main

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"time"
)

type Server struct {
	cfg           *Config
	sessions      *SessionManager
	apiLimit      *RateLimiter
	mutationLimit *RateLimiter
	loginLimit    *RateLimiter
	proxy         *httputil.ReverseProxy
}

func newHandler(cfg *Config) http.Handler {
	return newServer(cfg)
}

func newServer(cfg *Config) *Server {
	mutationLimit := cfg.MutationLimitPerMinute
	if mutationLimit <= 0 {
		mutationLimit = defaultMutationLimitPerMin
	}
	return &Server{
		cfg:           cfg,
		sessions:      NewSessionManager(cfg.SessionSecret, cfg.SessionTTL),
		apiLimit:      NewRateLimiter(cfg.APILimitPerMinute, time.Minute),
		mutationLimit: NewRateLimiter(mutationLimit, time.Minute),
		loginLimit:    NewRateLimiter(cfg.LoginLimitPerMinute, time.Minute),
		proxy:         newProxy(cfg),
	}
}

func newProxy(cfg *Config) *httputil.ReverseProxy {
	p := &httputil.ReverseProxy{}
	p.Rewrite = func(pr *httputil.ProxyRequest) {
		pr.SetURL(cfg.Upstream)

		// The browser surface is /api/*; the gateway's canonical API has no
		// /api prefix. Keep the proxy mapping explicit so /api/healthz reaches
		// the gateway /healthz probe and /api/stream reaches its SSE route.
		if pr.Out.URL.Path == "/api" || strings.HasPrefix(pr.Out.URL.Path, "/api/") {
			pr.Out.URL.Path = strings.TrimPrefix(pr.Out.URL.Path, "/api")
			if pr.Out.URL.Path == "" {
				pr.Out.URL.Path = "/"
			}
			pr.Out.URL.RawPath = ""
		}

		// Browser credentials stop at the edge. The gateway speaks only mqn_.
		pr.Out.Header.Del("Cookie")
		pr.Out.Header.Del("Authorization")
		// Forward the verified operator identity when the router has one. The
		// incoming header was stripped before auth, so only the signed session
		// can populate it; the signature binds it to the shared identity
		// secret.
		if identity := pr.In.Header.Get(identityHeaderName); identity != "" {
			pr.Out.Header.Set(identityHeaderName, identity)
			pr.Out.Header.Set(identitySignatureHeaderName, pr.In.Header.Get(identitySignatureHeaderName))
		} else {
			pr.Out.Header.Del(identityHeaderName)
			pr.Out.Header.Del(identitySignatureHeaderName)
		}
		if cfg.UpstreamToken != "" {
			pr.Out.Header.Set("Authorization", "Bearer "+cfg.UpstreamToken)
		}
		pr.SetXForwarded()
	}
	// -1 flushes immediately after every write. SSE must not wait for an
	// internal buffer to fill; ordinary responses benefit too.
	p.FlushInterval = -1
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("maquinista-router: upstream %s %s: %v", r.Method, r.URL.Path, err)
		// Once the gateway has started a response (SSE in particular), appending
		// an error body would corrupt the stream. Only synthesize one when the
		// proxy failed before any headers were written.
		if w.Header().Get("Content-Type") == "" {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "upstream unavailable"})
		}
	}
	p.ModifyResponse = func(resp *http.Response) error {
		// Cloudflare may rewrite this anyway; keep the gateway's intent.
		log.Printf("maquinista-router: upstream %s %s -> %d", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode)
		return nil
	}
	return p
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The browser never gets to name an identity: only the router's verified
	// session may set this header (MAQ-383 dashboard identity mode).
	r.Header.Del(identityHeaderName)
	r.Header.Del(identitySignatureHeaderName)

	switch r.URL.Path {
	case "/health", "/healthz", "/readyz":
		s.writeHealth(w, r)
		return
	case "/api/auth/login":
		s.login(w, r)
		return
	case "/api/auth/logout":
		s.logout(w, r)
		return
	case "/api/auth/session":
		s.session(w, r)
		return
	}

	ip := clientIP(r, s.cfg.TrustedProxies)

	// Public artifact hosting seam (MAQ-382 / ADR-0012 S-1a). The gateway
	// owns the opt-in switch and returns 404 when hosting is disabled; this
	// path must not require an operator session or shared artifact URLs would
	// not be shareable. The browser's /api surface stays behind operator auth.
	if r.URL.Path == "/hosted" || strings.HasPrefix(r.URL.Path, "/hosted/") {
		key, ok := s.allowRequest(r.Method, "ip:"+ip)
		if !ok {
			s.rejectRequest(w, r, key)
			return
		}
		log.Printf("maquinista-router: %s %s hosted-artifact ip=%s", r.Method, r.URL.Path, ip)
		s.proxy.ServeHTTP(w, r)
		return
	}

	username := ""
	subject := "ip:" + ip
	if s.cfg.AuthMode == "password" || s.cfg.AuthMode == "identity" {
		user, ok := s.sessions.FromRequest(r)
		if !ok {
			// Unauthenticated API traffic still gets an IP budget so failed
			// logins cannot hammer the proxy, but it never shares the
			// authenticated operator's read/mutation keys.
			key, allowed := s.allowRequest(r.Method, "unauthenticated:"+ip)
			if !allowed {
				s.rejectRequest(w, r, key)
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		username = user
		subject = "operator:" + user
		// The gateway audits this as the request identity. Identity mode is
		// additive: password remains the credential fallback until the
		// Telegram/widget session mint is wired. The header is HMAC-signed so
		// a direct gateway caller cannot forge it with an mqn_ token alone.
		if s.cfg.IdentitySecret != "" {
			r.Header.Set(identityHeaderName, username)
			r.Header.Set(identitySignatureHeaderName, signIdentity(s.cfg.IdentitySecret, username))
		} else {
			r.Header.Del(identityHeaderName)
			r.Header.Del(identitySignatureHeaderName)
		}
	}

	key, ok := s.allowRequest(r.Method, subject)
	if !ok {
		s.rejectRequest(w, r, key)
		return
	}

	if username != "" {
		log.Printf("maquinista-router: %s %s user=%q ip=%s", r.Method, r.URL.Path, username, ip)
	} else {
		log.Printf("maquinista-router: %s %s ip=%s", r.Method, r.URL.Path, ip)
	}

	s.proxy.ServeHTTP(w, r)
}

func (s *Server) writeHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET required"})
		return
	}
	status := "ok"
	if r.URL.Path == "/readyz" {
		status = "ready"
	}
	body := map[string]string{
		"status": status,
		"slice":  "maquinista-router",
	}
	if r.URL.Path == "/readyz" {
		body["read_rate_limit_rejections"] = strconv.FormatUint(s.apiLimit.Rejections(), 10)
		body["mutation_rate_limit_rejections"] = strconv.FormatUint(s.mutationLimit.Rejections(), 10)
		body["login_rate_limit_rejections"] = strconv.FormatUint(s.loginLimit.Rejections(), 10)
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	ip := clientIP(r, s.cfg.TrustedProxies)
	key := "login:" + ip
	if !s.loginLimit.Allow(key) {
		s.logRejection(r, key, s.loginLimit)
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts; try again in a minute"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad body"})
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if body.Username == "" || body.Password == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username + password required"})
		return
	}

	op, ok := s.cfg.Operators[body.Username]
	if !ok || !verifyPassword(op, body.Password) {
		log.Printf("maquinista-router: auth.login user=%q ip=%s ok=false", body.Username, ip)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid credentials"})
		return
	}

	token, err := s.sessions.Mint(body.Username)
	if err != nil {
		log.Printf("maquinista-router: minting session: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "session mint failed"})
		return
	}
	s.sessions.SetCookie(w, token, s.cfg.CookieSecure)
	log.Printf("maquinista-router: auth.login user=%q ip=%s ok=true", body.Username, ip)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.sessions.Revoke(c.Value)
	}
	clearSessionCookie(w, s.cfg.CookieSecure)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	username, expires, ok := s.sessions.FromRequestWithExpiry(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"username":   username,
		"expires_at": expires.UTC().Format(time.RFC3339),
	})
}

func isMutation(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func (s *Server) limiterFor(method string) *RateLimiter {
	if isMutation(method) {
		return s.mutationLimit
	}
	return s.apiLimit
}

// allowRequest charges one hit to the method's budget. subject is the
// authenticated operator when available; otherwise it is an IP fallback. The
// returned key is what the rejection log records verbatim.
func (s *Server) allowRequest(method, subject string) (string, bool) {
	class := "read"
	if isMutation(method) {
		class = "mutation"
	}
	key := class + ":" + subject
	return key, s.limiterFor(method).Allow(key)
}

func (s *Server) rejectRequest(w http.ResponseWriter, r *http.Request, key string) {
	s.logRejection(r, key, s.limiterFor(r.Method))
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests"})
}

// logRejection writes exactly one line per rejected request, carrying the
// rate key, the budget's window state, and the cumulative rejection counter.
func (s *Server) logRejection(r *http.Request, key string, limiter *RateLimiter) {
	log.Printf("maquinista-router: rate limit rejected key=%q method=%s path=%s limit=%d window=%s rejections=%d",
		key, r.Method, r.URL.Path, limiter.Limit(), limiter.Window(), limiter.Rejections())
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// clientIP resolves the client from the forwarding chain only when the direct
// peer is a configured trusted proxy. It walks X-Forwarded-For from the right:
// a client-supplied leftmost value cannot spoof the rate-limit key because the
// chain is trusted hop by hop, not by its first element.
func clientIP(r *http.Request, trusted []*net.IPNet) string {
	peer := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		peer = host
	}
	peerIP := net.ParseIP(peer)
	if peerIP == nil || !ipInNets(peerIP, trusted) {
		if peer != "" {
			return peer
		}
		return "unknown"
	}

	var chain []string
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		for _, part := range strings.Split(xff, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				chain = append(chain, part)
			}
		}
	}
	chain = append(chain, peer)

	for i := len(chain) - 1; i >= 0; i-- {
		ip := net.ParseIP(chain[i])
		if ip == nil {
			continue
		}
		if !ipInNets(ip, trusted) {
			return chain[i]
		}
	}
	if len(chain) > 0 {
		return chain[0]
	}
	return peer
}

func ipInNets(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

