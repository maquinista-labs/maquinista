// github_guard.go — relay-side guard against pushes that touch .github/**
// (MAQ-496).
//
// GitHub refuses workflow-file writes when the push token lacks the
// `workflow` scope. The relay holds the HOST token, so a guest that invents
// a proof workflow discovers the limit only after building the branch and
// paying for the rejected push. The relay is the natural enforcement point:
// every guest git write traverses it (arch/sandbox.md §git relay). We spool
// the receive-pack request, inspect the pushed tree, and refuse BEFORE the
// upstream receive-pack call when the update changes anything under
// .github/. The refusal is loud (a receive-pack `ng` answer plus progress,
// shown by git as `remote:`) and names the reason so the next leg does not
// rediscover the dead end.
//
// The inspection uses a throwaway bare repo and the real git plumbing, not a
// hand-rolled pack parser: fetch the old tips the thin pack needs, index the
// incoming pack with --fix-thin, then diff old..new (or the new-branch base
// located by walking parents that are NOT part of the pushed pack). A normal
// code push, including one to a brand-new branch, must stay green; only a
// changed path equal to `.github` or below it is refused.

package gitrelay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// maxReceivePackSpoolBytes caps the host-side temp file a receive-pack is
// spooled into before inspection. Legitimate pushes fit comfortably; an
// unbounded spool would let a guest consume host disk. The limit is checked
// before AND during the copy because chunked requests have no declared size.
const maxReceivePackSpoolBytes int64 = 1 << 30 // 1 GiB

// githubGuardError classifies a guard outcome: status 403 marks the deliberate
// .github refusal (answered within the receive-pack protocol, not as a bare
// HTTP error), other statuses are fail-closed inspection failures so an
// unverifiable push can never bypass the guard.
type githubGuardError struct {
	status int
	msg    string
	// A deliberate .github refusal is reported inside the receive-pack
	// protocol (HTTP 200), not as a bare HTTP error: git clients do not print
	// the body of a 403, so the guest would see only "HTTP 403" without the
	// reason. These fields carry the parsed command/capability context the
	// protocol-level rejection needs.
	cmds     []receiveCommand
	sideband bool
}

func (e *githubGuardError) Error() string { return e.msg }

// writeReceivePackRefusal answers a refused push in the smart-HTTP
// receive-pack response shape, the same way a rejecting pre-receive hook
// does. Git then shows the reason as `remote:` progress, and the ref update
// fails as `ng <ref> <reason>` — the push never reaches the upstream.
func writeReceivePackRefusal(w http.ResponseWriter, cmds []receiveCommand, sideband bool, msg string) {
	var inner strings.Builder
	writePktLine(&inner, "unpack ok\n")
	for _, c := range cmds {
		writePktLine(&inner, "ng "+c.ref+" "+msg+"\n")
	}
	writePktFlush(&inner)

	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if sideband {
		writeSideband(w, 2, msg+"\n")
		writeSideband(w, 1, inner.String())
		writePktFlush(w)
		return
	}
	_, _ = io.WriteString(w, inner.String())
}

func writePktLine(w io.Writer, payload string) {
	_, _ = fmt.Fprintf(w, "%04x%s", len(payload)+4, payload)
}

func writePktFlush(w io.Writer) {
	_, _ = io.WriteString(w, "0000")
}

func writeSideband(w io.Writer, channel byte, data string) {
	writePktLine(w, string([]byte{channel})+data)
}

func refuseGithubPush() error {
	return &githubGuardError{
		status: 403,
		msg: "git relay: refusing push — it changes .github/** (CI/workflow files). " +
			"Workflow files are host/CI-managed and the relay token has no GitHub workflow scope, " +
			"so the push would be rejected upstream. Push the code change without .github/**; " +
			"ask the operator for a workflow change.",
	}
}

func guardInspectError(format string, args ...any) error {
	return &githubGuardError{status: 502, msg: "git relay: cannot verify push before upstream (fail closed): " + fmt.Sprintf(format, args...)}
}

