package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func testConfig(upstream string) *Config {
	u, err := url.Parse(upstream)
	if err != nil {
		panic(err)
	}
	return &Config{
		Listen:              ":0",
		Upstream:            u,
		UpstreamToken:       "mqn_test_token",
		AuthMode:            "none",
		Operators:           map[string]Operator{},
		SessionSecret:       "test-session-secret",
		IdentitySecret:      "test-identity-secret",
		SessionTTL:          time.Hour,
		CookieSecure:        false,
		APILimitPerMinute:   600,
		LoginLimitPerMinute: 60,
	}
}

func TestHealthEndpoints(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	handler := newHandler(testConfig(upstream.URL))
	for _, path := range []string{"/health", "/healthz", "/readyz"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; want %d", rec.Code, http.StatusOK)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q; want application/json", got)
			}

			var body map[string]string
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if body["slice"] != "maquinista-router" {
				t.Errorf("slice field = %q; want maquinista-router", body["slice"])
			}
			want := "ok"
			if path == "/readyz" {
				want = "ready"
			}
			if body["status"] != want {
				t.Errorf("status field = %q; want %s", body["status"], want)
			}
		})
	}
}

func TestHealthRejectsNonGET(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	req := httptest.NewRequest(http.MethodPost, "/healthz", nil)
	rec := httptest.NewRecorder()
	newHandler(cfg).ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d; want %d", rec.Code, http.StatusMethodNotAllowed)
	}
	if got := rec.Header().Get("Allow"); !strings.Contains(got, "GET") {
		t.Fatalf("Allow = %q; want GET", got)
	}
}

