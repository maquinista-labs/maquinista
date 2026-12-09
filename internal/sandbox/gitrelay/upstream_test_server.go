// upstream_test_server.go — an authenticated git smart-HTTP server for the
// relay's unit tests and the box proof (internal/sandbox/firecracker).
//
// It is a real `git http-backend` CGI behind a token-checking wrapper, i.e.
// the same protocol shape as github.com's git endpoint: smart-HTTP v1/v2,
// Basic auth REQUIRED (401 + WWW-Authenticate without it — a relay bug that
// drops the Authorization header fails here instead of passing green),
// streaming request bodies (chunked receive-pack pushes) and streaming
// responses. Exported (not in a _test file) so the firecracker box-proof test
// can mount the identical upstream; nothing in production imports it.

package gitrelay

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// TestUpstream is one authenticated git smart-HTTP server over a directory of
// bare repositories (reposDir/owner/repo.git layout). Counters are exported
// so tests and the proof can assert WHICH requests arrived (auth-required,
// refused, last path seen).
type TestUpstream struct {
	// Token is the credential the server requires, as the Basic password
	// for user "x-access-token" — exactly the header form the relay injects
	// for a MAQUINISTA_EGRESS_CRED_GITHUB value of "basic:x-access-token:<PAT>".
	Token string

	// Server is the live httptest server; Base is its URL string.
	Server *httptest.Server
	Base   string

	mu         sync.Mutex
	requests   int // requests that passed auth and reached http-backend
	unauth     int // requests refused with 401
	forbidden  int // requests refused with 403 (scope/other)
	lastAuth   string
	lastPath   string
	redirects  map[string]string // oldPath -> newPath (same-host, github-rename shape)
	redirectOn bool              // when true, apply redirects BEFORE auth
}

// NewTestUpstream starts the server over reposDir; t cleans it up.
func NewTestUpstream(t testing.TB, reposDir, token string) *TestUpstream {
	t.Helper()
	up := &TestUpstream{Token: token}
	up.Server = httptest.NewServer(http.HandlerFunc(up.serve))
	t.Cleanup(up.Server.Close)
	up.Base = up.Server.URL
	return up
}

// Counters (atomic-ish under the mutex; test assertions only).
func (u *TestUpstream) Stats() (requests, unauth, forbidden int, lastAuth, lastPath string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.requests, u.unauth, u.forbidden, u.lastAuth, u.lastPath
}

// SetRedirects installs same-host redirects (github repo-rename shape:
// a 301 BEFORE auth, like a public repo rename) and switches them on.
func (u *TestUpstream) SetRedirects(m map[string]string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.redirects = m
	u.redirectOn = true
}

// authHeader is the exact Authorization value the relay must send for
// Token: Basic base64("x-access-token:" + Token).
func (u *TestUpstream) authHeader() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+u.Token))
}

func (u *TestUpstream) serve(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.lastAuth = r.Header.Get("Authorization")
	u.lastPath = r.URL.EscapedPath()
	if u.redirectOn {
		// Prefix rewrite (github repo-rename shape: every path under the old
		// name moves — info/refs, objects, everything).
		for old, nw := range u.redirects {
			if p := r.URL.EscapedPath(); strings.HasPrefix(p, old) {
				u.mu.Unlock()
				http.Redirect(w, r, nw+strings.TrimPrefix(p, old), http.StatusMovedPermanently)
				return
			}
		}
	}
	u.mu.Unlock()

	if r.Header.Get("Authorization") != u.authHeader() {
		u.mu.Lock()
		u.unauth++
		u.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		http.Error(w, "test upstream: authentication required", http.StatusUnauthorized)
		return
	}
	u.mu.Lock()
	u.requests++
	u.mu.Unlock()

	serveGitHTTPBackend(w, r, u.Token)
}

// serveGitHTTPBackend execs `git http-backend` as a CGI child: request body
// streamed to its stdin (a goroutine — large pushes exceed the OS pipe
// buffer and would deadlock an inline copy), its parsed response streamed
// back. Env mirrors what a real git http server sets.
func serveGitHTTPBackend(w http.ResponseWriter, r *http.Request, _ string) {
	cmd := exec.Command("git", "http-backend")
	env := map[string]string{
		"GIT_PROJECT_ROOT":    gitProjectRoot,
		"GIT_HTTP_EXPORT_ALL": "1",
		"PATH_INFO":           r.URL.EscapedPath(),
		"QUERY_STRING":        r.URL.RawQuery,
		"REQUEST_METHOD":      r.Method,
		"CONTENT_TYPE":        r.Header.Get("Content-Type"),
		"REMOTE_ADDR":         "127.0.0.1",
		"REMOTE_USER":         "x-access-token",
	}
	if cl := r.Header.Get("Content-Length"); cl != "" {
		env["CONTENT_LENGTH"] = cl
	}
	if gp := r.Header.Get("Git-Protocol"); gp != "" {
		env["HTTP_GIT_PROTOCOL"] = gp
	}
	for _, k := range []string{"GIT_PROTOCOL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		if v := r.Header.Get(k); v != "" {
			env["HTTP_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_"))] = v
		}
	}
	for k, v := range env {
		cmd.Env = append(cmd.Environ(), k+"="+v)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		http.Error(w, "test upstream: stdin pipe: "+err.Error(), http.StatusInternalServerError)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "test upstream: stdout pipe: "+err.Error(), http.StatusInternalServerError)
		return
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		http.Error(w, "test upstream: exec git http-backend: "+err.Error(), http.StatusInternalServerError)
		return
	}
	go func() {
		_, _ = io.Copy(stdin, r.Body)
		_ = stdin.Close()
	}()

	parseCGIResponse(w, stdout)
	_ = stdout.Close()
	if err := cmd.Wait(); err != nil {
		// http-backend exits non-zero for some client aborts; only fail the
		// response when nothing was written yet.
		if rr, ok := w.(interface{ Written() bool }); !ok || !rr.Written() {
			http.Error(w, "test upstream: http-backend: "+stderr.String(), http.StatusInternalServerError)
		}
	}
}

// parseCGIResponse drains the CGI output: optional "Status: NNN ..." header,
// CGI headers until the blank line, then the payload streamed with flushes.
// bufio.Reader serves both roles: line reads for the headers, then the same
// reader (holding any buffered payload) as the body io.Reader.
func parseCGIResponse(w http.ResponseWriter, out io.Reader) {
	br := bufio.NewReader(out)
	status := 200
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			http.Error(w, "test upstream: CGI header read: "+err.Error(), http.StatusInternalServerError)
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break // end of headers
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if strings.EqualFold(name, "Status") {
			code := 200
			_, _ = fmt.Sscanf(value, "%d", &code)
			status = code
			continue
		}
		w.Header().Add(name, value)
	}
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := br.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

// gitProjectRoot is set per test by SetProjectRoot before the first request
// (the CGI env needs the absolute path, which only exists after test setup).
var gitProjectRoot string

// SetProjectRoot points the http-backend CGI at reposDir for this process.
// Tests call it once per test with their own repos dir (the proof and unit
// tests never run concurrently — ADR-0119's one-suite-at-a-time rule).
func SetProjectRoot(reposDir string) { gitProjectRoot = reposDir }