func guardTooLarge(size int64) error {
	return &githubGuardError{
		status: http.StatusRequestEntityTooLarge,
		msg:    fmt.Sprintf("git relay: receive-pack request is at least %d bytes; the guard spool cap is %d bytes", size, maxReceivePackSpoolBytes),
	}
}

type receiveCommand struct {
	old string
	new string
	ref string
}

// guardReceivePack spools and inspects one receive-pack request. On success
// req.Body is a seeked temp file carrying the exact request bytes for the
// upstream call (the streaming path for fetch remains untouched). The
// returned cleanup closes/removes the spool; on error cleanup is already
// applied.
func (r *Relay) guardReceivePack(req *http.Request, tok string) (func(), error) {
	f, err := os.CreateTemp("", "gitrelay-receive-*")
	if err != nil {
		return nil, guardInspectError("spool receive-pack body: %v", err)
	}
	name := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(name)
	}

	if req.ContentLength > maxReceivePackSpoolBytes {
		_ = req.Body.Close()
		cleanup()
		return nil, guardTooLarge(req.ContentLength)
	}

	n, err := io.Copy(f, io.LimitReader(req.Body, maxReceivePackSpoolBytes+1))
	_ = req.Body.Close()
	if err != nil {
		cleanup()
		return nil, guardInspectError("spool receive-pack body: %v", err)
	}
	if n > maxReceivePackSpoolBytes {
		cleanup()
		return nil, guardTooLarge(n)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, guardInspectError("rewind receive-pack spool: %v", err)
	}

	cmds, shallow, caps, packOffset, err := parseReceivePack(f)
	if err != nil {
		cleanup()
		return nil, guardInspectError("parse receive-pack request: %v", err)
	}

	repoURL, err := r.guardRepoURL(req.URL.EscapedPath())
	if err != nil {
		cleanup()
		return nil, guardInspectError("%v", err)
	}

	if err := r.inspectReceivePack(req.Context(), f, n, packOffset, repoURL, tok, cmds, shallow); err != nil {
		var ge *githubGuardError
		if errors.As(err, &ge) && ge.status == http.StatusForbidden {
			ge.cmds = cmds
			ge.sideband = hasCapability(caps, "side-band-64k") || hasCapability(caps, "side-band")
		}
		cleanup()
		return nil, err
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, guardInspectError("rewind receive-pack spool: %v", err)
	}
	req.Body = f
	req.ContentLength = n
	return cleanup, nil
}

