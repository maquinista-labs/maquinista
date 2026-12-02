package egress

// Tests for the guest-facing egress proxy. Every case drives the proxy the way
// the Firecracker guest does — through a real HTTP client configured with
// http.ProxyURL, i.e. the client actually uses the proxy — never by calling
// ServeHTTP directly: the CONNECT path hijacks the underlying connection, a
// contract only a live server can honor. A few cases (CONNECT tunneling, the
// forbidden absolute-form https request, guest Proxy-Authorization) go over a
// raw socket instead of Go's http.Client, because the stdlib client cannot
// express those guest behaviors; that is still a real client against a live
// proxy port, exactly what curl does on the box.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testAgentID = "agent-under-test"
	credRefA    = "gh"  // credential_ref of host A in the redirect scenarios
	credRefB    = "gh2" // credential_ref of host B in the redirect scenarios

	upstreamBody = "upstream-body"
	redirectBody = "from-b-body"
)

// ---------------------------------------------------------------- fakes ----

// fakeStore is an in-memory Store: a fixed rule slice plus failure seams, with
// every InsertAudit call recorded so tests can assert the EXACT audit rows.
type fakeStore struct {
	mu       sync.Mutex
	rules    []Rule
	rulesErr error
	auditErr error
	records  []AuditEntry
}

func (s *fakeStore) RulesForAgent(_ context.Context, _ string) ([]Rule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rulesErr != nil {
		return nil, s.rulesErr
	}
	return append([]Rule(nil), s.rules...), nil
}

func (s *fakeStore) InsertAudit(_ context.Context, e AuditEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, e)
	return s.auditErr
}

// fakeCreds resolves refs from a map, with a failure seam.
type fakeCreds struct {
	mu   sync.Mutex
	vals map[string]string
	err  error
}

func newFakeCreds() *fakeCreds {
	return &fakeCreds{vals: map[string]string{
		credRefA: "Bearer test-token",
		credRefB: "Bearer test-token-2",
	}}
}

func (f *fakeCreds) Credential(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	v, ok := f.vals[ref]
	if !ok {
		return "", fmt.Errorf("fakeCreds: no value for ref %q", ref)
	}
	return v, nil
}

// -------------------------------------------------------------- helpers ----

// httpRule builds an allowlist row for a 127.0.0.1-style host. Scheme is how
// the PROXY reaches upstream — always "http" here so no TLS trust setup is
// needed (the guest's own scheme is always http regardless of the rule).
func httpRule(host string) Rule {
	return Rule{AgentID: testAgentID, Host: host, Scheme: "http"}
}

func httpsRule(host string) Rule {
	r := httpRule(host)
	r.Scheme = "https"
	return r
}

func credHTTPRule(host, ref string) Rule {
	r := httpRule(host)
	r.CredentialRef = ref
	return r
}

// newTestProxy stands the proxy up behind a real httptest server and returns a
// client that reaches it AS A PROXY (http.ProxyURL), i.e. the client sends
// absolute-form requests exactly like the Firecracker guest does.
func newTestProxy(t *testing.T, store *fakeStore, creds CredentialSource) (*url.URL, *http.Client, *bytes.Buffer) {
	t.Helper()
	logBuf := &bytes.Buffer{}
	proxy := NewProxy(testAgentID, store, creds, log.New(logBuf, "", 0))
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	pu, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
		// The PROXY must follow upstream redirects itself (plan §7). With
		// ErrUseLastResponse any 3xx that leaks to the guest fails the test
		// on the spot instead of being followed client-side and masking it.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 5 * time.Second,
	}
	return pu, client, logBuf
}

// upstream is an httptest upstream that records every request it receives, so
// tests can assert both what upstream saw (headers) and what it must NOT have
// seen (hit counts of zero on fail-closed paths).
type upstream struct {
	srv      *httptest.Server
	mu       sync.Mutex
	hits     int
	lastHdr  http.Header
	lastPath string
}

func newUpstream(t *testing.T, respond func(w http.ResponseWriter, r *http.Request)) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.hits++
		u.lastHdr = r.Header.Clone()
		u.lastPath = r.URL.Path
		u.mu.Unlock()
		if respond != nil {
			respond(w, r)
			return
		}
		respondBody(upstreamBody)(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// respondBody serves a fixed body with an explicit Content-Length, which keeps
// resp.ContentLength — and therefore the audit row's Bytes — deterministic.
func respondBody(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		fmt.Fprint(w, body)
	}
}

