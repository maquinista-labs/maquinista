package gitrelay

// The gate tests drive the relay the way a guest does: a REAL git client
// (separate process, real smart-HTTP stack, real chunked transfer for the
// big push) through the relay handler against a REAL `git http-backend`
// upstream that requires the host-held token. Anything less (hand-rolled
// HTTP shapes) would prove the rewriting but not the protocol.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeCreds mirrors the CredentialSource CONTRACT: Credential returns the
// ready-to-use Authorization header value (egress.EnvCredentialSource turns
// a "basic:user:pass" env value into "Basic <b64>"; this fake builds the
// same shape directly).
type fakeCreds struct {
	mu   sync.Mutex
	m    map[string]string
	errs map[string]error
}

// fakeBasic builds the ready-to-use header value for basic:user:pass.
func fakeBasic(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func (f *fakeCreds) Credential(_ context.Context, ref string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errs[ref]; err != nil {
		return "", err
	}
	return f.m[ref], nil
}

// ---------------------------------------------------------------- helpers

// gitEnv isolates the git child processes from the developer machine:
// no system config, no credential helpers (a helper answering prompts would
// mask an injection bug), no terminal prompts.
func gitEnv(home string) []string {
	return append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+filepath.Join(home, ".gitconfig"),
		"HOME="+home,
	)
}

