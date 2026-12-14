// Package deploy holds the seams shared by the `maquinista deploy` verb and
// the pipeline that requests a deploy after a merge.
//
// The post-merge trigger is deliberately a FILESYSTEM request, not an
// in-process call: the orchestrator cannot restart itself (systemd stops the
// whole control group, killing the child deploy mid-swap). The pipeline drops
// one uniquely named request file; a systemd .path unit starts an independent
// deploy service, which waits for the pipeline to go idle before swapping the
// binary. See ADR-0024 and arch/deploy.md.
package deploy

import (
	"debug/buildinfo"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// EnvRepoDir overrides the runtime checkout resolved by the deploy verb.
	EnvRepoDir = "MAQUINISTA_DEPLOY_DIR"
	// EnvRequestDir overrides where merge requests are dropped. The default
	// is <runtime checkout>/.deploy-requests, matched by the path unit's
	// PathExistsGlob=*.request.
	EnvRequestDir = "MAQUINISTA_DEPLOY_REQUEST_DIR"
	// RequestSuffix is the glob suffix the systemd path unit watches.
	RequestSuffix = ".request"
)

// ResolveRepoDir returns the runtime checkout this host deploys.
// Precedence: MAQUINISTA_DEPLOY_DIR > dir of the running binary (on the box
// the ExecStart binary sits in the repo) > ~/code/maquinista > cwd.
func ResolveRepoDir() (string, error) {
	var candidates []string
	if d := os.Getenv(EnvRepoDir); d != "" {
		candidates = append(candidates, d)
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Dir(exe))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, "code", "maquinista"))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd)
	}
	for _, c := range candidates {
		if IsRuntimeRepo(c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("no runtime checkout found (tried %s); set %s", strings.Join(candidates, ", "), EnvRepoDir)
}

// IsRuntimeRepo reports whether dir looks like the maquinista checkout
// (Makefile + cmd/maquinista + internal/db/migrations).
func IsRuntimeRepo(dir string) bool {
	for _, p := range []string{"Makefile", filepath.Join("cmd", "maquinista"), filepath.Join("internal", "db", "migrations")} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			return false
		}
	}
	return true
}

// RequestDir returns the directory the pipeline writes deploy requests into.
func RequestDir(repoDir string) string {
	if d := os.Getenv(EnvRequestDir); d != "" {
		return d
	}
	return filepath.Join(repoDir, ".deploy-requests")
}

// RequestDeploy drops a deploy request when repoRoot is the runtime checkout.
// A merge in a foreign repo (a task targeting another repository) must never
// redeploy maquinista, so the mismatch is a quiet no-op.
//
// Each call gets a unique filename (<sha>-<random>.request): the path unit
// can therefore trigger on every merge without a write racing a consumer's
// delete. The file body is informational; the deploy always pulls the latest
// origin/main.
func RequestDeploy(repoRoot, revision string) (path string, requested bool, err error) {
	runtimeDir, err := ResolveRepoDir()
	if err != nil {
		return "", false, nil // not on a runtime host (developer checkout / CI)
	}
	if !samePath(repoRoot, runtimeDir) {
		return "", false, nil
	}

	dir := RequestDir(runtimeDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false, fmt.Errorf("creating deploy request dir %s: %w", dir, err)
	}
	if revision == "" {
		revision = "unknown"
	}
	revision = sanitize(revision)
	// CreateTemp gives the unique suffix; the pattern keeps the *.request
	// glob the path unit watches. Existence is the trigger — the deploy
	// pulls origin/main, so the body is informational only.
	f, err := os.CreateTemp(dir, revision+"-*.request")
	if err != nil {
		return "", false, fmt.Errorf("creating deploy request: %w", err)
	}
	path = f.Name()
	if _, err := f.WriteString(revision + "\n"); err != nil {
		f.Close()
		_ = os.Remove(path)
		return "", false, fmt.Errorf("writing deploy request: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", false, fmt.Errorf("closing deploy request: %w", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		_ = os.Remove(path)
		return "", false, fmt.Errorf("chmod deploy request: %w", err)
	}
	return path, true, nil
}

// PendingRequests lists the request files in dir. The service consumes the
// snapshot it observed before a deploy; ordering is irrelevant because the
// deploy pulls the latest origin/main.
func PendingRequests(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var paths []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), RequestSuffix) {
			continue
		}
		paths = append(paths, filepath.Join(dir, e.Name()))
	}
	return paths, nil
}

// BinaryRevision returns the VCS revision Go embeds into a binary — the same
// vcs.revision line `go version -m <binary>` prints. It reads the build info
// directly so a freshness check has no dependency on a Go toolchain on PATH;
// the external command is only a fallback for binaries whose build info the
// standard library cannot parse.
func BinaryRevision(path string) (string, error) {
	if info, err := buildinfo.ReadFile(path); err == nil {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value, nil
			}
		}
		return "", fmt.Errorf("binary %s has no vcs.revision build info (built without VCS stamping?)", path)
	}
	out, err := exec.Command("go", "version", "-m", path).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("reading build info from %s: %w (%s)", path, err, strings.TrimSpace(string(out)))
	}
	if rev := parseGoVersionM(string(out)); rev != "" {
		return rev, nil
	}
	return "", fmt.Errorf("binary %s has no vcs.revision build info (go version -m)", path)
}

// parseGoVersionM extracts the vcs.revision setting from `go version -m`
// output. Lines look like: "\tbuild\tvcs.revision=<sha>".
func parseGoVersionM(out string) string {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for _, f := range fields {
			if strings.HasPrefix(f, "vcs.revision=") {
				return strings.TrimPrefix(f, "vcs.revision=")
			}
		}
	}
	return ""
}

func samePath(a, b string) bool {
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return a == b
	}
	if aa == bb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(aa)
	rb, errB := filepath.EvalSymlinks(bb)
	return errA == nil && errB == nil && ra == rb
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	if b.Len() > 40 {
		return b.String()[:40]
	}
	return b.String()
}
