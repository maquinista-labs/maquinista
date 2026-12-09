// Package egress implements the P4-6 host-side HTTP proxy that stands between
// a Firecracker guest (no NIC, no credentials) and the outside world.
//
// The design contract is plans/draft/sandbox-deployment.md §7:
//
//   - The guest speaks PLAIN HTTP to the proxy (127.0.0.1:3128 inside the VM);
//     the proxy makes the real call from the HOST, so TLS and the credential
//     live on the host side only. The guest never holds a token.
//   - Destinations are allowlisted per agent (Store.RulesForAgent). Anything
//     else is a 403 plus an audit row — every decision is recorded.
//   - Credentialed hosts are only reachable via plain http:// (the proxy does
//     the upstream call and injects Authorization); CONNECT to them is refused
//     with a diagnostic body. CONNECT tunnels are allowed ONLY to allowlisted
//     hosts with no credential_ref, and still audited.
//   - The proxy fails closed: a Store error or an unresolvable credential_ref
//     never degrades into an unauthenticated pass-through.
//
// Two protocol details drive the shape of this code, both learned the hard way:
//
//  1. The guest's scheme is ALWAYS http. A rule's Scheme describes how the
//     PROXY reaches upstream (https for github.com), never what the guest
//     sends. Conflating the two makes every "https" rule unreachable.
//  2. Redirects are followed by the PROXY, inside the allowlist, not handed
//     back to the guest. `git clone http://github.com/...` is answered with a
//     301 to https:// (and then to codeload.github.com); if that Location
//     reached the guest it would issue CONNECT — which is exactly what
//     credentialed hosts must refuse. So the proxy follows the hops itself and
//     returns the final response.
//
// The package has no Firecracker knowledge: it takes an agent id plus the
// Store and CredentialSource seams, so every policy decision is unit-testable
// without a VM. (vsock plumbing lives in internal/sandbox/firecracker.)
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Audit reason values (sandbox_egress_audit.reason). Exported so tests and
// callers assert on exact strings; the migration documents the same set.
const (
	ReasonOK              = "ok"
	ReasonNotAllowlisted  = "not_allowlisted"
	ReasonConnectRefused  = "connect_refused"
	ReasonRedirectBlocked = "redirect_blocked"
	ReasonDBError         = "db_error"
	ReasonNoCredential    = "no_credential"
	ReasonUpstreamError   = "upstream_error"
)

// Rule is one allowlist row: agent may reach host, and Scheme says how the
// PROXY reaches it ("https" does TLS on the host; "http" is for local/test
// upstreams). CredentialRef names a host-side secret, never the secret.
type Rule struct {
	AgentID       string
	Host          string
	Scheme        string // upstream scheme the proxy uses: "https" (default) or "http"
	CredentialRef string // empty = anonymous host (CONNECT tunneling allowed)
}

// AuditEntry is one sandbox_egress_audit row.
type AuditEntry struct {
	AgentID string
	Host    string
	Method  string
	Path    string
	Allowed bool
	Reason  string
	Status  int
	Bytes   int64
}

// Store is the persistence seam. Implementations must not be assumed fast or
// always available: the proxy treats every error as fail-closed.
type Store interface {
	RulesForAgent(ctx context.Context, agentID string) ([]Rule, error)
	InsertAudit(ctx context.Context, e AuditEntry) error
}

// Proxy is the guest-facing HTTP proxy. One Proxy serves one VM and is bound
// to that VM's agent identity, because the allowlist and the audit rows are
// per agent.
type Proxy struct {
	AgentID     string
	Store       Store
	Creds       CredentialSource
	AuditLogger *log.Logger // receives audit-write failures; never silently dropped

	// LocalRoutes mounts host-side handlers BEHIND the allowlist: a request
	// for host H with an allowlist row for H and an entry LocalRoutes[H] is
	// served by that handler in-process (origin-form) instead of being dialed
	// upstream. This is how the git relay (internal/sandbox/gitrelay,
	// MAQ-302) hangs off the guest's only HTTP path: guests see plain
	// http://git.relay/... and the host-side handler does the TLS + the
	// credential against the real git server. Routing here is TRANSPORT only:
	// the allowlist rule row still decides reachability (a route without a
	// rule row is 403 not_allowlisted), CONNECT tunneling to a routed host is
	// refused (the route is plain-http by contract), and every hop is audited
	// exactly like a dialed upstream. Nil map = no local routes (legacy
	// behavior untouched).
	LocalRoutes map[string]http.Handler

	// client performs the upstream call. Redirects are followed here (see the
	// package comment) with CheckRedirect re-checking the allowlist per hop.
	client *http.Client
}

