// Package gitrelay implements the host-side credentialed git relay
// (MAQ-302, ADR-0021 unblock #1): a guest can fetch and push the task branch
// with ZERO credentials inside the VM.
//
// The credential wall (ADR-0021 §Context wall 1): guests hold no tokens, the
// egress proxy refuses CONNECT for credentialed hosts BY DESIGN, and GitHub
// forces http→https — so a credentialed push from a guest is fail-closed
// blocked through the plain egress proxy. The relay closes that gap without
// weakening the egress model: it rides the SAME channel (guest git →
// loopback proxy 3128 → vsock 5004 → host egress proxy), where the guest sees
//
//	http://git.relay/<org>/<repo>.git          (plain HTTP, smart-HTTP v1)
//
// and the relay — an in-process http.Handler mounted on the egress Proxy's
// LocalRoutes — rewrites each request to
//
//	https://github.com/<org>/<repo>.git/...    (same path, same query)
//
// injecting the HOST-held token (MAQUINISTA_EGRESS_CRED_<REF>, resolved
// through the same CredentialSource the egress proxy uses) and streaming both
// directions. TLS, the token and every credential decision stay on the host;
// the guest sees only plain http and never holds anything to leak.
//
// MAQ-490 adds the PR-comment JSON surface a merger leg needs to read a PR
// thread and post its merge proposal from inside a VM (where no `gh` binary
// exists; since MAQ-501 the merger role profile separately seeds a
// credentialed api.github.com allowlist row):
//
//	GET  http://git.relay/<org>/<repo>/pulls/<n>/comments
//	POST http://git.relay/<org>/<repo>/pulls/<n>/comments   {"body":"…"}
//
// These map to GitHub's issue-comment REST API (PRs are issues: the same
// conversation `gh pr comment` writes to) and use the SAME scoped relay and
// host-held token as git. The relay itself never widens the guest egress
// allowlist — its JSON endpoints are served in-process for the git.relay
// row; any api.github.com rule is a separate per-role agentspawn seed
// (MAQ-501). Because the path names the repo, the existing fail-closed
// scope check applies before any API contact; the endpoint shape is exact
// (no arbitrary API proxying).
//
// Contract (ticket gates):
//
//   - Fail loud when the token is missing: a log line plus a refusal to the
//     git client — never a silent empty-auth pass-through, never a bare
//     request to the upstream.
//   - Guest-supplied credentials never reach the upstream: any Authorization
//     header the client sent is REPLACED by the host-held value (a guest must
//     not be able to smuggle tokens out, nor shadow the host's identity).
//   - Repo scoping: AllowedRepos (owner/repo slugs) bounds what the relay
//     will serve — the host-held PAT must not become an open proxy to every
//     repo it can reach. Empty set = unrestricted (tests / public proofs).
//   - Push (smart-HTTP receive-pack) streams: chunked request bodies pass
//     through without buffering, responses flush progressively. Exception
//     (MAQ-496): a receive-pack POST is spooled to a temp file first so the
//     relay can refuse a push touching .github/** BEFORE the upstream call;
//     the same bytes are then forwarded, and every other method still streams.
//     The spool is capped (maxReceivePackSpoolBytes) so a guest cannot fill
//     the host's temp filesystem; an oversized push is refused with 413.
//     Inspection fetches scope the host token to the upstream scheme+host, so
//     a cross-host redirect cannot carry it outside the relay's redirect guard.
//   - Guest pushes may not change .github/** (CI/workflow files). They are
//     host/CI-managed and the host token has no GitHub workflow scope, so
//     GitHub would reject the push anyway. The relay spools and diffs the
//     receive-pack tree (old..new, or the new branch's remote base) and
//     refuses inside the receive-pack protocol, naming the reason in the
//     guest-visible `remote:` output; normal code pushes — including a new
//     branch in a repo that already carries .github — pass.
//   - Same-host upstream redirects (github repo renames) are followed INSIDE
//     the relay, re-attaching the credential; a redirect away from the
//     upstream host is refused loudly — the guest could never follow it (its
//     URL is a git.relay URL; a Location to https://github.com would die as a
//     refused CONNECT on the next hop).
//
// PR creation is explicitly OUT of scope (MAQ-298's completion channel).
package gitrelay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
)