func (u *upstream) hostPort() string {
	pu, _ := url.Parse(u.srv.URL)
	return pu.Host
}

func (u *upstream) port() string {
	pu, _ := url.Parse(u.srv.URL)
	return pu.Port()
}

func (u *upstream) hitCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func (u *upstream) header(k string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastHdr.Get(k)
}

func auditRow(host, method, path string, allowed bool, reason string, status int, bytes int64) AuditEntry {
	return AuditEntry{AgentID: testAgentID, Host: host, Method: method, Path: path,
		Allowed: allowed, Reason: reason, Status: status, Bytes: bytes}
}

// waitForAuditRows polls until at least n rows exist. On the success path the
// proxy audits AFTER streaming the response body, so the client can observe
// the response before the row lands — polling keeps that race out of the tests.
func waitForAuditRows(t *testing.T, s *fakeStore, n int) []AuditEntry {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		rows := append([]AuditEntry(nil), s.records...)
		s.mu.Unlock()
		if len(rows) >= n {
			return rows
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d audit rows; have %d: %+v", n, len(rows), rows)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func assertAuditRows(t *testing.T, s *fakeStore, want ...AuditEntry) {
	t.Helper()
	got := waitForAuditRows(t, s, len(want))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("audit rows mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

// rawRoundTrip dials the proxy's TCP port and writes rawReq verbatim. Used
// where Go's http.Client cannot express the guest behavior (CONNECT, absolute-
// form https): still a real client against a live proxy server.
func rawRoundTrip(t *testing.T, proxyURL *url.URL, reqMethod, rawReq string) (*http.Response, *bufio.Reader, net.Conn) {
	t.Helper()
	conn, err := net.Dial("tcp", proxyURL.Host)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: reqMethod})
	if err != nil {
		t.Fatalf("read raw response: %v", err)
	}
	return resp, br, conn
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(b)
}

// --------------------------------------------------------------- cases ----

// Case 1: allowed anonymous host — the upstream body reaches the caller and
// exactly one audit row {allowed, ok} is written.
func TestServePlainAllowedHostAuditsOK(t *testing.T) {
	up := newUpstream(t, nil)
	store := &fakeStore{rules: []Rule{httpRule("127.0.0.1")}}
	_, client, _ := newTestProxy(t, store, newFakeCreds())

	resp, err := client.Get("http://" + up.hostPort() + "/")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, bodyOf(t, resp))
	}
	if body := bodyOf(t, resp); body != upstreamBody {
		t.Fatalf("body = %q, want %q", body, upstreamBody)
	}
	if got := up.hitCount(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	assertAuditRows(t, store,
		auditRow("127.0.0.1", "GET", "/", true, ReasonOK, http.StatusOK, int64(len(upstreamBody))))
}

