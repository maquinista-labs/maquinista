package egress

// Tests for LocalRoutes (MAQ-302): host-side handlers mounted behind the
// allowlist — the seam the git relay (internal/sandbox/gitrelay) hangs off.
// The routing contract under test:
//
//   - rule row REQUIRED: a mounted route without an allowlist row stays
//     403 not_allowlisted (routing never widens policy);
//   - routed requests are served in-process, ORIGIN-form (scheme/host
//     cleared), proxy-hop headers stripped, response — including streamed
//     bodies — passed to the guest untouched;
//   - the hop is audited with the handler's status;
//   - CONNECT to a routed host is refused (ReasonConnectRefused): the route
//     is plain-http by contract and a TLS tunnel would bypass the handler;
//   - chunked request bodies reach the handler whole (the git push shape).
//
// Same discipline as the rest of this package: a real client speaking
// absolute-form through a live proxy port.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

const gitRelayHost = "git.relay"

// newRoutedProxy stands the proxy up with one locally-routed host, exactly
// the production shape (egressFactory: NewProxy + LocalRoutes assignment).
func newRoutedProxy(t *testing.T, store *fakeStore, handler http.Handler) (*url.URL, *http.Client) {
	t.Helper()
	px := NewProxy(testAgentID, store, newFakeCreds(), nil)
	px.LocalRoutes = map[string]http.Handler{gitRelayHost: handler}
	srv := httptest.NewServer(px)
	t.Cleanup(srv.Close)
	pu, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
		Timeout:   10 * time.Second,
	}
	return pu, client
}

// relayStub records what the "relay" handler received: form, headers, and
// the request body it was handed.
func relayStub(t *testing.T, body string) (http.Handler, *[]string) {
	t.Helper()
	var seen []string
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		seen = append(seen,
			"form:"+r.URL.Scheme+"|"+r.URL.Host+"|"+r.URL.Path,
			"proxyauth:"+r.Header.Get("Proxy-Authorization"),
			"bodylen:"+strconv.Itoa(len(payload)),
		)
		w.Header().Set("Content-Type", "application/x-git-result")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}), &seen
}

func TestLocalRouteServesHandlerOriginForm(t *testing.T) {
	want := strings.Repeat("PACK", 4096) // 16KiB: several Write chunks, streamed
	handler, seen := relayStub(t, want)
	store := &fakeStore{rules: []Rule{httpRule(gitRelayHost)}}
	_, client := newRoutedProxy(t, store, handler)

	resp, err := client.Get("http://" + gitRelayHost + "/acme/widget.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("GET via proxy: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200 (routed)", resp.StatusCode)
	}
	if string(got) != want {
		t.Fatalf("routed body = %d bytes, want %d — streaming mangled", len(got), len(want))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/x-git-result" {
		t.Fatalf("response headers did not pass through: %q", ct)
	}

	s := *seen
	if len(s) != 3 {
		t.Fatalf("handler saw %d record groups, want 3: %v", len(s), s)
	}
	// Origin form: scheme and host are CLEARED for the handler; the guest
	// path (and its query) survive.
	if s[0] != "form:||/acme/widget.git/info/refs" {
		t.Fatalf("handler got form %q, want cleared scheme/host with the guest path", s[0])
	}
	if s[1] != "proxyauth:" {
		t.Fatalf("proxy-hop Proxy-Authorization leaked into the handler: %q", s[1])
	}
	if s[2] != "bodylen:0" {
		t.Fatalf("GET carried a body (%q)", s[2])
	}

	rows := waitForAuditRows(t, store, 1)
	if rows[0].Reason != ReasonOK || rows[0].Status != http.StatusOK || !rows[0].Allowed {
		t.Fatalf("audit row %+v — routed hop must audit as ok/200", rows[0])
	}
	if rows[0].Host != gitRelayHost {
		t.Fatalf("audit host %q, want the guest-facing host", rows[0].Host)
	}
}

func TestLocalRouteRequiresAllowlistRow(t *testing.T) {
	handler, _ := relayStub(t, "x")
	store := &fakeStore{rules: []Rule{httpRule("github.com")}} // NO row for the routed host
	_, client := newRoutedProxy(t, store, handler)

	resp, err := client.Get("http://" + gitRelayHost + "/acme/widget.git/info/refs")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("routed host without a rule row answered %d, want 403 (routing never widens policy)", resp.StatusCode)
	}
	rows := waitForAuditRows(t, store, 1)
	if rows[0].Reason != ReasonNotAllowlisted {
		t.Fatalf("audit reason %q, want not_allowlisted", rows[0].Reason)
	}
	t.Log("routing-without-policy refused: 403 + audit row")
}

func TestConnectRefusedForLocalRoute(t *testing.T) {
	handler, _ := relayStub(t, "x")
	store := &fakeStore{rules: []Rule{httpRule(gitRelayHost)}}
	pu, _ := newRoutedProxy(t, store, handler)

	// CONNECT is expressed over a raw socket (the stdlib client cannot send
	// it) — same discipline as the other CONNECT tests in this package.
	resp, _, _ := rawRoundTrip(t, pu, "CONNECT",
		"CONNECT "+gitRelayHost+":443 HTTP/1.1\r\nHost: "+gitRelayHost+":443\r\n\r\n")
	if !strings.HasPrefix(resp.Status, "403") {
		t.Fatalf("CONNECT to a routed host answered %q, want 403 (tunnel would bypass the handler)", resp.Status)
	}
	body := bodyOf(t, resp)
	if !strings.Contains(body, "host-side relay") {
		t.Fatalf("refusal lost the relay diagnostic: %q", body)
	}
	rows := waitForAuditRows(t, store, 1)
	if rows[0].Reason != ReasonConnectRefused {
		t.Fatalf("audit reason %q, want connect_refused", rows[0].Reason)
	}
	t.Log("CONNECT to the routed host refused with the plain-http diagnostic")
}

// TestLocalRouteBodyStreams proves request-body streaming through the local
// hop: a chunked client POST (no Content-Length) reaches the handler whole —
// the git push shape.
func TestLocalRouteBodyStreams(t *testing.T) {
	payload := strings.Repeat("X", 512*1024)
	var gotLen int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotLen = len(b)
		w.WriteHeader(http.StatusOK)
	})
	store := &fakeStore{rules: []Rule{httpRule(gitRelayHost)}}
	_, client := newRoutedProxy(t, store, handler)

	resp, err := client.Post("http://"+gitRelayHost+"/acme/widget.git/git-receive-pack",
		"application/x-git-receive-pack-request", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || gotLen != len(payload) {
		t.Fatalf("chunked POST through the local hop: status %d, handler got %d/%d bytes",
			resp.StatusCode, gotLen, len(payload))
	}
	t.Log("chunked request body streamed to the local handler intact (the push shape)")
}