// inspectReceivePack is the guard's real work. It owns the temp bare repo and
// leaves no trace beyond a log line.
func (r *Relay) inspectReceivePack(ctx context.Context, spool *os.File, total, packOffset int64, repoURL, tok string, cmds []receiveCommand, shallow []string) error {
	// Pure delete / no-op requests touch no tree: nothing to inspect.
	hasUpdate := false
	for _, c := range cmds {
		if !isZeroHash(c.new) {
			hasUpdate = true
			break
		}
	}
	if !hasUpdate {
		return nil
	}

	repoDir, err := os.MkdirTemp("", "gitrelay-guard-*")
	if err != nil {
		return guardInspectError("create inspection repo: %v", err)
	}
	defer os.RemoveAll(repoDir)
	if _, err := guardGit(ctx, repoDir, nil, "init", "--bare", "--quiet"); err != nil {
		return guardInspectError("init inspection repo: %v", err)
	}

	// Thin packs need their base objects before index-pack can resolve
	// deltas. Fetch what the request itself tells us: the old tips for
	// branch updates and the guest's shallow boundary for new branches.
	fetched := map[string]bool{}
	fetchDepth := func(ref string) {
		key := "depth:" + ref
		if fetched[key] {
			return
		}
		fetched[key] = true
		_ = r.fetchGuardRef(ctx, repoDir, repoURL, tok, true, ref)
	}
	for _, c := range cmds {
		if !isZeroHash(c.old) {
			fetchDepth(c.ref)
		}
	}
	for _, sh := range shallow {
		fetchDepth(sh)
	}

	packSize := total - packOffset
	idxPath := ""
	if packSize > 0 {
		idxPath, err = r.indexIncomingPack(ctx, repoDir, spool, packOffset, packSize)
		if err != nil {
			// A thin delta base outside the old tip / shallow boundary:
			// fetch the old commits by exact hash WITH their history (a
			// depth-1 fetch only deepens to the old tip, not the older
			// blobs a rebase/force push may delta against), then every
			// advertised head in full (covers sibling task branches) and
			// retry. The full fetch is deliberately a retry-only cost.
			for _, c := range cmds {
				if !isZeroHash(c.old) {
					_ = r.fetchGuardRef(ctx, repoDir, repoURL, tok, false, c.old)
				}
			}
			_ = r.fetchGuardAllHeads(ctx, repoDir, repoURL, tok)
			idxPath, err = r.indexIncomingPack(ctx, repoDir, spool, packOffset, packSize)
			if err != nil {
				return guardInspectError("index incoming pack: %v", err)
			}
		}
	}

	sent := map[string]bool{}
	if idxPath != "" {
		trailer := int64(20) // SHA-1 pack checksum
		for _, c := range cmds {
			if len(c.new) == 64 || len(c.old) == 64 {
				trailer = 32 // SHA-256 repo
				break
			}
		}
		sent, err = sentCommitSet(ctx, repoDir, idxPath, packSize, trailer)
		if err != nil {
			return guardInspectError("read incoming pack object list: %v", err)
		}
	}

	for _, c := range cmds {
		if isZeroHash(c.new) {
			continue // ref deletion changes no tree
		}

		newCommit, err := resolveGuardCommit(ctx, repoDir, c.new)
		if err != nil {
			// A new branch may point at an already-known commit; fetch that
			// object before giving up.
			if ferr := r.fetchGuardRef(ctx, repoDir, repoURL, tok, true, c.new); ferr == nil {
				newCommit, err = resolveGuardCommit(ctx, repoDir, c.new)
			}
			if err != nil {
				if strings.HasPrefix(c.ref, "refs/tags/") {
					continue // tag of a non-commit object carries no tree update
				}
				return guardInspectError("resolve new %s (%s): %v", c.ref, c.new, err)
			}
		}

		base := ""
		if !isZeroHash(c.old) {
			oldCommit, err := resolveGuardCommit(ctx, repoDir, c.old)
			if err != nil {
				if ferr := r.fetchGuardRef(ctx, repoDir, repoURL, tok, true, c.old); ferr == nil {
					oldCommit, err = resolveGuardCommit(ctx, repoDir, c.old)
				}
				if err != nil {
					return guardInspectError("resolve old tip %s (%s): %v", c.ref, c.old, err)
				}
			}
			base = oldCommit
		} else {
			// New branch: find the first parent that is NOT part of the
			// incoming pack — that is the commit already on the remote and
			// the only correct diff base. A branch pointing at an existing
			// commit introduced no new tree, so it is a no-op.
			if !sent[newCommit] {
				base = newCommit
			} else {
				base, err = r.newBranchBase(ctx, repoDir, repoURL, tok, newCommit, sent)
				if err != nil {
					return guardInspectError("locate new-branch base: %v", err)
				}
			}
		}

		if base == newCommit {
			continue // no tree delta relative to the chosen base
		}

		touched, err := guardTouchesGithub(ctx, repoDir, base, newCommit)
		if err != nil {
			return guardInspectError("diff %s..%s: %v", base, newCommit, err)
		}
		if touched {
			r.logger.Printf("GIT RELAY REFUSED: push updates %s touching .github/** (workflow/CI files are host-managed; relay token lacks workflow scope)", c.ref)
			return refuseGithubPush()
		}
	}
	return nil
}