// The fail-closed family (cases 2, 4, 5, 11): every one of them must answer
// 403, never touch the upstream, and write exactly one audit row.
//
//   - not_allowlisted: the allowlist is the whole security model; anything else
//     reachable would let the guest probe the host network.
//   - no_credential: an unresolvable secret must fail closed — an anonymous
//     request to a credentialed host would leak that the guest exists.
//   - db_error: a broken Store read must never degrade into unauthenticated
//     pass-through (plan §7).
//   - absolute-form https: the guest speaks plain HTTP only; an https request
//     line means something inside the VM is bypassing the proxy contract.
func TestServePlainFailClosed(t *testing.T) {
	cases := []struct {
		name             string
		rules            []Rule
		rulesErr         error
		credsErr         error
		guestURL         func(upAddr string) string // via the standard client
		rawReq           string                     // non-empty: raw socket instead
		rawMethod        string
		wantBodyContains string
		wantAudit        AuditEntry
	}{
		{
			name:             "host not on the allowlist",
			rules:            []Rule{httpRule("allowlisted.test")},
			guestURL:         func(up string) string { return "http://" + up + "/" },
			wantBodyContains: "not on the allowlist",
			wantAudit:        auditRow("127.0.0.1", "GET", "/", false, ReasonNotAllowlisted, http.StatusForbidden, 0),
		},
		{
			name:             "credential source error fails closed",
			rules:            []Rule{credHTTPRule("127.0.0.1", credRefA)},
			credsErr:         errors.New("env lookup failed"),
			guestURL:         func(up string) string { return "http://" + up + "/" },
			wantBodyContains: "could not be resolved",
			wantAudit:        auditRow("127.0.0.1", "GET", "/", false, ReasonNoCredential, http.StatusForbidden, 0),
		},
		{
			name:             "rules query error fails closed",
			rulesErr:         errors.New("db on fire"),
			guestURL:         func(up string) string { return "http://" + up + "/" },
			wantBodyContains: "fail closed",
			wantAudit:        auditRow("127.0.0.1", "GET", "/", false, ReasonDBError, http.StatusForbidden, 0),
		},
		{
			// The guest's scheme is always http; an https request line is a
			// contract violation and is refused before the allowlist is even
			// consulted (Go's http.Client would turn an https target into a
			// CONNECT, so this has to go over a raw socket).
			name:             "absolute-form https request from the guest",
			rules:            []Rule{httpRule("allowlisted.test")},
			rawReq:           "GET https://allowlisted.test/secret HTTP/1.1\r\nHost: allowlisted.test\r\n\r\n",
			rawMethod:        "GET",
			wantBodyContains: "plain HTTP only",
			wantAudit:        auditRow("allowlisted.test", "GET", "/secret", false, ReasonNotAllowlisted, http.StatusForbidden, 0),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstream(t, nil) // exists so we can prove it got ZERO requests
			store := &fakeStore{rules: tc.rules, rulesErr: tc.rulesErr}
			creds := newFakeCreds()
			creds.err = tc.credsErr
			pu, client, _ := newTestProxy(t, store, creds)

			var resp *http.Response
			if tc.rawReq != "" {
				resp, _, _ = rawRoundTrip(t, pu, tc.rawMethod, tc.rawReq)
			} else {
				var err error
				resp, err = client.Get(tc.guestURL(up.hostPort()))
				if err != nil {
					t.Fatalf("request through proxy: %v", err)
				}
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body %q)", resp.StatusCode, bodyOf(t, resp))
			}
			if body := bodyOf(t, resp); !strings.Contains(body, tc.wantBodyContains) {
				t.Fatalf("body %q missing %q", body, tc.wantBodyContains)
			}
			if got := up.hitCount(); got != 0 {
				t.Fatalf("upstream hits = %d, want 0 (fail closed)", got)
			}
			assertAuditRows(t, store, tc.wantAudit)
		})
	}
}

// Case 3: a credentialed rule makes the PROXY inject Authorization on the host
// side; the guest's own Authorization header must be overwritten, not merged —
// otherwise a guest could smuggle its own credentials (or clobber the real
// ones) upstream.
func TestServePlainCredentialInjection(t *testing.T) {
	up := newUpstream(t, nil)
	store := &fakeStore{rules: []Rule{credHTTPRule("127.0.0.1", credRefA)}}
	_, client, _ := newTestProxy(t, store, newFakeCreds())

	req, err := http.NewRequest(http.MethodGet, "http://"+up.hostPort()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer guest-noise")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, bodyOf(t, resp))
	}
	body := bodyOf(t, resp)
	if body != upstreamBody {
		t.Fatalf("body = %q, want %q", body, upstreamBody)
	}
	if got := up.header("Authorization"); got != "Bearer test-token" {
		t.Fatalf("upstream Authorization = %q, want the host-side token (guest header overwritten)", got)
	}
	assertAuditRows(t, store,
		auditRow("127.0.0.1", "GET", "/", true, ReasonOK, http.StatusOK, int64(len(upstreamBody))))
}