func TestPasswordLoginSetsSessionAndProxyInjectsBearer(t *testing.T) {
	salt, hash, err := HashPassword("correct horse battery staple", 1000)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig("http://127.0.0.1:1")
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Salt: salt, Hash: hash, Iter: 1000},
	}

	var gotAuth, gotCookie, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"from":"gateway"}`))
	}))
	defer upstream.Close()
	cfg.Upstream, _ = url.Parse(upstream.URL)
	handler := newHandler(cfg)

	// Unauthenticated requests never reach the gateway.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d; want 401", rec.Code)
	}
	if gotAuth != "" {
		t.Fatalf("unauthenticated request reached upstream")
	}

	// Wrong password is rejected.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"operator","password":"wrong"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d; want 401", rec.Code)
	}

	// Correct password sets the session cookie.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"operator","password":"correct horse battery staple"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d; want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != sessionCookieName {
		t.Fatalf("login cookies = %v; want %s", cookies, sessionCookieName)
	}

	// The proxied request swaps the browser cookie for the router's mqn_ token.
	req := httptest.NewRequest(http.MethodGet, "/api/agents?limit=5", nil)
	req.Header.Set("Cookie", cookies[0].Name+"="+cookies[0].Value)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxied status = %d; want 200", rec.Code)
	}
	if gotAuth != "Bearer mqn_test_token" {
		t.Errorf("upstream Authorization = %q; want router token", gotAuth)
	}
	if gotCookie != "" {
		t.Errorf("upstream received browser cookie %q; want stripped", gotCookie)
	}
	if gotPath != "/agents" {
		t.Errorf("upstream path = %q; want /agents (api prefix stripped)", gotPath)
	}
	if got := rec.Body.String(); !strings.Contains(got, `"from":"gateway"`) {
		t.Errorf("body = %q; want gateway body", got)
	}
}

func TestProxyStreamsSSEWithoutBuffering(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream" {
			t.Errorf("upstream SSE path = %q; want /stream", r.URL.Path)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store, no-transform")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_, _ = w.Write([]byte("event: ready\ndata: {\"channels\":[]}\n\n"))
		_ = rc.Flush()
		<-release
		_, _ = w.Write([]byte("event: agent_outbox_new\ndata: {\"payload\":\"1\"}\n\n"))
		_ = rc.Flush()
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	router := httptest.NewServer(newHandler(cfg))
	defer router.Close()

	resp, err := http.Get(router.URL+"/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q; want text/event-stream", ct)
	}

	// Read the first frame while the upstream is still holding the second.
	// If the router buffered the stream, this read would block until release
	// and the test would time out.
	first := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if !strings.Contains(line, "event: ready") {
			t.Fatalf("first frame = %q; want ready", line)
		}
	case <-time.After(2 * time.Second):
		first <- ""
		t.Fatal("first SSE frame was buffered for >2s")
	}
	release <- struct{}{}
	rest, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rest), "agent_outbox_new") {
		t.Fatalf("second SSE frame missing: %q", rest)
	}
}

// TestGateFlowThroughRouter exercises the public gate sequence against an
// upstream shaped like the gateway's canonical (prefix-free) routes.
func TestGateFlowThroughRouter(t *testing.T) {
	var mu sync.Mutex
	var saw []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		saw = append(saw, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/healthz", "/kpis":
			w.WriteHeader(http.StatusOK)
		case "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: ready\ndata: {\"status\":\"ready\"}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	router := httptest.NewServer(newHandler(cfg))
	defer router.Close()

	// Unauthenticated API request is stopped at the router.
	resp, err := http.Get(router.URL + "/api/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/healthz = %d; want 401", resp.StatusCode)
	}

	// Login, then reuse the session cookie for the gate's REST and SSE steps.
	resp, err = http.Post(router.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"operator","password":"pw"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d; want 200", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login cookies = %v", cookies)
	}
	cookie := cookies[0].Name + "=" + cookies[0].Value

	healthReq, _ := http.NewRequest(http.MethodGet, router.URL+"/api/healthz", nil)
	healthReq.Header.Set("Cookie", cookie)
	resp, err = http.DefaultClient.Do(healthReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/healthz = %d; want 200", resp.StatusCode)
	}

	// The router token must carry dashboard:read for the UI's authenticated
	// REST surface, not merely the gateway's unauthenticated probe.
	kpisReq, _ := http.NewRequest(http.MethodGet, router.URL+"/api/kpis", nil)
	kpisReq.Header.Set("Cookie", cookie)
	resp, err = http.DefaultClient.Do(kpisReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated /api/kpis = %d; want 200", resp.StatusCode)
	}

	streamReq, _ := http.NewRequest(http.MethodGet, router.URL+"/api/stream", nil)
	streamReq.Header.Set("Cookie", cookie)
	resp, err = http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "event: ready") {
		t.Fatalf("SSE body = %q; want ready frame", body)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"/healthz", "/kpis", "/stream"}
	if len(saw) != len(want) {
		t.Fatalf("upstream paths = %v; want %v", saw, want)
	}
	for i := range want {
		if saw[i] != want[i] {
			t.Fatalf("upstream paths = %v; want %v", saw, want)
		}
	}
}

func TestSessionEndpointReportsExpiryAndLogoutDropsCookie(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	handler := newHandler(cfg)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"operator","password":"pw"}`)))
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login cookies = %v; want 1", cookies)
	}
	cookie := cookies[0]

	req := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil)
	req.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("session status = %d; want 200", rec.Code)
	}
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if body["username"] != "operator" {
		t.Errorf("session username = %q; want operator", body["username"])
	}
	expires, err := time.Parse(time.RFC3339, body["expires_at"])
	if err != nil {
		t.Fatalf("session expires_at %q: %v", body["expires_at"], err)
	}
	if !expires.After(time.Now()) {
		t.Errorf("session expires_at = %s; want future", body["expires_at"])
	}

	logoutReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	logoutReq.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, logoutReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout status = %d; want 200", rec.Code)
	}
	var cleared bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.Value == "" {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("logout cookies = %v; want cleared %s", rec.Result().Cookies(), sessionCookieName)
	}

	// A replay of the old cookie must not authenticate after logout.
	replay := httptest.NewRequest(http.MethodGet, "/api/auth/session", nil)
	replay.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, replay)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed session status = %d; want 401", rec.Code)
	}
}

func TestLogoutRequiresPost(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	handler := newHandler(cfg)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/logout", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET logout status = %d; want 405", rec.Code)
	}
}