// newBranchBase returns the first ancestor of newCommit that is not in the
// pushed object set; it is already on the remote and thus the diff base.
// Empty string means the walk reached a root commit whose history was all
// pushed (diff against the empty tree).
func (r *Relay) newBranchBase(ctx context.Context, repoDir, repoURL, tok, newCommit string, sent map[string]bool) (string, error) {
	cur := newCommit
	for {
		// Read the commit header directly: rev-list traverses parents and
		// fails when a parent object is absent (the normal case for a new
		// branch whose base is an existing remote tip that was not in the
		// pushed pack). cat-file only needs the commit itself, which the
		// incoming pack supplied.
		parents, err := guardCommitParents(ctx, repoDir, cur)
		if err != nil {
			return "", err
		}
		if len(parents) == 0 {
			return "", nil // root commit: every tree entry is new
		}
		for _, parent := range parents {
			if sent[parent] {
				continue
			}
			if _, err := resolveGuardCommit(ctx, repoDir, parent); err != nil {
				if ferr := r.fetchGuardRef(ctx, repoDir, repoURL, tok, true, parent); ferr == nil {
					if _, rerr := resolveGuardCommit(ctx, repoDir, parent); rerr == nil {
						return parent, nil
					}
				}
				// The server may refuse a by-SHA fetch; every advertised head
				// is fetchable, so retry after pulling them in full.
				if ferr := r.fetchGuardAllHeads(ctx, repoDir, repoURL, tok); ferr == nil {
					if _, rerr := resolveGuardCommit(ctx, repoDir, parent); rerr == nil {
						return parent, nil
					}
				}
				return "", fmt.Errorf("base commit %s is missing and not fetchable: %w", parent, err)
			}
			return parent, nil
		}
		cur = parents[0]
	}
}

// guardCommitParents reads a commit's parent hashes without walking into
// them. Unlike rev-list it succeeds when the parent objects are absent from
// the inspection repo — the new-branch base lookup must not require the
// remote history it is about to fetch.
func guardCommitParents(ctx context.Context, repoDir, commit string) ([]string, error) {
	out, err := guardGit(ctx, repoDir, nil, "cat-file", "commit", commit)
	if err != nil {
		return nil, err
	}
	var parents []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "parent ") {
			parents = append(parents, strings.TrimSpace(strings.TrimPrefix(line, "parent ")))
		}
	}
	return parents, nil
}

// guardTouchesGithub reports whether the tree delta base..new changes any
// path at or below .github. An empty base means "list the whole new tree"
// (an entirely-new root history).
func guardTouchesGithub(ctx context.Context, repoDir, base, newCommit string) (bool, error) {
	var out []byte
	var err error
	if base == "" {
		out, err = guardGit(ctx, repoDir, nil, "ls-tree", "-r", "-z", "--name-only", newCommit)
	} else {
		out, err = guardGit(ctx, repoDir, nil, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", base, newCommit)
	}
	if err != nil {
		return false, err
	}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == ".github" || strings.HasPrefix(p, ".github/") {
			return true, nil
		}
	}
	return false, nil
}

// indexIncomingPack feeds the exact pack bytes (after the pkt-line command
// section) to git index-pack in the inspection repo and returns the idx path.
func (r *Relay) indexIncomingPack(ctx context.Context, repoDir string, spool *os.File, packOffset, packSize int64) (string, error) {
	pack := io.NewSectionReader(spool, packOffset, packSize)
	out, err := guardGit(ctx, repoDir, pack, "index-pack", "--stdin", "--fix-thin")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 || fields[0] != "pack" {
		return "", fmt.Errorf("index-pack returned unexpected output %q", strings.TrimSpace(string(out)))
	}
	idx := filepath.Join(repoDir, "objects", "pack", "pack-"+fields[1]+".idx")
	if _, err := os.Stat(idx); err != nil {
		return "", fmt.Errorf("index-pack did not write %s: %w", idx, err)
	}
	return idx, nil
}

// sentCommitSet reads the commits that came from the guest's pack (not the
// thin-pack bases index-pack appended while resolving deltas). Appended bases
// start where the original pack's trailing checksum began, so object offsets
// below packSize-trailer are the guest's own.
func sentCommitSet(ctx context.Context, repoDir, idxPath string, packSize, trailer int64) (map[string]bool, error) {
	out, err := guardGit(ctx, repoDir, nil, "verify-pack", "-v", idxPath)
	if err != nil {
		return nil, err
	}
	// Appended thin-pack bases start exactly where the original pack's
	// trailing checksum began; anything at/after that offset did not come from
	// the guest's pack.
	cutoff := packSize - trailer
	if cutoff < 0 {
		cutoff = 0
	}
	sent := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || !isHash(fields[0]) {
			continue
		}
		if fields[1] != "commit" {
			continue
		}
		off, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil || off >= cutoff {
			continue
		}
		sent[fields[0]] = true
	}
	return sent, nil
}