// Case 12: Proxy-Authorization belongs to the guest-proxy hop and must never
// reach upstream. Two subtests: one through Go's http.Client, one as a raw
// absolute-form request — the raw variant pins the contract on the proxy
// itself, independent of what the stdlib transport does with user-set proxy
// headers.
func TestServePlainStripsProxyHeaders(t *testing.T) {
	standUp := func(t *testing.T) (*upstream, *http.Client, *url.URL, *fakeStore) {
		up := newUpstream(t, nil)
		store := &fakeStore{rules: []Rule{httpRule("127.0.0.1")}}
		pu, client, _ := newTestProxy(t, store, newFakeCreds())
		return up, client, pu, store
	}

	t.Run("via standard client", func(t *testing.T) {
		up, client, _, store := standUp(t)
		req, err := http.NewRequest(http.MethodGet, "http://"+up.hostPort()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Proxy-Authorization", "guest-pa-noise")
		req.Header.Set("Proxy-Connection", "keep-alive")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET through proxy: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if body := bodyOf(t, resp); body != upstreamBody {
			t.Fatalf("body = %q, want %q", body, upstreamBody)
		}
		if got := up.header("Proxy-Authorization"); got != "" {
			t.Fatalf("upstream saw Proxy-Authorization %q — guest proxy-hop credentials leaked", got)
		}
		if got := up.header("Proxy-Connection"); got != "" {
			t.Fatalf("upstream saw Proxy-Connection %q", got)
		}
		assertAuditRows(t, store,
			auditRow("127.0.0.1", "GET", "/", true, ReasonOK, http.StatusOK, int64(len(upstreamBody))))
	})

	t.Run("via raw absolute-form request", func(t *testing.T) {
		up, _, pu, store := standUp(t)
		raw := fmt.Sprintf("GET http://%s/ HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: guest-pa-noise\r\n\r\n",
			up.hostPort(), up.hostPort())
		resp, _, _ := rawRoundTrip(t, pu, "GET", raw)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if body := bodyOf(t, resp); body != upstreamBody {
			t.Fatalf("body = %q, want %q", body, upstreamBody)
		}
		if got := up.header("Proxy-Authorization"); got != "" {
			t.Fatalf("upstream saw Proxy-Authorization %q — guest proxy-hop credentials leaked", got)
		}
		assertAuditRows(t, store,
			auditRow("127.0.0.1", "GET", "/", true, ReasonOK, http.StatusOK, int64(len(upstreamBody))))
	})
}

// Case 6: redirects are followed BY the proxy, inside the allowlist. The
// single audit row (original host, final status) is itself part of the proof
// that the proxy followed the hop: if the 3xx leaked and the guest's client
// followed it, the hop would arrive at the proxy as a second request and
// produce a second audit row — and with ErrUseLastResponse the leaked 3xx
// would fail the status assertion outright.
//
// Host A is reached as "localhost" and B as "127.0.0.1" — both resolve to the
// loopback httptest listener, but they key DIFFERENT allowlist rules, which is
// what lets the test give them different credentials.
func TestServePlainRedirectFollowedWithinAllowlist(t *testing.T) {
	const aHost = "localhost"
	const bHost = "127.0.0.1"

	t.Run("credential does not travel to an anonymous redirect target", func(t *testing.T) {
		b := newUpstream(t, respondBody(redirectBody))
		a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://"+b.hostPort()+"/from-b", http.StatusFound)
		})
		store := &fakeStore{rules: []Rule{
			credHTTPRule(aHost, credRefA), // A: Bearer test-token
			httpRule(bHost),               // B: anonymous
		}}
		_, client, _ := newTestProxy(t, store, newFakeCreds())

		resp, err := client.Get(fmt.Sprintf("http://%s:%s/start", aHost, a.port()))
		if err != nil {
			t.Fatalf("GET through proxy: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want the final 200 (no 3xx may leak; body %q)", resp.StatusCode, bodyOf(t, resp))
		}
		if body := bodyOf(t, resp); body != redirectBody {
			t.Fatalf("body = %q, want %q", body, redirectBody)
		}
		if got := a.header("Authorization"); got != "Bearer test-token" {
			t.Fatalf("hop A Authorization = %q, want the host-side token", got)
		}
		if got := b.header("Authorization"); got != "" {
			t.Fatalf("hop B Authorization = %q — one host's credential traveled to another", got)
		}
		assertAuditRows(t, store,
			auditRow(aHost, "GET", "/start", true, ReasonOK, http.StatusOK, int64(len(redirectBody))))
	})

	// The re-attach branch of authorizeRedirect: each credentialed hop gets
	// ITS OWN credential. Go's stdlib strips Authorization on cross-host
	// redirects, so only the proxy's per-hop logic can put B's token back —
	// if A's token appeared on B instead, this would catch credential
	// leakage across a redirect chain.
	t.Run("credentialed redirect target gets its own credential", func(t *testing.T) {
		b := newUpstream(t, respondBody(redirectBody))
		a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://"+b.hostPort()+"/from-b", http.StatusFound)
		})
		store := &fakeStore{rules: []Rule{
			credHTTPRule(aHost, credRefA), // Bearer test-token
			credHTTPRule(bHost, credRefB), // Bearer test-token-2
		}}
		_, client, _ := newTestProxy(t, store, newFakeCreds())

		resp, err := client.Get(fmt.Sprintf("http://%s:%s/start", aHost, a.port()))
		if err != nil {
			t.Fatalf("GET through proxy: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %q)", resp.StatusCode, bodyOf(t, resp))
		}
		bodyOf(t, resp)
		if got := b.header("Authorization"); got != "Bearer test-token-2" {
			t.Fatalf("hop B Authorization = %q, want B's own token (not A's leak)", got)
		}
		assertAuditRows(t, store,
			auditRow(aHost, "GET", "/start", true, ReasonOK, http.StatusOK, int64(len(redirectBody))))
	})
}