// Host is the guest-facing virtual hostname for the relay. Egress rules are
// written against it (sandbox_egress_rules row host='git.relay') and guest
// remotes are built from it (RemoteURL). It is a name only — nothing on the
// host or in any VM resolves it; only the egress proxy's LocalRoutes table
// gives it meaning.
const Host = "git.relay"

// DefaultCredRef is the credential_ref the relay resolves by default:
// MAQUINISTA_EGRESS_CRED_GITHUB on the EnvCredentialSource. The production
// box convention also spells it MAQUINISTA_EGRESS_CRED_GH; EnvCredentialSource
// treats the two as aliases of the same credential (canonical key first), so
// either env naming arms guest pushes. The value form
// for git smart-HTTP is "basic:x-access-token:<PAT>" (github's git auth is
// Basic with the PAT as password — "x-access-token:<PAT>" also works and is
// the documented machine-user form; EnvCredentialSource's basic: encoding
// covers both).
const DefaultCredRef = "github"

// CredentialSource resolves credential_refs host-side. Structurally identical
// to egress.CredentialSource — egress.EnvCredentialSource satisfies it, so
// the wiring hands the SAME source to both (no new secret resolution path).
type CredentialSource interface {
	Credential(ctx context.Context, ref string) (string, error)
}

// errRedirectCrossHost marks an upstream redirect that leaves the upstream
// host: the guest could never follow it (git.relay speaks no DNS), so the
// relay refuses loudly instead of leaking the hop or stranding the client.
var errRedirectCrossHost = errors.New("git relay: upstream redirect left the upstream host")

// Config wires a Relay. The zero-value Creds means every request fails loud
// (correct but useless); production wiring passes egress.NewEnvCredentialSource().
type Config struct {
	// UpstreamBase is the git server the relay fronts. Default https://github.com.
	UpstreamBase string
	// APIBase is the REST API the PR-comment endpoints call. Default
	// https://api.github.com. It stays host-side: the guest names git.relay
	// for this surface, so the relay itself never widens the egress allowlist.
	APIBase string
	// CredRef names the host-held credential. Default DefaultCredRef ("github").
	CredRef string
	// Creds resolves CredRef host-side. Never empty in production.
	Creds CredentialSource
	// AllowedRepos bounds the owner/repo slugs the relay serves; empty =
	// unrestricted. Scoping is enforced per request (loud 403) BEFORE any
	// upstream contact.
	AllowedRepos map[string]bool
	// Logger receives the loud lines (token missing, scope refusals,
	// cross-host redirects). Nil → log.Printf is used... which this package
	// avoids: a nil Logger means DISCARD. Production always wires a logger;
	// the box proof and tests pass one that surfaces to the test log.
	Logger *log.Logger
	// Client overrides the upstream HTTP client (tests). Nil → the default
	// streaming client with the same-host redirect policy.
	Client *http.Client
}

// Relay is the host-side git smart-HTTP relay. It is an http.Handler: the
// egress Proxy invokes it in-process for hosts in its LocalRoutes table
// (wired to Host by the orchestrator's egressFactory), so the relay never
// needs its own listener in production — only tests and the box proof stand
// one up.
type Relay struct {
	base     *url.URL
	apiBase  *url.URL
	credRef  string
	creds    CredentialSource
	allowed  map[string]bool
	logger   *log.Logger
	client   *http.Client
	upstream string // display form for log lines
	apiHost  string // display form for API log lines
}