func resolveGuardCommit(ctx context.Context, repoDir, rev string) (string, error) {
	out, err := guardGit(ctx, repoDir, nil, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// fetchGuardRef fetches one ref/oid into the inspection repo with the host
// token. Depth 1 gives a cheap diff base; the index-pass retry re-fetches
// with depth=false (full history) when a thin delta points at an older object.
func (r *Relay) fetchGuardRef(ctx context.Context, repoDir, repoURL, tok string, depth bool, ref string) error {
	args := []string{"fetch", "--no-tags", "--quiet"}
	if depth {
		args = append(args, "--depth=1")
	}
	args = append(args, repoURL, ref)
	return r.guardFetch(ctx, repoDir, repoURL, tok, args...)
}

// fetchGuardAllHeads fetches every advertised head into the inspection repo.
// It must be a FULL fetch: a plain fetch into an already-shallow repo keeps the
// shallow boundary, so an older thin-pack base stays absent. --unshallow is
// only valid while the inspection repo is shallow.
func (r *Relay) fetchGuardAllHeads(ctx context.Context, repoDir, repoURL, tok string) error {
	args := []string{"fetch", "--no-tags", "--quiet"}
	if _, err := os.Stat(filepath.Join(repoDir, "shallow")); err == nil {
		args = append(args, "--unshallow")
	}
	args = append(args, repoURL, "+refs/heads/*:refs/remotes/guard/*")
	return r.guardFetch(ctx, repoDir, repoURL, tok, args...)
}

// guardFetch runs a fetch with the host token scoped to the upstream URL's
// scheme+host. A bare http.extraHeader applies to EVERY request git makes,
// including a cross-host redirect; URL-scoped config keeps the token on the
// upstream host (same-host repo renames still get it) and matches the relay's
// own same-host redirect guard.
func (r *Relay) guardFetch(ctx context.Context, repoDir, repoURL, tok string, args ...string) error {
	key, err := guardAuthHeaderKey(repoURL)
	if err != nil {
		return err
	}
	args = append([]string{"-c", "credential.helper="}, args...)
	// The token goes through environment config, not argv: a failed fetch
	// must never put the host credential into a process listing or log line.
	env := []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=" + key,
		"GIT_CONFIG_VALUE_0=Authorization: " + tok,
	}
	_, err = guardGitWithEnv(ctx, repoDir, nil, env, args...)
	return err
}

// guardAuthHeaderKey scopes the Authorization extraHeader to the upstream
// scheme+host so redirects to another host never receive the host token.
func guardAuthHeaderKey(repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid upstream URL %q for guard fetch", repoURL)
	}
	return "http." + u.Scheme + "://" + u.Host + ".extraHeader", nil
}

// guardRepoURL maps the guest's receive-pack path to the upstream repo URL for
// the inspection fetches. Scope was already checked by ServeHTTP; a path that
// names no repo cannot be inspected and fails closed.
func (r *Relay) guardRepoURL(escapedPath string) (string, error) {
	slug, ok := slugFromPath(escapedPath)
	if !ok {
		return "", errors.New("receive-pack path names no owner/repo")
	}
	u := *r.base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + slug + ".git"
	return u.String(), nil
}

// guardGit runs git in the inspection repo with a hostile-ambient-proof env
// (no system/global config, no credential helper, no terminal prompt).
func guardGit(ctx context.Context, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	return guardGitWithEnv(ctx, dir, stdin, nil, args...)
}