// NewProxy wires the seams and the upstream client. The client deliberately
// ignores environment proxies: the orchestrator host may sit behind one, and a
// sandbox request must never be re-routed through it silently.
func NewProxy(agentID string, store Store, creds CredentialSource, logger *log.Logger) *Proxy {
	p := &Proxy{AgentID: agentID, Store: store, Creds: creds, AuditLogger: logger}
	p.client = &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			MaxIdleConns:        16,
			IdleConnTimeout:     30 * time.Second,
		},
		// Cap the chain, then classify: a rejected hop is a policy decision and
		// must be reported as such, not as a generic upstream failure.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errRedirectBlocked
			}
			return p.authorizeRedirect(req)
		},
	}
	return p
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	p.servePlain(w, r)
}

// localHandler returns the in-process handler for host, if the wiring mounted
// one. Purely a routing lookup: the CALLER has already matched the allowlist.
func (p *Proxy) localHandler(host string) (http.Handler, bool) {
	if p.LocalRoutes == nil {
		return nil, false
	}
	h, ok := p.LocalRoutes[strings.ToLower(host)]
	return h, ok
}

// servePlain handles absolute-form http:// requests from the guest and performs
// the upstream call itself: TLS, redirects and Authorization all stay on the
// host, and the guest receives the final response.
func (p *Proxy) servePlain(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(r.URL.String())
	if err != nil || u.Scheme != "http" || u.Hostname() == "" {
		p.audit(r.Context(), r.Host, r.Method, safePath(r), false, ReasonNotAllowlisted, http.StatusForbidden, 0)
		http.Error(w, "egress proxy: expected an absolute-form http:// request (the guest speaks plain HTTP only)", http.StatusForbidden)
		return
	}
	host := u.Hostname()

	rules, reason, rerr := p.rules(r.Context())
	if rerr != nil {
		// Fail closed: a broken allowlist read must never degrade into
		// unauthenticated pass-through (plan §7).
		p.audit(r.Context(), host, r.Method, safePath(r), false, reason, http.StatusForbidden, 0)
		http.Error(w, "egress proxy: temporarily unavailable, request refused (fail closed)", http.StatusForbidden)
		return
	}
	rule, ok := matchHost(rules, host)
	if !ok {
		p.audit(r.Context(), host, r.Method, safePath(r), false, ReasonNotAllowlisted, http.StatusForbidden, 0)
		http.Error(w, fmt.Sprintf("egress proxy: host %q is not on the allowlist for this agent", host), http.StatusForbidden)
		return
	}

	// A locally-routed host (the git relay) is served in-process — same
	// policy gate as every dialed upstream (the rule above), host-side TLS
	// and credentials inside the handler, guest still speaks plain http.
	if h, routed := p.localHandler(host); routed {
		p.serveLocal(w, r, h, host)
		return
	}

	// Build the upstream URL from the RULE's scheme, keeping the guest's port
	// when it named one (the tests and local upstreams need it; for github the
	// guest's "http://github.com/repo" has no port and we use 443).
	upstream := *u
	upstream.Scheme = upstreamScheme(rule)
	upstream.User = nil
	if upstream.Scheme == "https" && u.Port() == "80" {
		upstream.Host = u.Hostname()
	}

	out, err := http.NewRequestWithContext(r.Context(), r.Method, upstream.String(), r.Body)
	if err != nil {
		p.audit(r.Context(), host, r.Method, safePath(r), false, ReasonUpstreamError, http.StatusBadGateway, 0)
		http.Error(w, "egress proxy: cannot build the upstream request", http.StatusBadGateway)
		return
	}
	out.ContentLength = r.ContentLength
	out.Header = upstreamHeaders(r.Header)
	if rule.CredentialRef != "" {
		tok, cerr := p.credential(r.Context(), rule.CredentialRef)
		if cerr != nil {
			p.audit(r.Context(), host, r.Method, safePath(r), false, ReasonNoCredential, http.StatusForbidden, 0)
			http.Error(w, fmt.Sprintf("egress proxy: credential %q could not be resolved; request refused", rule.CredentialRef), http.StatusForbidden)
			return
		}
		out.Header.Set("Authorization", tok)
	}

	resp, derr := p.client.Do(out)
	if derr != nil {
		if errors.Is(derr, errRedirectBlocked) {
			p.audit(r.Context(), host, r.Method, safePath(r), false, ReasonRedirectBlocked, http.StatusForbidden, 0)
			http.Error(w, fmt.Sprintf("egress proxy: a redirect away from an allowlisted host was refused (started at %q)", host), http.StatusForbidden)
			return
		}
		p.audit(r.Context(), host, r.Method, safePath(r), false, ReasonUpstreamError, http.StatusBadGateway, 0)
		http.Error(w, fmt.Sprintf("egress proxy: cannot reach %q: %v", host, derr), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copyResponse(w, resp)
	p.audit(r.Context(), host, r.Method, safePath(r), true, ReasonOK, resp.StatusCode, resp.ContentLength)
}

// authorizeRedirect is the per-hop policy check. req is the hop the client is
// about to make: it must be allowlisted, and it carries a credential only for
// the host whose rule names a credential_ref — a redirect must never carry one
// host's Authorization header to another host.
func (p *Proxy) authorizeRedirect(req *http.Request) error {
	host := req.URL.Hostname()
	rules, _, err := p.rules(req.Context())
	if err != nil {
		return errFailClosed
	}
	rule, ok := matchHost(rules, host)
	if !ok {
		p.audit(req.Context(), host, req.Method, safePath(req), false, ReasonRedirectBlocked, http.StatusForbidden, 0)
		return errRedirectBlocked
	}
	req.Header.Del("Authorization")
	if rule.CredentialRef != "" {
		tok, cerr := p.credential(req.Context(), rule.CredentialRef)
		if cerr != nil {
			p.audit(req.Context(), host, req.Method, safePath(req), false, ReasonNoCredential, http.StatusForbidden, 0)
			return errFailClosed
		}
		req.Header.Set("Authorization", tok)
	}
	return nil
}

// serveLocal hands an allowlisted request to the in-process handler
// (LocalRoutes): the request is normalized to ORIGIN form (scheme/host
// cleared — the handler is not a proxy hop, it IS the host), proxy-hop
// headers are stripped, and the response — including streamed bodies — is
// the handler's own write to the guest. Audited with the status the handler
// wrote, so a relay refusal lands in sandbox_egress_audit like any block.
func (p *Proxy) serveLocal(w http.ResponseWriter, r *http.Request, h http.Handler, host string) {
	local := r.Clone(r.Context())
	local.URL.Scheme = ""
	local.URL.Host = ""
	local.RequestURI = ""
	local.Header = upstreamHeaders(r.Header)
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	h.ServeHTTP(sw, local)
	p.audit(r.Context(), host, r.Method, safePath(r), true, ReasonOK, sw.status, sw.bytes)
}

// statusWriter records what the local handler wrote (status + byte count)
// for the audit row. Status 200 is the implicit net/http default.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Flush passes through so local handlers streaming large bodies (git
// packs) keep progressive delivery to the guest.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// serveConnect implements the CONNECT decision: tunnels exist only for
// allowlisted hosts without a credential_ref (a pure TCP pipe, TLS end to end
// between guest and upstream — the host can neither see nor inject into it).
// Credentialed hosts are refused with a diagnostic pointing at plain http://.
func (p *Proxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, "443"
	}
	path := safePath(r)

	rules, reason, rerr := p.rules(r.Context())
	if rerr != nil {
		p.audit(r.Context(), host, r.Method, path, false, reason, http.StatusForbidden, 0)
		http.Error(w, "egress proxy: temporarily unavailable, request refused (fail closed)", http.StatusForbidden)
		return
	}
	rule, ok := matchHost(rules, host)
	if !ok {
		p.audit(r.Context(), host, r.Method, path, false, ReasonNotAllowlisted, http.StatusForbidden, 0)
		http.Error(w, fmt.Sprintf("egress proxy: host %q is not on the allowlist for this agent", host), http.StatusForbidden)
		return
	}
	// A locally-routed host has no TCP upstream to tunnel to: the route is
	// plain-http by contract (the guest URL is http://<host>/...), and a
	// TLS tunnel would bypass the handler entirely — refused by design,
	// same class as credentialed CONNECT (ADR-0021's credential wall).
	if _, routed := p.localHandler(host); routed {
		p.audit(r.Context(), host, r.Method, path, false, ReasonConnectRefused, http.StatusForbidden, 0)
		http.Error(w, fmt.Sprintf("egress proxy: CONNECT to %q is refused: this host is served by a host-side relay — use the plain http://%s/... URL (TLS and credentials happen on the host, never in the guest)", host, host), http.StatusForbidden)
		return
	}
	if rule.CredentialRef != "" {
		p.audit(r.Context(), host, r.Method, path, false, ReasonConnectRefused, http.StatusForbidden, 0)
		http.Error(w, fmt.Sprintf("egress proxy: CONNECT to %q is refused because this host is credentialed; use the plain http://%s/... URL instead — the proxy does TLS and attaches the Authorization header for you", host, host), http.StatusForbidden)
		return
	}

	up, derr := net.DialTimeout("tcp", net.JoinHostPort(host, port), 10*time.Second)
	if derr != nil {
		p.audit(r.Context(), host, r.Method, path, false, ReasonUpstreamError, http.StatusBadGateway, 0)
		http.Error(w, fmt.Sprintf("egress proxy: cannot reach %s: %v", r.Host, derr), http.StatusBadGateway)
		return
	}
	defer up.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		p.audit(r.Context(), host, r.Method, path, false, ReasonUpstreamError, http.StatusInternalServerError, 0)
		return
	}
	gc, _, herr := hj.Hijack()
	if herr != nil {
		p.audit(r.Context(), host, r.Method, path, false, ReasonUpstreamError, http.StatusInternalServerError, 0)
		return
	}
	defer gc.Close()

	// The 200 has to be written raw over the hijacked conn: http.Error would
	// frame it as a normal response and the guest's CONNECT state machine
	// would never see the tunnel open.
	if _, werr := io.WriteString(gc, "HTTP/1.1 200 Connection Established\r\n\r\n"); werr != nil {
		p.audit(r.Context(), host, r.Method, path, false, ReasonUpstreamError, http.StatusInternalServerError, 0)
		return
	}
	p.audit(r.Context(), host, r.Method, path, true, ReasonOK, http.StatusOK, 0)

	done := make(chan struct{}, 2)
	go func() { io.Copy(up, gc); done <- struct{}{} }()
	go func() { io.Copy(gc, up); done <- struct{}{} }()
	<-done
}

