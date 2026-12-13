// The router's HTTP surface: local probes + operator auth + the gateway proxy.
//
// The proxy is deliberately boring. It forwards the request path/method/body
// and strips browser credentials; the router's own mqn_ token is the only
// upstream credential. SSE needs no special endpoint: FlushInterval=-1 keeps
// proxy writes unbuffered and the client sees frames as the gateway emits them.
package main

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"
)

type Server struct {
	cfg       *Config
	sessions  *SessionManager
	apiLimit  *RateLimiter
	loginLimit *RateLimiter
	proxy     *httputil.ReverseProxy
}

func newHandler(cfg *Config) http.Handler {
	return newServer(cfg)
}

func newServer(cfg *Config) *Server {
	return &Server{
		cfg:        cfg,
		sessions:   NewSessionManager(cfg.SessionSecret, cfg.SessionTTL),
		apiLimit:   NewRateLimiter(cfg.APILimitPerMinute, time.Minute),
		loginLimit: NewRateLimiter(cfg.LoginLimitPerMinute, time.Minute),
		proxy:      newProxy(cfg),
	}
}

func newProxy(cfg *Config) *httputil.ReverseProxy {
	p := &httputil.ReverseProxy{}
	p.Rewrite = func(pr *httputil.ProxyRequest) {
		pr.SetURL(cfg.Upstream)

		// Browser credentials stop at the edge. The gateway speaks only mqn_.
		pr.Out.Header.Del("Cookie")
		pr.Out.Header.Del("Authorization")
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

	ip := clientIP(r)
	if !s.apiLimit.Allow("api:"+ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests"})
		return
	}

	if s.cfg.AuthMode == "password" {
		username, ok := s.sessions.FromRequest(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		log.Printf("maquinista-router: %s %s user=%q ip=%s", r.Method, r.URL.Path, username, ip)
	} else {
		log.Printf("maquinista-router: %s %s ip=%s", r.Method, r.URL.Path, ip)
	}

	s.proxy.ServeHTTP(w, r)
}

func (s *Server) writeHealth(w http.ResponseWriter, r *http.Request) {
	status := "ok"
	if r.URL.Path == "/readyz" {
		status = "ready"
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status": status,
		"slice":  "maquinista-router",
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
		return
	}
	ip := clientIP(r)
	if !s.loginLimit.Allow("login:"+ip) {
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

func (s *Server) logout(w http.ResponseWriter, _ *http.Request) {
	clearSessionCookie(w, s.cfg.CookieSecure)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	username, ok := s.sessions.FromRequest(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"username": username})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return real
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return "unknown"
}