// Case 7: a redirect that leaves the allowlist is refused with 403
// redirect_blocked. TWO audit rows are written by design: the per-hop check
// records the blocked destination (C), and the request-level audit records the
// origin (A) — both must carry reason=redirect_blocked.
func TestServePlainRedirectToBlockedHost(t *testing.T) {
	c := newUpstream(t, nil) // real listener, but NOT allowlisted: must never be reached
	a := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+c.hostPort()+"/elsewhere", http.StatusFound)
	})
	store := &fakeStore{rules: []Rule{httpRule("localhost")}}
	_, client, _ := newTestProxy(t, store, newFakeCreds())

	resp, err := client.Get(fmt.Sprintf("http://localhost:%s/start", a.port()))
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %q)", resp.StatusCode, bodyOf(t, resp))
	}
	if body := bodyOf(t, resp); !strings.Contains(body, "redirect") {
		t.Fatalf("body %q does not mention the refused redirect", body)
	}
	if got := c.hitCount(); got != 0 {
		t.Fatalf("blocked redirect target was contacted %d times, want 0", got)
	}
	assertAuditRows(t, store,
		auditRow("127.0.0.1", "GET", "/elsewhere", false, ReasonRedirectBlocked, http.StatusForbidden, 0),
		auditRow("localhost", "GET", "/start", false, ReasonRedirectBlocked, http.StatusForbidden, 0))
}

// Cases 9 and 10: CONNECT refusals. Tunnels exist only for allowlisted hosts
// WITHOUT a credential_ref — a raw tunnel would hide the Authorization
// exchange from the host, defeating the point of credentialed rules.
func TestServeConnectRefusals(t *testing.T) {
	cases := []struct {
		name             string
		rules            []Rule
		target           string
		wantBodyContains []string
		wantAudit        AuditEntry
	}{
		{
			// The refusal must point the guest at the plain-http URL form the
			// proxy can serve, hence the http:// + host assertions.
			name:             "CONNECT refused for credentialed host",
			rules:            []Rule{credHTTPRule("localhost", credRefA)},
			target:           "localhost:443",
			wantBodyContains: []string{"http://", "localhost"},
			wantAudit:        auditRow("localhost", "CONNECT", "/", false, ReasonConnectRefused, http.StatusForbidden, 0),
		},
		{
			name:             "CONNECT refused for unknown host",
			rules:            []Rule{httpRule("localhost")},
			target:           "unknown.example.test:443",
			wantBodyContains: []string{"not on the allowlist"},
			wantAudit:        auditRow("unknown.example.test", "CONNECT", "/", false, ReasonNotAllowlisted, http.StatusForbidden, 0),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{rules: tc.rules}
			pu, _, _ := newTestProxy(t, store, newFakeCreds())
			resp, _, _ := rawRoundTrip(t, pu, "CONNECT",
				fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", tc.target, tc.target))
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body %q)", resp.StatusCode, bodyOf(t, resp))
			}
			body := bodyOf(t, resp)
			for _, sub := range tc.wantBodyContains {
				if !strings.Contains(body, sub) {
					t.Fatalf("body %q missing %q", body, sub)
				}
			}
			assertAuditRows(t, store, tc.wantAudit)
		})
	}
}

// Case 8: the one legitimate tunnel — allowlisted host, no credential_ref.
// The 200 must arrive and bytes must flow BOTH ways through the hijacked
// connection. Raw CONNECT (not Go's http.Client) because the stdlib would
// insist on TLS-ing the tunnel, which the raw echo upstream cannot speak.
func TestServeConnectTunnelFlowsBytes(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				io.Copy(c, c) // dumb echo: whatever arrives goes straight back
			}(c)
		}
	}()

	store := &fakeStore{rules: []Rule{httpRule("127.0.0.1")}}
	pu, _, _ := newTestProxy(t, store, newFakeCreds())

	target := echoLn.Addr().String()
	resp, br, conn := rawRoundTrip(t, pu, "CONNECT",
		fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200 tunnel (body %q)", resp.StatusCode, bodyOf(t, resp))
	}
	if !strings.Contains(resp.Status, "Connection Established") {
		t.Fatalf("CONNECT status line = %q", resp.Status)
	}

	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := fmt.Fprint(conn, "ping\n"); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if line != "ping\n" {
		t.Fatalf("echo through tunnel = %q, want %q", line, "ping\n")
	}
	assertAuditRows(t, store,
		auditRow("127.0.0.1", "CONNECT", "/", true, ReasonOK, http.StatusOK, 0))
}