// rules fetches the allowlist keyed by lowercased host. Any error becomes
// fail-closed: the caller gets no rules (=> 403) plus the reason to audit.
func (p *Proxy) rules(ctx context.Context) (map[string]Rule, string, error) {
	rs, err := p.Store.RulesForAgent(ctx, p.AgentID)
	if err != nil {
		return nil, ReasonDBError, err
	}
	m := make(map[string]Rule, len(rs))
	for _, r := range rs {
		host := strings.ToLower(r.Host)
		// A host listed twice (http and https) resolves to https: the stronger
		// transport wins, so a misconfiguration never downgrades to cleartext.
		if prev, ok := m[host]; !ok || upstreamScheme(r) == "https" && upstreamScheme(prev) != "https" {
			m[host] = r
		}
	}
	return m, "", nil
}

// matchHost looks a host up. Every rule matches regardless of scheme: the
// guest's scheme is always http, so filtering by it here would make https
// rules unreachable (see the package comment).
func matchHost(rules map[string]Rule, host string) (Rule, bool) {
	r, ok := rules[strings.ToLower(host)]
	return r, ok
}

func upstreamScheme(r Rule) string {
	if strings.EqualFold(r.Scheme, "http") {
		return "http"
	}
	return "https"
}

func (p *Proxy) credential(ctx context.Context, ref string) (string, error) {
	if p.Creds == nil {
		// Refused rather than sent anonymously: an anonymous request to a
		// credentialed host would look like a broken token to the upstream and
		// leak that the guest exists.
		return "", fmt.Errorf("egress proxy: no credential source configured")
	}
	tok, err := p.Creds.Credential(ctx, ref)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", fmt.Errorf("egress proxy: credential %q resolved to an empty value", ref)
	}
	return tok, nil
}