// guardGitWithEnv is guardGit plus per-call environment config. Fetch uses it
// to pass the host Authorization header without exposing the token in argv.
func guardGitWithEnv(ctx context.Context, dir string, stdin io.Reader, extraEnv []string, args ...string) ([]byte, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Stdin = stdin
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// parseReceivePack reads the pkt-line command section, shallow lines and the
// pack offset without buffering the pack in memory. The spool is seekable;
// the pack itself is later read through a SectionReader.
func parseReceivePack(f *os.File) (cmds []receiveCommand, shallow []string, caps string, packOffset int64, err error) {
	br := bufio.NewReader(f)
	var consumed int64
	readPkt := func() (payload []byte, flush bool, delim bool, err error) {
		var hdr [4]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return nil, false, false, err
		}
		consumed += 4
		size, perr := strconv.ParseUint(string(hdr[:]), 16, 32)
		if perr != nil {
			return nil, false, false, fmt.Errorf("bad pkt-line length %q", hdr[:])
		}
		switch size {
		case 0:
			return nil, true, false, nil
		case 1:
			return nil, false, true, nil
		case 2:
			return nil, false, false, nil // response-end, not used on the request path
		}
		if size < 4 || size > 65520 {
			return nil, false, false, fmt.Errorf("bad pkt-line length %d", size)
		}
		buf := make([]byte, int(size)-4)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, false, false, err
		}
		consumed += int64(len(buf))
		return buf, false, false, nil
	}

	for {
		payload, flush, delim, rerr := readPkt()
		if rerr != nil {
			return nil, nil, "", 0, rerr
		}
		if flush {
			break
		}
		if delim {
			continue
		}
		line := strings.TrimRight(string(payload), "\n")
		if strings.HasPrefix(line, "shallow ") {
			if h := strings.TrimSpace(strings.TrimPrefix(line, "shallow ")); isHash(h) {
				shallow = append(shallow, h)
			}
			continue
		}
		if strings.HasPrefix(line, "push-cert") {
			return nil, nil, "", 0, errors.New("push certificates are not inspectable at the relay")
		}
		if i := strings.IndexByte(line, 0); i >= 0 {
			if caps == "" {
				caps = strings.TrimSpace(line[i+1:])
			}
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || !isHash(fields[0]) || !isHash(fields[1]) || !strings.HasPrefix(fields[2], "refs/") {
			continue
		}
		cmds = append(cmds, receiveCommand{old: fields[0], new: fields[1], ref: fields[2]})
	}

	// Push options may follow the command flush as another pkt-line section
	// terminated by a flush. PACK marks the binary pack immediately.
	for {
		peek, perr := br.Peek(4)
		if perr != nil {
			if errors.Is(perr, io.EOF) {
				break
			}
			return nil, nil, "", 0, perr
		}
		if string(peek) == "PACK" {
			break
		}
		payload, flush, delim, rerr := readPkt()
		if rerr != nil {
			return nil, nil, "", 0, rerr
		}
		_ = payload
		if flush {
			break
		}
		if delim {
			continue
		}
	}
	// br may have read ahead into its buffer, but `consumed` counts bytes
	// already DELIVERED to the parser. The first unread request byte (the
	// `PACK` signature, or EOF when the push has no pack) is therefore at
	// file offset `consumed`; subtracting br.Buffered() would point into the
	// command section and make index-pack reject every push.
	return cmds, shallow, caps, consumed, nil
}

// hasCapability reports whether one whitespace-separated receive-pack
// capability token (or a key=value capability with that key) was offered.
func hasCapability(caps, want string) bool {
	for _, f := range strings.Fields(caps) {
		if f == want || strings.HasPrefix(f, want+"=") {
			return true
		}
	}
	return false
}

// isReceivePackRequest identifies a push (not a fetch/clone) on the smart-
// HTTP receive-pack path. Git uses the path suffix; Content-Type is checked as
// a fallback for proxies that rewrite paths.
func isReceivePackRequest(req *http.Request, path string) bool {
	if req.Method != http.MethodPost {
		return false
	}
	if strings.HasSuffix(path, "/git-receive-pack") {
		return true
	}
	return strings.Contains(req.Header.Get("Content-Type"), "application/x-git-receive-pack-request")
}

func isZeroHash(h string) bool {
	return strings.Trim(h, "0") == ""
}

func isHash(h string) bool {
	if len(h) != 40 && len(h) != 64 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') && !(c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