// New builds a Relay from cfg, applying defaults and validating UpstreamBase
// eagerly (a bad base must fail at wiring time, not as a surprise per request).
func New(cfg Config) (*Relay, error) {
	base := cfg.UpstreamBase
	if strings.TrimSpace(base) == "" {
		base = "https://github.com"
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("gitrelay: bad upstream base %q", base)
	}
	api := cfg.APIBase
	if strings.TrimSpace(api) == "" {
		api = "https://api.github.com"
	}
	au, err := url.Parse(api)
	if err != nil || au.Scheme == "" || au.Host == "" {
		return nil, fmt.Errorf("gitrelay: bad API base %q", api)
	}
	credRef := cfg.CredRef
	if credRef == "" {
		credRef = DefaultCredRef
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	r := &Relay{
		base:     u,
		apiBase:  au,
		credRef:  credRef,
		creds:    cfg.Creds,
		allowed:  cfg.AllowedRepos,
		logger:   logger,
		upstream: u.Host,
		apiHost:  au.Host,
	}
	r.client = cfg.Client
	if r.client == nil {
		r.client = &http.Client{
			// Redirects are followed HERE, inside the relay (the guest must
			// never see a Location it cannot chase), with the per-hop policy
			// below re-attaching the credential. Cap the chain like the
			// egress proxy does.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("git relay: too many upstream redirects")
				}
				if req.URL.Host != via[0].URL.Host {
					return errRedirectCrossHost
				}
				// Same host: re-attach the credential for the hop (the
				// stdlib strips Authorization on cross-host only, but an
				// explicit set documents intent and survives any stdlib
				// change).
				if len(via) > 0 && via[0].Header != nil {
					req.Header.Set("Authorization", via[0].Header.Get("Authorization"))
				}
				return nil
			},
		}
	}
	return r, nil
}

// MustNew is New for wiring sites where a bad base is programmer error.
func MustNew(cfg Config) *Relay {
	r, err := New(cfg)
	if err != nil {
		panic(err)
	}
	return r
}

// CheckCredential resolves the credential once at wiring time so a missing
// token is a STARTUP log line (loud, named), not something the first git
// clone discovers. Requests re-resolve per call: a token arriving later (env
// rotation under a supervisor) works without a restart.
func (r *Relay) CheckCredential(ctx context.Context) error {
	if r.creds == nil {
		err := fmt.Errorf("gitrelay: no credential source configured")
		r.logger.Printf("GIT RELAY FAIL: %v — every git.relay request will be refused (no silent empty-auth)", err)
		return err
	}
	if _, err := r.creds.Credential(ctx, r.credRef); err != nil {
		r.logger.Printf("GIT RELAY FAIL: credential %q unresolvable: %v — every git.relay request will be refused (no silent empty-auth)", r.credRef, err)
		return err
	}
	r.logger.Printf("git relay: credential %q resolved ok (value never logged)", r.credRef)
	return nil
}