// audit writes one row. Best effort, but never silently dropped: failures go
// to the AuditLogger. A failed audit write does not fail the request itself —
// blocking traffic because the audit INSERT hiccuped would turn the audit
// trail into a denial-of-service lever.
func (p *Proxy) audit(ctx context.Context, host, method, path string, allowed bool, reason string, status int, bytes int64) {
	// The request context is often already canceled by the time a streamed
	// response ends; the audit row still has to land.
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	e := AuditEntry{AgentID: p.AgentID, Host: host, Method: method, Path: path,
		Allowed: allowed, Reason: reason, Status: status, Bytes: bytes}
	if err := p.Store.InsertAudit(actx, e); err != nil && p.AuditLogger != nil {
		p.AuditLogger.Printf("egress audit write FAILED agent=%s host=%s method=%s path=%s allowed=%v reason=%s: %v",
			e.AgentID, e.Host, e.Method, e.Path, e.Allowed, e.Reason, err)
	}
}

// upstreamHeaders copies the guest's headers minus the ones that belong to the
// guest-proxy hop. Proxy-Authorization must never travel upstream, and Host is
// set by the client from the URL.
func upstreamHeaders(in http.Header) http.Header {
	out := in.Clone()
	if out == nil {
		out = http.Header{}
	}
	for _, h := range []string{"Proxy-Authorization", "Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		out.Del(h)
	}
	return out
}

func copyResponse(w http.ResponseWriter, resp *http.Response) {
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

var (
	errFailClosed      = errors.New("egress proxy: allowlist unavailable, failing closed")
	errRedirectBlocked = errors.New("egress proxy: redirect target not allowlisted")
)

// safePath keeps the audit row bounded: a client-controlled path could be
// arbitrarily large, and the audit table is append-only.
func safePath(r *http.Request) string {
	p := r.URL.Path
	if p == "" {
		p = "/"
	}
	if len(p) > 512 {
		p = p[:512]
	}
	return p
}