func TestHostedArtifactsProxyBypassesOperatorAuth(t *testing.T) {
	var gotPath, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts")
		_, _ = w.Write([]byte("<h1>hosted</h1>"))
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	handler := newHandler(cfg)

	req := httptest.NewRequest(http.MethodGet, "/hosted/twin-lab--atlas", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("hosted status = %d; want 200 without operator cookie", rec.Code)
	}
	if gotPath != "/hosted/twin-lab--atlas" {
		t.Errorf("upstream path = %q; want /hosted/twin-lab--atlas", gotPath)
	}
	if gotAuth != "Bearer mqn_test_token" {
		t.Errorf("upstream Authorization = %q; want router token", gotAuth)
	}
	if !strings.Contains(rec.Body.String(), "hosted") {
		t.Errorf("body = %q; want hosted bundle", rec.Body.String())
	}
}

func TestRateLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	cfg.APILimitPerMinute = 1
	handler := newHandler(cfg)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/inbox", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first status = %d; want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/inbox", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d; want 429", rec.Code)
	}
}

func TestSessionCookieTamperRejected(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	manager := NewSessionManager(cfg.SessionSecret, cfg.SessionTTL)
	token, err := manager.Mint("operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := manager.Verify(token); !ok {
		t.Fatal("minted token did not verify")
	}
	parts := strings.Split(token, ".")
	tampered := parts[0]+"."+parts[1]+"."+strings.Repeat("A", len(parts[2]))
	if _, ok := manager.Verify(tampered); ok {
		t.Fatal("tampered token verified")
	}
}

func TestIdentityModeForwardsVerifiedIdentity(t *testing.T) {
	salt, hash, err := HashPassword("correct horse battery staple", 1000)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig("http://127.0.0.1:1")
	cfg.AuthMode = "identity"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Salt: salt, Hash: hash, Iter: 1000},
	}

	var gotIdentity, gotSignature string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIdentity = r.Header.Get(identityHeaderName)
		gotSignature = r.Header.Get(identitySignatureHeaderName)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	cfg.Upstream, _ = url.Parse(upstream.URL)
	handler := newHandler(cfg)

	// Identity mode is still gated: no session reaches the gateway.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/agents", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d; want 401", rec.Code)
	}

	// The password fallback mints the same signed session.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"operator","password":"correct horse battery staple"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d; want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("login cookies = %v", cookies)
	}

	// A browser-supplied identity is stripped; the verified session identity
	// is forwarded instead.
	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.Header.Set("Cookie", cookies[0].Name+"="+cookies[0].Value)
	req.Header.Set(identityHeaderName, "spoofed")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxied status = %d; want 200", rec.Code)
	}
	if gotIdentity != "operator" {
		t.Errorf("upstream identity = %q; want verified operator", gotIdentity)
	}
	if want := signIdentity(cfg.IdentitySecret, "operator"); gotSignature != want {
		t.Errorf("upstream identity signature = %q; want %q", gotSignature, want)
	}

	// In none mode the browser cannot inject an identity either.
	cfg.AuthMode = "none"
	cfg.Operators = map[string]Operator{}
	handler = newHandler(cfg)
	req = httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.Header.Set(identityHeaderName, "spoofed")
	req.Header.Set(identitySignatureHeaderName, "spoofed-signature")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("none-mode status = %d; want 200", rec.Code)
	}
	if gotIdentity != "" || gotSignature != "" {
		t.Errorf("none-mode upstream identity = %q/%q; want none", gotIdentity, gotSignature)
	}

	// Password mode without an identity secret still authenticates, but the
	// router forwards no identity claim for the gateway to trust.
	cfg.AuthMode = "password"
	cfg.IdentitySecret = ""
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Salt: salt, Hash: hash, Iter: 1000},
	}
	handler = newHandler(cfg)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"operator","password":"correct horse battery staple"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("login without identity secret = %d; want 200", rec.Code)
	}
	cookies = rec.Result().Cookies()
	req = httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.Header.Set("Cookie", cookies[0].Name+"="+cookies[0].Value)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("password proxied status = %d; want 200", rec.Code)
	}
	if gotIdentity != "" || gotSignature != "" {
		t.Errorf("unsigned identity = %q/%q; want none", gotIdentity, gotSignature)
	}
}