// Case 13: a failed audit INSERT must not fail the request — the audit trail
// must not become a denial-of-service lever — but the failure must reach the
// AuditLogger, never be silently dropped.
func TestAuditWriteFailureDoesNotFailRequest(t *testing.T) {
	up := newUpstream(t, nil)
	store := &fakeStore{rules: []Rule{httpRule("127.0.0.1")}, auditErr: errors.New("insert failed")}
	_, client, logBuf := newTestProxy(t, store, newFakeCreds())

	resp, err := client.Get("http://" + up.hostPort() + "/")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 despite the audit failure", resp.StatusCode)
	}
	if body := bodyOf(t, resp); body != upstreamBody {
		t.Fatalf("body = %q, want %q", body, upstreamBody)
	}
	rows := waitForAuditRows(t, store, 1)
	if !rows[0].Allowed || rows[0].Reason != ReasonOK {
		t.Fatalf("audit row = %+v, want an allowed/ok row", rows[0])
	}
	if n := strings.Count(logBuf.String(), "\n"); n != 1 {
		t.Fatalf("audit logger got %d lines, want exactly 1: %q", n, logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "FAILED") {
		t.Fatalf("log line should mark the failed write: %q", logBuf.String())
	}
}

// Case 14: when one host is listed twice (an http row and an https row) the
// https rule must win — "the stronger transport wins", so a duplicate-row
// misconfiguration can never downgrade traffic to cleartext.
//
// Both subtests use ONE deliberately plain-HTTP upstream:
//
//   - control: with only the http row the request plainly succeeds (200), so
//     the host/rule/server plumbing is proven good;
//   - with BOTH rows the request must FAIL with 502 upstream_error and zero
//     upstream hits: the proxy attempted a TLS handshake against a plain
//     listener, which dies before a single HTTP byte is sent. Had the code
//     resolved the duplicate host to the http row, this subtest would return
//     200 — the 502 is the observable proof that https won.
//
// (A real TLS upstream cannot serve as the positive control: httptest's
// self-signed certificate is untrusted by the proxy's transport and the
// package exposes no seam to inject root CAs. The negative signal above is
// fully discriminating on its own.)
func TestSchemePreferenceHTTPvsHTTPS(t *testing.T) {
	t.Run("http-only rule reaches the plain upstream", func(t *testing.T) {
		up := newUpstream(t, nil)
		store := &fakeStore{rules: []Rule{httpRule("127.0.0.1")}}
		_, client, _ := newTestProxy(t, store, newFakeCreds())

		resp, err := client.Get("http://" + up.hostPort() + "/")
		if err != nil {
			t.Fatalf("GET through proxy: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if body := bodyOf(t, resp); body != upstreamBody {
			t.Fatalf("body = %q, want %q", body, upstreamBody)
		}
		if got := up.hitCount(); got != 1 {
			t.Fatalf("upstream hits = %d, want 1", got)
		}
		assertAuditRows(t, store,
			auditRow("127.0.0.1", "GET", "/", true, ReasonOK, http.StatusOK, int64(len(upstreamBody))))
	})

	t.Run("https rule wins over http for the same host", func(t *testing.T) {
		up := newUpstream(t, nil)
		store := &fakeStore{rules: []Rule{httpRule("127.0.0.1"), httpsRule("127.0.0.1")}}
		_, client, _ := newTestProxy(t, store, newFakeCreds())

		resp, err := client.Get("http://" + up.hostPort() + "/")
		if err != nil {
			t.Fatalf("GET through proxy: %v", err)
		}
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (the proxy must have tried TLS on the plain listener; body %q)",
				resp.StatusCode, bodyOf(t, resp))
		}
		bodyOf(t, resp)
		if got := up.hitCount(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0 (the TLS handshake died before any HTTP byte)", got)
		}
		assertAuditRows(t, store,
			auditRow("127.0.0.1", "GET", "/", false, ReasonUpstreamError, http.StatusBadGateway, 0))
	})
}