// ServeHTTP serves one guest git request: scope check → credential resolve
// (loud failure, upstream untouched) → rewritten upstream call (auth
// injected, both directions streamed).
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.EscapedPath()

	// MAQ-490: the PR-comment JSON surface. Exact path shape only — this is
	// not an arbitrary api.github.com proxy. Scoping happens inside the
	// handler before the API is contacted (same AllowedRepos set as git).
	if pc, ok := parsePRCommentsPath(req.URL.Path); ok {
		r.servePRComments(w, req, pc)
		return
	}
	if namesPRCommentsPath(req.URL.Path) {
		r.logger.Printf("GIT RELAY REFUSED: malformed PR-comments path %q (want /<owner>/<repo>/pulls/<n>/comments)", path)
		http.Error(w, "git relay: PR-comments path must be /<owner>/<repo>/pulls/<n>/comments", http.StatusNotFound)
		return
	}

	// Repo scoping first: the slug decides whether this agent may touch the
	// repo at all, before any credential work or upstream contact.
	if slug, ok := slugFromPath(path); ok {
		if len(r.allowed) > 0 && !r.allowed[slug] {
			r.logger.Printf("GIT RELAY REFUSED: repo %q is not in the allowed set for this agent (path %q)", slug, path)
			http.Error(w, fmt.Sprintf("git relay: repo %q is not allowed for this agent", slug), http.StatusForbidden)
			return
		}
	} else if len(r.allowed) > 0 {
		// Scoped relay + path that does not name a repo: refuse (scoped
		// deployments serve repos, not RPC surfaces).
		r.logger.Printf("GIT RELAY REFUSED: path %q names no owner/repo and this agent's relay is scoped", path)
		http.Error(w, "git relay: path names no repository", http.StatusForbidden)
		return
	}

	// Host-held credential. Missing token = loud refusal with the upstream
	// never contacted: an anonymous request to a credentialed host would
	// read as a broken token upstream (and leak that the guest exists).
	tok, err := r.credential(req.Context())
	if err != nil {
		r.logger.Printf("GIT RELAY FAIL: %v (path %q) — refusing, upstream untouched", err, path)
		http.Error(w, "git relay: host credential unavailable; refusing the request (no silent empty-auth)", http.StatusBadGateway)
		return
	}

	// MAQ-496: refuse .github/** pushes at the relay, before receive-pack
	// reaches the upstream. The guard spools the request and leaves req.Body
	// positioned at 0 so the forwarding path below sends it byte-for-byte.
	if isReceivePackRequest(req, path) {
		cleanup, gerr := r.guardReceivePack(req, tok)
		if cleanup != nil {
			defer cleanup()
		}
		if gerr != nil {
			var ge *githubGuardError
			if errors.As(gerr, &ge) && ge.status == http.StatusForbidden && len(ge.cmds) > 0 {
				// Refuse INSIDE the receive-pack protocol so git prints the
				// reason (a bare 403 body is invisible to the guest).
				r.logger.Printf("GIT RELAY REFUSED push (%s): %v", path, gerr)
				writeReceivePackRefusal(w, ge.cmds, ge.sideband, gerr.Error())
				return
			}
			status := http.StatusBadGateway
			if errors.As(gerr, &ge) {
				status = ge.status
			}
			r.logger.Printf("GIT RELAY REFUSED push (%s): %v", path, gerr)
			http.Error(w, gerr.Error(), status)
			return
		}
	}

	up := *r.base
	up.Path = path
	up.RawQuery = req.URL.RawQuery

	out, err := http.NewRequestWithContext(req.Context(), req.Method, up.String(), req.Body)
	if err != nil {
		r.logger.Printf("GIT RELAY FAIL: build upstream request for %q: %v", path, err)
		http.Error(w, "git relay: cannot build the upstream request", http.StatusBadGateway)
		return
	}
	out.ContentLength = req.ContentLength // -1 (chunked) stays chunked: streaming both ways
	out.Header = upstreamHeaders(req.Header)
	// The HOST decides the identity: guest-supplied auth is stripped, the
	// host-held value is the only Authorization that ever reaches upstream.
	out.Header.Set("Authorization", tok)

	resp, err := r.client.Do(out)
	if err != nil {
		if errors.Is(err, errRedirectCrossHost) {
			r.logger.Printf("GIT RELAY FAIL: upstream redirect left %q (path %q) — refused loudly; the guest could not follow it anyway", r.upstream, path)
			http.Error(w, "git relay: upstream redirect away from the git server refused", http.StatusBadGateway)
			return
		}
		r.logger.Printf("GIT RELAY FAIL: upstream %s for %q: %v", r.upstream, path, err)
		http.Error(w, "git relay: upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copyResponse(w, resp)
	r.logger.Printf("git relay: %s %s -> %d (%d bytes)", req.Method, path, resp.StatusCode, resp.ContentLength)
}

// PRCommentsRequest is the parsed MAQ-490 guest path. Only this exact shape
// reaches GitHub's REST API: /<owner>/<repo>[/.git]/pulls/<n>/comments.
type PRCommentsRequest struct {
	Slug string
	PR   int
}

// parsePRCommentsPath parses the guest-facing PR-comment endpoint. The repo
// may carry git's optional .git suffix (guests already know that spelling
// from MAQUINISTA_GIT_REMOTE); anything beyond the exact shape is not an API
// request. PR numbers are positive integers only.
func parsePRCommentsPath(path string) (PRCommentsRequest, bool) {
	p := strings.Trim(path, "/")
	segs := strings.Split(p, "/")
	if len(segs) != 5 || segs[0] == "" || segs[2] != "pulls" || segs[4] != "comments" {
		return PRCommentsRequest{}, false
	}
	repo := strings.TrimSuffix(segs[1], ".git")
	if repo == "" {
		return PRCommentsRequest{}, false
	}
	n, err := strconv.Atoi(segs[3])
	if err != nil || n <= 0 {
		return PRCommentsRequest{}, false
	}
	return PRCommentsRequest{Slug: segs[0] + "/" + repo, PR: n}, true
}

// namesPRCommentsPath reports whether a path LOOKS like the PR-comment
// surface but does not parse (wrong segment count, non-numeric PR). Such a
// request must not fall through to the git upstream: a typo'd API call would
// otherwise receive an HTML/git 404 and send the leg hunting again.
func namesPRCommentsPath(path string) bool {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	return len(segs) >= 3 && segs[2] == "pulls"
}

// servePRComments serves the MAQ-490 JSON endpoints:
//
//	GET  /<owner>/<repo>/pulls/<n>/comments  -> GitHub issue comments (the
//	     PR conversation: what `gh pr comment` writes and the merger reads)
//	POST /<owner>/<repo>/pulls/<n>/comments  -> create one issue comment;
//	     the guest body is the GitHub JSON payload ({"body":"…"})
//
// The API base is host-side. The guest names git.relay, not api.github.com,
// for this surface; the relay does not add any allowlist row. Scope +
// credential failures are loud and happen before any upstream contact,
// exactly like the git path.
func (r *Relay) servePRComments(w http.ResponseWriter, req *http.Request, pc PRCommentsRequest) {
	if len(r.allowed) > 0 && !r.allowed[pc.Slug] {
		r.logger.Printf("GIT RELAY REFUSED: PR comment on repo %q is not in the allowed set for this agent (path %q)", pc.Slug, req.URL.EscapedPath())
		http.Error(w, fmt.Sprintf("git relay: repo %q is not allowed for this agent", pc.Slug), http.StatusForbidden)
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodPost {
		http.Error(w, "git relay: PR-comments endpoint supports GET and POST only", http.StatusMethodNotAllowed)
		return
	}

	tok, err := r.credential(req.Context())
	if err != nil {
		r.logger.Printf("GIT RELAY FAIL: %v (PR comments %s#%d) — refusing, API untouched", err, pc.Slug, pc.PR)
		http.Error(w, "git relay: host credential unavailable; refusing the request (no silent empty-auth)", http.StatusBadGateway)
		return
	}

	up := *r.apiBase
	up.Path = "/repos/" + pc.Slug + "/issues/" + strconv.Itoa(pc.PR) + "/comments"
	up.RawQuery = "per_page=100"

	out, err := http.NewRequestWithContext(req.Context(), req.Method, up.String(), req.Body)
	if err != nil {
		r.logger.Printf("GIT RELAY FAIL: build PR-comments request for %s#%d: %v", pc.Slug, pc.PR, err)
		http.Error(w, "git relay: cannot build the API request", http.StatusBadGateway)
		return
	}
	out.ContentLength = req.ContentLength
	out.Header = upstreamHeaders(req.Header)
	out.Header.Set("Authorization", tok)
	// The endpoint is JSON by contract; guests should not need to remember
	// GitHub's vendor media type. Accept/Content-Type are host defaults only
	// when the guest did not set them.
	if out.Header.Get("Accept") == "" {
		out.Header.Set("Accept", "application/vnd.github+json")
	}
	if req.Method == http.MethodPost && out.Header.Get("Content-Type") == "" {
		out.Header.Set("Content-Type", "application/json")
	}

	resp, err := r.client.Do(out)
	if err != nil {
		if errors.Is(err, errRedirectCrossHost) {
			r.logger.Printf("GIT RELAY FAIL: API redirect left %q (PR comments %s#%d) — refused loudly", r.apiHost, pc.Slug, pc.PR)
			http.Error(w, "git relay: API redirect away from the API host refused", http.StatusBadGateway)
			return
		}
		r.logger.Printf("GIT RELAY FAIL: API %s for PR comments %s#%d: %v", r.apiHost, pc.Slug, pc.PR, err)
		http.Error(w, "git relay: API unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	copyResponse(w, resp)
	r.logger.Printf("git relay: %s PR comments %s#%d -> %d (%d bytes)", req.Method, pc.Slug, pc.PR, resp.StatusCode, resp.ContentLength)
}

// credential resolves the host-held token through the wired source.
func (r *Relay) credential(ctx context.Context) (string, error) {
	if r.creds == nil {
		return "", fmt.Errorf("gitrelay: no credential source configured (ref %q)", r.credRef)
	}
	tok, err := r.creds.Credential(ctx, r.credRef)
	if err != nil {
		return "", fmt.Errorf("credential %q: %w", r.credRef, err)
	}
	if strings.TrimSpace(tok) == "" {
		return "", fmt.Errorf("credential %q resolved to an empty value", r.credRef)
	}
	return tok, nil
}

// upstreamHeaders copies the guest's headers minus everything that belongs to
// a proxy hop — including Authorization (replaced by the caller) and Expect
// (the transport manages 100-continue itself). Git-Protocol and Content-Type
// pass through untouched: smart-HTTP v1/v2 depend on both.
func upstreamHeaders(in http.Header) http.Header {
	out := in.Clone()
	if out == nil {
		out = http.Header{}
	}
	for _, h := range []string{
		"Authorization", "Proxy-Authorization", "Proxy-Connection", "Connection",
		"Keep-Alive", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Expect",
	} {
		out.Del(h)
	}
	return out
}

// copyResponse streams the upstream response to the guest, flushing after
// every chunk so git's progress output stays live over the relay chain.
func copyResponse(w http.ResponseWriter, resp *http.Response) {
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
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

// slugFromPath extracts "owner/repo" from a git smart-HTTP path
// ("/owner/repo.git/info/refs?service=git-upload-pack" → "owner/repo", the
// .git suffix optional). Second return is false when the path does not name
// a repo (fewer than two segments).
func slugFromPath(path string) (string, bool) {
	p := strings.Trim(path, "/")
	if p == "" {
		return "", false
	}
	segs := strings.SplitN(p, "/", 3)
	if len(segs) < 2 || segs[0] == "" || segs[1] == "" {
		return "", false
	}
	repo := strings.TrimSuffix(segs[1], ".git")
	if repo == "" {
		return "", false
	}
	return segs[0] + "/" + repo, true
}

// RemoteURL is the guest-facing remote for an owner/repo slug: the plain
// http URL guests clone and push. This is the value spawn wiring exports as
// MAQUINISTA_GIT_REMOTE.
func RemoteURL(slug string) string {
	return "http://" + Host + "/" + slug + ".git"
}

// PRCommentsURL is the guest-facing PR-comment endpoint (MAQ-490): LIST the
// PR conversation with GET, POST a comment body with POST. Same plain
// git.relay origin and the same scoped relay as the git remote.
func PRCommentsURL(slug string, pr int) string {
	return "http://" + Host + "/" + slug + "/pulls/" + strconv.Itoa(pr) + "/comments"
}

// SlugFromRemoteURL derives the "owner/repo" slug from a git remote URL —
// https, ssh and scp-like forms; a local path (no owner/repo) yields "".
// Used by spawn wiring to scope the per-agent relay to the task's repo.
func SlugFromRemoteURL(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	var path string
	switch {
	case strings.Contains(remote, "://"):
		u, err := url.Parse(remote)
		if err != nil {
			return ""
		}
		path = strings.TrimPrefix(u.Path, "/")
	case strings.Contains(remote, ":"):
		// scp-like: git@github.com:owner/repo.git
		if _, after, ok := strings.Cut(remote, ":"); ok {
			path = strings.TrimPrefix(after, "/")
		}
	default:
		return "" // local path — no owner/repo slug
	}
	path = strings.Trim(path, "/")
	if path == "" {
		return ""
	}
	segs := strings.Split(path, "/")
	if len(segs) < 2 {
		return ""
	}
	owner, repo := segs[len(segs)-2], segs[len(segs)-1]
	repo = strings.TrimSuffix(repo, ".git")
	if owner == "" || repo == "" {
		return ""
	}
	return owner + "/" + repo
}

// OriginSlug resolves the owner/repo slug of a checkout's origin remote by
// running git in dir. Host-side, spawn-time: the worktree lives on the host
// (ADR-0021 — no worktree crosses the guest boundary), and the slug scopes
// the agent's relay + names its guest remote.
func OriginSlug(ctx context.Context, dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("gitrelay: empty repo dir")
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return "", fmt.Errorf("gitrelay: git -C %s remote get-url origin: %w", dir, err)
	}
	slug := SlugFromRemoteURL(strings.TrimSpace(string(out)))
	if slug == "" {
		return "", fmt.Errorf("gitrelay: origin url of %s carries no owner/repo slug", dir)
	}
	return slug, nil
}