func gitRun(t testing.TB, dir, home string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", gitWithConfig(args...)...)
	cmd.Dir = dir
	cmd.Env = gitEnv(home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

func gitRunExpectFail(t testing.TB, dir, home string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", gitWithConfig(args...)...)
	cmd.Dir = dir
	cmd.Env = gitEnv(home)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("git %s unexpectedly SUCCEEDED (want failure)\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

// gitWithConfig prepends the isolation configs (no credential helper — one
// answering prompts would mask an injection bug — plus a commit identity).
func gitWithConfig(args ...string) []string {
	return append([]string{
		"-c", "credential.helper=",
		"-c", "user.email=relay-test@maquinista.dev",
		"-c", "user.name=relay-test",
	}, args...)
}

func gitMissing(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not on PATH — roundtrip gate needs a real git client")
	}
}

// seedRepo creates reposDir/<slug>.git as a bare repo holding one commit
// with one file, the way an origin looks before any guest touches it.
func seedRepo(t testing.TB, reposDir, slug, file, content string) {
	t.Helper()
	seedRepoFiles(t, reposDir, slug, map[string]string{file: content})
}

// seedRepoFiles seeds a bare origin with an arbitrary initial tree.
func seedRepoFiles(t testing.TB, reposDir, slug string, files map[string]string) {
	t.Helper()
	seed := t.TempDir()
	gitRun(t, seed, seed, "init", "-q", "-b", "main", ".")
	for file, content := range files {
		path := filepath.Join(seed, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, seed, seed, "add", ".")
	gitRun(t, seed, seed, "commit", "-q", "-m", "seed")
	bare := filepath.Join(reposDir, slug+".git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, seed, seed, "clone", "-q", "--bare", ".", bare)
	gitRun(t, bare, seed, "symbolic-ref", "HEAD", "refs/heads/main")
}

// mountRelay starts the relay on its own listener (the guest-visible face).
func mountRelay(t testing.TB, r *Relay) string {
	t.Helper()
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv.URL
}

// fakePRCommentsAPI is a minimal GitHub REST issue-comments server: it
// requires the same Basic token shape as the git upstream, records what the
// relay sent, and returns the JSON the endpoint would. It exists to prove the
// MAQ-490 surface without a real api.github.com (which guests cannot reach).
type fakePRCommentsAPI struct {
	base string
	tok  string

	mu           sync.Mutex
	requests     int
	unauth       int
	lastMethod   string
	lastPath     string
	lastAuth     string
	lastAccept   string
	lastType     string
	lastBody     string
	postedBodies []string
}

func newFakePRCommentsAPI(t testing.TB, token string) *fakePRCommentsAPI {
	t.Helper()
	a := &fakePRCommentsAPI{tok: fakeBasic("x-access-token", token)}
	srv := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(srv.Close)
	a.base = srv.URL
	return a
}

func (a *fakePRCommentsAPI) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	a.mu.Lock()
	a.lastMethod = r.Method
	a.lastPath = r.URL.Path
	a.lastAuth = r.Header.Get("Authorization")
	a.lastAccept = r.Header.Get("Accept")
	a.lastType = r.Header.Get("Content-Type")
	a.lastBody = string(body)
	if a.lastAuth != a.tok {
		a.unauth++
		a.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="api"`)
		http.Error(w, "fake API: authentication required", http.StatusUnauthorized)
		return
	}
	a.requests++
	if r.Method == http.MethodPost {
		if !strings.Contains(string(body), `"body"`) {
			a.mu.Unlock()
			http.Error(w, "fake API: POST body is missing its body field", http.StatusBadRequest)
			return
		}
		a.postedBodies = append(a.postedBodies, string(body))
	}
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodPost {
		_, _ = w.Write([]byte(`{"id":4242,"body":"created"}`))
		return
	}
	_, _ = w.Write([]byte(`[{"id":4242,"body":"merge proposal","user":{"login":"merger"}}]`))
}

// ---------------------------------------------------------------- gates

// TestRelayCloneAndPushRoundtrip is THE gate from the ticket: fetch + push of
// a tiny repo through the relay against a local httptest git server — push
// exercised at both sizes (a normal push, and a >1MiB pack that git streams
// chunked through receive-pack, proving the no-buffering contract).
func TestRelayCloneAndPushRoundtrip(t *testing.T) {
	gitMissing(t)
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	home := t.TempDir()

	seedRepo(t, reposDir, "acme/widget", "README.md", "seed content\n")
	up := NewTestUpstream(t, reposDir, "relay-proof-token")

	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "relay-proof-token")}},
		AllowedRepos: map[string]bool{"acme/widget": true},
		Logger:       log.New(io.Discard, "", 0),
	})
	remote := mountRelay(t, relay) + "/acme/widget.git"

	// FETCH: clone the tiny repo through the relay.
	dst := filepath.Join(t.TempDir(), "widget")
	gitRun(t, filepath.Dir(dst), home, "clone", remote, dst)
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	if err != nil || string(got) != "seed content\n" {
		t.Fatalf("cloned README = %q, err %v — fetch through the relay broken", got, err)
	}

	// PUSH (small): one text commit to a scratch branch.
	if err := os.WriteFile(filepath.Join(dst, "fix.txt"), []byte("small change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dst, home, "add", ".")
	gitRun(t, dst, home, "commit", "-q", "-m", "small push")
	gitRun(t, dst, home, "push", "-q", "origin", "HEAD:refs/heads/scratch-small")

	// PUSH (large, forces chunked transfer-encoding on receive-pack): a
	// >1MiB random file pushes git past http.postBuffer into streaming mode —
	// a relay that buffers or mangles the body fails here.
	big := make([]byte, 2*1024*1024+17)
	for i := range big {
		big[i] = byte('a' + i%26)
	}
	if err := os.WriteFile(filepath.Join(dst, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dst, home, "add", ".")
	gitRun(t, dst, home, "commit", "-q", "-m", "big push")
	gitRun(t, dst, home, "push", "-q", "origin", "HEAD:refs/heads/scratch-big")

	// Ground truth on the UPSTREAM side: the bare repo carries both branches.
	bare := filepath.Join(reposDir, "acme", "widget.git")
	for _, ref := range []string{"refs/heads/scratch-small", "refs/heads/scratch-big"} {
		out, err := exec.Command("git", "--git-dir", bare, "rev-parse", "--verify", ref).CombinedOutput()
		if err != nil {
			t.Fatalf("upstream missing %s after push through relay: %v\n%s", ref, err, out)
		}
	}
	// The pushed content round-trips byte-identical.
	out, err := exec.Command("git", "--git-dir", bare, "cat-file", "-p", "refs/heads/scratch-big:big.bin").Output()
	if err != nil || string(out) != string(big) {
		t.Fatalf("big.bin on upstream != pushed bytes (len %d vs %d, err %v)", len(out), len(big), err)
	}

	reqs, unauth, _, _, lastPath := up.Stats()
	if unauth != 0 {
		t.Fatalf("%d requests hit the upstream without auth — the relay let a bare request through (silent empty-auth)", unauth)
	}
	if !strings.Contains(lastPath, "widget.git") {
		t.Fatalf("last upstream path %q — rewriting lost the repo path", lastPath)
	}
	if reqs == 0 {
		t.Fatal("no requests reached the upstream — roundtrip proved nothing")
	}
	t.Logf("roundtrip ok: clone + small push + chunked push (%d MiB) through the relay; upstream saw %d authenticated requests", 2, reqs)
}

// TestRelayFailsLoudWithoutToken: no credential source → every request is
// refused with the upstream NEVER contacted (the loud-fail gate).
func TestRelayFailsLoudWithoutToken(t *testing.T) {
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	seedRepo(t, reposDir, "acme/widget", "README.md", "x\n")
	up := NewTestUpstream(t, reposDir, "tok")

	relay, err := New(Config{UpstreamBase: up.Base, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	if cerr := relay.CheckCredential(context.Background()); cerr == nil {
		t.Fatal("CheckCredential with no source must fail loud")
	}
	relay2 := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{errs: map[string]error{"github": errors.New("MAQUINISTA_EGRESS_CRED_GITHUB not present")}},
		Logger:       log.New(io.Discard, "", 0),
	})
	if cerr := relay2.CheckCredential(context.Background()); cerr == nil {
		t.Fatal("CheckCredential with an unresolvable ref must fail loud")
	}

	for name, r := range map[string]*Relay{"no-source": relay, "unresolvable": relay2} {
		srv := httptest.NewServer(r)
		resp, err := http.Get(srv.URL + "/acme/widget.git/info/refs?service=git-upload-pack")
		if err != nil {
			t.Fatalf("%s: GET: %v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		srv.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("%s: relay served the request with no token (status %d)", name, resp.StatusCode)
		}
		if !strings.Contains(strings.ToLower(string(body)), "credential") {
			t.Fatalf("%s: refusal body says nothing about the credential: %q", name, body)
		}
	}
	reqs, unauth, _, _, _ := up.Stats()
	if reqs != 0 || unauth != 0 {
		t.Fatalf("upstream was contacted despite the missing token: %d ok, %d unauthorized", reqs, unauth)
	}
	t.Log("loud-fail ok: missing token → refusal to the client, upstream never contacted")
}

// TestRelayRepoScope: a scoped relay serves the allowed repo and refuses
// everything else BEFORE contacting the upstream.
func TestRelayRepoScope(t *testing.T) {
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	seedRepo(t, reposDir, "acme/widget", "README.md", "x\n")
	seedRepo(t, reposDir, "secret/other", "README.md", "x\n")
	up := NewTestUpstream(t, reposDir, "tok")

	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "tok")}},
		AllowedRepos: map[string]bool{"acme/widget": true},
		Logger:       log.New(io.Discard, "", 0),
	})
	base := mountRelay(t, relay)

	// Allowed repo: served.
	dst := filepath.Join(t.TempDir(), "w")
	gitRun(t, filepath.Dir(dst), t.TempDir(), "clone", base+"/acme/widget.git", dst)

	// Other repo: refused, upstream untouched.
	out := gitRunExpectFail(t, t.TempDir(), t.TempDir(),
		"clone", base+"/secret/other.git", filepath.Join(t.TempDir(), "x"))
	if !strings.Contains(out, "not allowed") {
		t.Fatalf("scope refusal lost its diagnostic:\n%s", out)
	}
	// Path that names no repo: refused when scoped.
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("scoped relay answered a non-repo path with %d, want 403", resp.StatusCode)
	}
	reqs, _, _, _, _ := up.Stats()
	if reqs == 0 {
		t.Fatal("allowed repo never reached the upstream")
	}
	t.Logf("scope ok: allowed repo served (%d upstream requests); the secret clone was refused pre-contact — a served one would have failed the test at the gitRunExpectFail above", reqs)
}

// TestRelayOverridesGuestAuth: a client-supplied Authorization header is
// REPLACED by the host-held value — the guest cannot smuggle its own
// identity (or shadow the host's) through the relay.
func TestRelayOverridesGuestAuth(t *testing.T) {
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	seedRepo(t, reposDir, "acme/widget", "README.md", "x\n")
	up := NewTestUpstream(t, reposDir, "host-token")

	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "host-token")}},
		Logger:       log.New(io.Discard, "", 0),
	})
	base := mountRelay(t, relay)

	req, _ := http.NewRequest("GET", base+"/acme/widget.git/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("guest", "guest-password") // smuggled credentials
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d — guest-smuggled auth must be replaced, not dropped (a dropped header = 401)", resp.StatusCode)
	}
	_, _, _, lastAuth, _ := up.Stats()
	if lastAuth != fakeBasic("x-access-token", "host-token") {
		t.Fatalf("upstream saw Authorization %q, want the host-held %q", lastAuth, fakeBasic("x-access-token", "host-token"))
	}
	t.Log("auth override ok: guest Authorization replaced by the host-held token")
}

// TestRelayFollowsSameHostRedirectRefusesCrossHost: github repo renames
// (301 on the same host) are followed INSIDE the relay with auth re-attached;
// a redirect that leaves the upstream host is refused loudly — the guest
// could never chase it (its next hop would be a refused CONNECT).
func TestRelayFollowsSameHostRedirectRefusesCrossHost(t *testing.T) {
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	seedRepo(t, reposDir, "acme/renamed", "README.md", "renamed repo\n")
	up := NewTestUpstream(t, reposDir, "tok")
	up.SetRedirects(map[string]string{"/acme/old.git/": "/acme/renamed.git/"})

	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "tok")}},
		Logger:       log.New(io.Discard, "", 0),
	})
	base := mountRelay(t, relay)

	// Same-host rename: transparent to the guest.
	dst := filepath.Join(t.TempDir(), "r")
	gitRun(t, filepath.Dir(dst), t.TempDir(), "clone", base+"/acme/old.git", dst)
	got, err := os.ReadFile(filepath.Join(dst, "README.md"))
	if err != nil || string(got) != "renamed repo\n" {
		t.Fatalf("rename-follow clone got %q (err %v) — the relay did not follow the same-host 301", got, err)
	}

	// Cross-host redirect: refused, body says so, no leak of the hop.
	cross := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal", http.StatusMovedPermanently)
	}))
	defer cross.Close()
	relay2 := MustNew(Config{
		UpstreamBase: cross.URL,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "tok")}},
		Logger:       log.New(io.Discard, "", 0),
	})
	resp, err := http.Get(mountRelay(t, relay2) + "/acme/widget.git/info/refs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("cross-host redirect passed as %d, want 502", resp.StatusCode)
	}
	if !strings.Contains(string(body), "redirect") {
		t.Fatalf("refusal body lost the redirect diagnostic: %q", body)
	}
	t.Log("redirects ok: same-host followed with auth re-attached; cross-host refused loudly")
}

// TestRelayPRCommentsAPI is the MAQ-490 gate: the two shell commands a
// merger leg runs from inside a VM — GET the PR conversation, POST the merge
// proposal — through git.relay, with the host-held token injected and the
// egress allowlist untouched (the guest never names api.github.com).
func TestRelayPRCommentsAPI(t *testing.T) {
	token := "pr-comments-proof-token"
	api := newFakePRCommentsAPI(t, token)
	relay := MustNew(Config{
		APIBase:      api.base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", token)}},
		AllowedRepos: map[string]bool{"acme/widget": true},
		Logger:       log.New(io.Discard, "", 0),
	})
	base := mountRelay(t, relay)

	// (1) LIST the PR conversation comments.
	resp, err := http.Get(base + "/acme/widget/pulls/286/comments")
	if err != nil {
		t.Fatalf("GET PR comments: %v", err)
	}
	listBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET PR comments status %d, want 200: %q", resp.StatusCode, listBody)
	}
	if !strings.Contains(string(listBody), "merge proposal") {
		t.Fatalf("GET PR comments body = %q, want the API JSON forwarded", listBody)
	}
	api.mu.Lock()
	if api.requests != 1 || api.unauth != 0 {
		api.mu.Unlock()
		t.Fatalf("API saw %d authenticated / %d bare requests, want 1/0", api.requests, api.unauth)
	}
	if api.lastPath != "/repos/acme/widget/issues/286/comments" {
		api.mu.Unlock()
		t.Fatalf("API path = %q, want /repos/acme/widget/issues/286/comments", api.lastPath)
	}
	if api.lastAuth != fakeBasic("x-access-token", token) {
		api.mu.Unlock()
		t.Fatalf("API auth = %q, want the host-held token", api.lastAuth)
	}
	if api.lastAccept != "application/vnd.github+json" {
		api.mu.Unlock()
		t.Fatalf("API Accept = %q, want the GitHub JSON media type", api.lastAccept)
	}
	api.mu.Unlock()

	// (2) POST the merge proposal (git's optional .git suffix also parses).
	payload := `{"body":"## Merge proposal\n\nGate green."}`
	resp, err = http.Post(base+"/acme/widget.git/pulls/286/comments", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("POST PR comment: %v", err)
	}
	postBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST PR comment status %d, want 200: %q", resp.StatusCode, postBody)
	}
	if !strings.Contains(string(postBody), `"body":"created"`) {
		t.Fatalf("POST PR comment body = %q, want the created comment JSON", postBody)
	}
	api.mu.Lock()
	if len(api.postedBodies) != 1 || api.postedBodies[0] != payload {
		api.mu.Unlock()
		t.Fatalf("API received bodies %q, want the guest payload verbatim", api.postedBodies)
	}
	if api.lastMethod != http.MethodPost || api.lastType != "application/json" {
		api.mu.Unlock()
		t.Fatalf("API POST method/content-type = %q/%q", api.lastMethod, api.lastType)
	}
	api.mu.Unlock()

	// (3) Cross-repo is refused BEFORE the API contact (scope fail-closed).
	resp, err = http.Get(base + "/secret/other/pulls/286/comments")
	if err != nil {
		t.Fatalf("out-of-scope GET: %v", err)
	}
	denyBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("out-of-scope PR comments answered %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(string(denyBody), "not allowed") {
		t.Fatalf("scope refusal lost its diagnostic: %q", denyBody)
	}
	api.mu.Lock()
	if api.requests != 2 {
		api.mu.Unlock()
		t.Fatalf("API was contacted for an out-of-scope repo (requests=%d)", api.requests)
	}
	api.mu.Unlock()

	// (4) A malformed API path does not fall through to the git upstream.
	resp, err = http.Get(base + "/acme/widget/pulls/not-a-number/comments")
	if err != nil {
		t.Fatalf("malformed GET: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("malformed PR-comments path answered %d, want 404", resp.StatusCode)
	}

	// (5) Only GET/POST are part of the contract.
	req, _ := http.NewRequest(http.MethodPut, base+"/acme/widget/pulls/286/comments", strings.NewReader(`{"body":"x"}`))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("PUT PR comments answered %d, want 405", resp.StatusCode)
	}

	api.mu.Lock()
	if api.requests != 2 {
		api.mu.Unlock()
		t.Fatalf("refused paths reached the API (requests=%d, want 2)", api.requests)
	}
	api.mu.Unlock()
	t.Log("PR comments ok: scoped GET + POST through git.relay, host token injected, API never named by the guest")
}

// pktLine encodes one git pkt-line (4 hex length bytes + payload).
func pktLine(payload string) []byte {
	return append([]byte(fmt.Sprintf("%04x", len(payload)+4)), payload...)
}

// TestParseReceivePackPackOffset pins the offset returned to
// indexIncomingPack: after the command/push-option sections and the
// bufio.Reader's read-ahead, the section reader must start exactly at PACK,
// not at (delivered - buffered).
func TestParseReceivePackPackOffset(t *testing.T) {
	cmd := pktLine(strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/scratch\x00 report-status\n")
	cmdSection := append(append([]byte{}, cmd...), []byte("0000")...)
	optionSection := append(pktLine("ci.skip\n"), []byte("0000")...)
	pack := []byte("PACK\x00\x00\x00\x02" + strings.Repeat("pack-bytes-", 700))
	body := append(append(append([]byte{}, cmdSection...), optionSection...), pack...)

	f, err := os.CreateTemp(t.TempDir(), "receive-pack-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	cmds, _, _, offset, err := parseReceivePack(f)
	if err != nil {
		t.Fatalf("parseReceivePack: %v", err)
	}
	if len(cmds) != 1 || cmds[0].ref != "refs/heads/scratch" {
		t.Fatalf("commands = %+v, want one refs/heads/scratch update", cmds)
	}
	want := int64(len(cmdSection) + len(optionSection))
	if offset != want {
		t.Fatalf("pack offset = %d, want %d (command section is %d, options %d, pack %d)", offset, want, len(cmdSection), len(optionSection), len(pack))
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var sig [4]byte
	if _, err := io.ReadFull(f, sig[:]); err != nil {
		t.Fatal(err)
	}
	if string(sig[:]) != "PACK" {
		t.Fatalf("bytes at pack offset = %q, want PACK", sig[:])
	}
}

// TestGuardRefusesOversizedReceivePack: the spool cap is enforced from the
// declared Content-Length before any bytes are copied to host temp space.
func TestGuardRefusesOversizedReceivePack(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://git.relay/acme/widget.git/git-receive-pack", http.NoBody)
	req.ContentLength = maxReceivePackSpoolBytes + 1
	relay := MustNew(Config{Logger: log.New(io.Discard, "", 0)})
	_, err := relay.guardReceivePack(req, "tok")
	var ge *githubGuardError
	if !errors.As(err, &ge) || ge.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("guardReceivePack oversized = %v, want githubGuardError status 413", err)
	}
}

func TestSlugFromRemoteURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://github.com/acme/widget.git", "acme/widget"},
		{"https://github.com/acme/widget", "acme/widget"},
		{"git@github.com:acme/widget.git", "acme/widget"},
		{"ssh://git@github.com:2222/acme/widget.git", "acme/widget"},
		{"http://git.relay/acme/widget.git", "acme/widget"},
		{"https://user:tok@github.com/acme/widget.git", "acme/widget"},
		{"/home/dev/code/widget", ""},
		{"", ""},
		{"https://github.com/justone", ""},
	}
	for _, c := range cases {
		if got := SlugFromRemoteURL(c.in); got != c.want {
			t.Errorf("SlugFromRemoteURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got, want := RemoteURL("acme/widget"), "http://git.relay/acme/widget.git"; got != want {
		t.Errorf("RemoteURL = %q, want %q", got, want)
	}
	if got, want := PRCommentsURL("acme/widget", 286), "http://git.relay/acme/widget/pulls/286/comments"; got != want {
		t.Errorf("PRCommentsURL = %q, want %q", got, want)
	}
}

func TestOriginSlug(t *testing.T) {
	gitMissing(t)
	dir := t.TempDir()
	gitRun(t, dir, t.TempDir(), "init", "-q", "-b", "main", ".")
	if _, err := OriginSlug(context.Background(), dir); err == nil {
		t.Fatal("repo with no origin must error")
	}
	gitRun(t, dir, t.TempDir(), "remote", "add", "origin", "git@github.com:acme/widget.git")
	slug, err := OriginSlug(context.Background(), dir)
	if err != nil || slug != "acme/widget" {
		t.Fatalf("OriginSlug = %q, %v; want acme/widget, nil", slug, err)
	}
	if _, err := OriginSlug(context.Background(), ""); err == nil {
		t.Fatal("empty dir must error")
	}
}

// TestRemoteURLShape pins the guest-facing contract the spawn wiring exports.

// TestRelayRejectsGithubWorkflowPush (MAQ-496): a receive-pack touching
// .github/** is refused AT the relay with a message naming the workflow-scope
// limit; the upstream never receives the push. Covers both an existing branch
// (old tip diff) and a new branch (base located through the pushed pack).
func TestRelayRejectsGithubWorkflowPush(t *testing.T) {
	gitMissing(t)
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	home := t.TempDir()

	seedRepo(t, reposDir, "acme/widget", "README.md", "seed content\n")
	up := NewTestUpstream(t, reposDir, "workflow-token")

	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "workflow-token")}},
		AllowedRepos: map[string]bool{"acme/widget": true},
		Logger:       log.New(io.Discard, "", 0),
	})
	remote := mountRelay(t, relay) + "/acme/widget.git"
	dst := filepath.Join(t.TempDir(), "widget")
	gitRun(t, filepath.Dir(dst), home, "clone", remote, dst)

	if err := os.MkdirAll(filepath.Join(dst, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, ".github", "workflows", "proof.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dst, home, "add", ".")
	gitRun(t, dst, home, "commit", "-q", "-m", "proof workflow")

	for _, ref := range []string{"HEAD:refs/heads/proof-new", "HEAD:refs/heads/main"} {
		out := gitRunExpectFail(t, dst, home, "push", "origin", ref)
		if !strings.Contains(out, ".github") || !strings.Contains(strings.ToLower(out), "workflow") {
			t.Fatalf("push %s refusal lost the .github/workflow-scope diagnostic:\n%s", ref, out)
		}
	}

	bare := filepath.Join(reposDir, "acme", "widget.git")
	if out, err := exec.Command("git", "--git-dir", bare, "rev-parse", "--verify", "refs/heads/proof-new").CombinedOutput(); err == nil {
		t.Fatalf("rejected .github branch reached the upstream: %s", out)
	}
	mainTip, err := exec.Command("git", "--git-dir", bare, "rev-parse", "refs/heads/main").Output()
	if err != nil {
		t.Fatal(err)
	}
	wantMain := strings.TrimSpace(gitRun(t, dst, home, "rev-parse", "HEAD^"))
	if strings.TrimSpace(string(mainTip)) != wantMain {
		t.Fatalf("rejected .github update moved upstream main: got %s want %s", mainTip, wantMain)
	}
	t.Log("github guard ok: .github workflow push refused at the relay; upstream refs untouched")
}

// TestRelayAllowsMixedPushWhenGithubUnchanged (MAQ-496 regression): a repo
// that already carries .github must accept normal code pushes, including a
// new branch, because the diff base is the remote tip, not the empty tree.
func TestRelayAllowsMixedPushWhenGithubUnchanged(t *testing.T) {
	gitMissing(t)
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	home := t.TempDir()

	seedRepoFiles(t, reposDir, "acme/widget", map[string]string{
		"README.md":                      "seed content\n",
		".github/workflows/existing.yml": "on: pull_request\n",
	})
	up := NewTestUpstream(t, reposDir, "tok")

	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "tok")}},
		AllowedRepos: map[string]bool{"acme/widget": true},
		Logger:       log.New(io.Discard, "", 0),
	})
	remote := mountRelay(t, relay) + "/acme/widget.git"
	dst := filepath.Join(t.TempDir(), "widget")
	gitRun(t, filepath.Dir(dst), home, "clone", remote, dst)

	for _, f := range []string{"fix.txt", "docs/notes.md"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, f), []byte(f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRun(t, dst, home, "add", ".")
	gitRun(t, dst, home, "commit", "-q", "-m", "mixed code change")

	gitRun(t, dst, home, "push", "-q", "origin", "HEAD:refs/heads/scratch-mixed")
	gitRun(t, dst, home, "push", "-q", "origin", "HEAD:main")

	bare := filepath.Join(reposDir, "acme", "widget.git")
	for _, ref := range []string{"refs/heads/scratch-mixed", "refs/heads/main"} {
		if out, err := exec.Command("git", "--git-dir", bare, "rev-parse", "--verify", ref).CombinedOutput(); err != nil {
			t.Fatalf("normal push missing %s after relay guard: %v\n%s", ref, err, out)
		}
	}
	t.Log("github guard regression ok: unchanged .github tree does not block code pushes (new and existing branch)")
}

// TestRelayAllowsRebasedForcePushWithOlderDeltaBase (MAQ-496): a force push
// whose new commit is rebased onto an older commit sends a thin pack that can
// delta against a blob which is NOT in the old tip's depth-1 tree. The guard
// must deepen the inspection fetch and index it, or a legitimate rebase would
// fail closed with 502.
func TestRelayAllowsRebasedForcePushWithOlderDeltaBase(t *testing.T) {
	gitMissing(t)
	reposDir := t.TempDir()
	SetProjectRoot(reposDir)
	home := t.TempDir()

	// Build an origin whose main tip (B) has a big file completely different
	// from the older commit A. The rebased commit C is based on A and touches
	// that file, so git's thin pack prefers A's blob as the delta base.
	work := t.TempDir()
	gitRun(t, work, home, "init", "-q", "-b", "main", ".")
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repetitive := func(marker string) []byte {
		return []byte(strings.Repeat(strings.Repeat("A", 80)+marker, 2000) + "\n")
	}
	write("big.bin", repetitive("B"))
	gitRun(t, work, home, "add", ".")
	gitRun(t, work, home, "commit", "-q", "-m", "A")
	oldBase := strings.TrimSpace(gitRun(t, work, home, "rev-parse", "HEAD"))

	randomBig := make([]byte, 160000)
	x := uint32(7)
	for i := range randomBig {
		x = x*1103515245 + 12345
		randomBig[i] = byte(33 + int(x%90))
	}
	write("big.bin", randomBig)
	gitRun(t, work, home, "add", ".")
	gitRun(t, work, home, "commit", "-q", "-m", "B")

	bare := filepath.Join(reposDir, "acme", "widget.git")
	if err := os.MkdirAll(filepath.Dir(bare), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, work, home, "clone", "-q", "--bare", ".", bare)
	gitRun(t, bare, home, "symbolic-ref", "HEAD", "refs/heads/main")

	up := NewTestUpstream(t, reposDir, "tok")
	relay := MustNew(Config{
		UpstreamBase: up.Base,
		Creds:        &fakeCreds{m: map[string]string{"github": fakeBasic("x-access-token", "tok")}},
		AllowedRepos: map[string]bool{"acme/widget": true},
		Logger:       log.New(io.Discard, "", 0),
	})
	remote := mountRelay(t, relay) + "/acme/widget.git"
	dst := filepath.Join(t.TempDir(), "widget")
	gitRun(t, filepath.Dir(dst), home, "clone", remote, dst)

	// Rebase onto A: C's big file is similar to A's, not to main's B.
	gitRun(t, dst, home, "checkout", "-q", oldBase)
	if err := os.WriteFile(filepath.Join(dst, "big.bin"), repetitive("C"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "new.txt"), []byte("new file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dst, home, "add", ".")
	gitRun(t, dst, home, "commit", "-q", "-m", "C rebased onto A")
	newTip := strings.TrimSpace(gitRun(t, dst, home, "rev-parse", "HEAD"))

	gitRun(t, dst, home, "-c", "push.thin=true", "push", "--force", "-q", "origin", "HEAD:main")

	got, err := exec.Command("git", "--git-dir", bare, "rev-parse", "refs/heads/main").Output()
	if err != nil {
		t.Fatalf("force push did not update upstream main: %v", err)
	}
	if strings.TrimSpace(string(got)) != newTip {
		t.Fatalf("upstream main = %s, want force-pushed %s", strings.TrimSpace(string(got)), newTip)
	}
	t.Log("github guard ok: rebased force push with an older thin-pack delta base passed inspection and reached upstream")
}