func testSessionCookie(t *testing.T, srv *Server, username string) string {
	t.Helper()
	token, err := srv.sessions.Mint(username)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func proxyRequest(srv *Server, method, path, cookie string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	// Every operator shares the same pod IP: the key must not depend on it.
	req.RemoteAddr = "10.42.1.68:4321"
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: cookie})
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestRateLimitsSeparateOperatorsAndRequestClasses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"alice": {Username: "alice", Password: "pw"},
		"bob":   {Username: "bob", Password: "pw"},
	}
	cfg.APILimitPerMinute = 2
	cfg.MutationLimitPerMinute = 2
	srv := newServer(cfg)
	alice := testSessionCookie(t, srv, "alice")
	bob := testSessionCookie(t, srv, "bob")

	// Alice's polling storm exhausts only Alice's read budget.
	for i := 0; i < 2; i++ {
		if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", alice); rec.Code != http.StatusOK {
			t.Fatalf("alice read %d = %d; want 200", i, rec.Code)
		}
	}
	if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", alice); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("alice over-budget read = %d; want 429", rec.Code)
	}

	// Bob shares Alice's source IP but has an independent budget.
	if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", bob); rec.Code != http.StatusOK {
		t.Fatalf("bob read from same IP = %d; want 200", rec.Code)
	}

	// Alice's exhausted polling budget does not touch her mutation budget.
	for i := 0; i < 2; i++ {
		if rec := proxyRequest(srv, http.MethodPost, "/api/conversations", alice); rec.Code != http.StatusOK {
			t.Fatalf("alice mutation %d = %d; want 200", i, rec.Code)
		}
	}
	if rec := proxyRequest(srv, http.MethodPost, "/api/conversations", alice); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("alice over-budget mutation = %d; want 429", rec.Code)
	}

	// Bob's composer POST is independent of Alice's exhausted mutation budget.
	if rec := proxyRequest(srv, http.MethodPost, "/api/conversations", bob); rec.Code != http.StatusOK {
		t.Fatalf("bob mutation after alice storm = %d; want 200", rec.Code)
	}
}

func TestReadStormDoesNotExhaustMutationBudget(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	cfg.APILimitPerMinute = 1
	cfg.MutationLimitPerMinute = 5
	srv := newServer(cfg)
	cookie := testSessionCookie(t, srv, "operator")

	if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", cookie); rec.Code != http.StatusOK {
		t.Fatalf("first read = %d; want 200", rec.Code)
	}
	for i := 0; i < 20; i++ {
		if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", cookie); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("storm read %d = %d; want 429", i, rec.Code)
		}
	}
	if rec := proxyRequest(srv, http.MethodPost, "/api/conversations", cookie); rec.Code != http.StatusOK {
		t.Fatalf("composer POST after read storm = %d; want 200", rec.Code)
	}
}

func TestRateLimitRejectionLogsKeyAndCounter(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := testConfig(upstream.URL)
	cfg.AuthMode = "password"
	cfg.Operators = map[string]Operator{
		"operator": {Username: "operator", Password: "pw"},
	}
	cfg.APILimitPerMinute = 1
	srv := newServer(cfg)
	cookie := testSessionCookie(t, srv, "operator")

	var buf bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldWriter)

	if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", cookie); rec.Code != http.StatusOK {
		t.Fatalf("first read = %d; want 200", rec.Code)
	}
	if rec := proxyRequest(srv, http.MethodGet, "/api/inbox", cookie); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("rejected read = %d; want 429", rec.Code)
	}

	var rejectionLines []string
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if strings.Contains(line, "rate limit rejected") {
			rejectionLines = append(rejectionLines, line)
		}
	}
	if len(rejectionLines) != 1 {
		t.Fatalf("rejection log lines = %d; want exactly 1 (%q)", len(rejectionLines), buf.String())
	}
	line := rejectionLines[0]
	if !strings.Contains(line, `key="read:operator:operator"`) {
		t.Errorf("rejection line missing rate key: %q", line)
	}
	if !strings.Contains(line, "rejections=1") {
		t.Errorf("rejection line missing counter: %q", line)
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body["read_rate_limit_rejections"] != "1" {
		t.Errorf("readyz read rejection counter = %q; want 1", body["read_rate_limit_rejections"])
	}
}
