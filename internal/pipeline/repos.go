package pipeline

// Deployment-level repo registry (ADR-0016 decision 3, R-02): which repo a
// ticket targets stops being one global knob (WorktreeRepoEnv) and becomes
// config data. MAQUINISTA_REPOS maps a `repo:<slug>` label to the repo it
// names — inline JSON in the env value, or the `@/path/to/file` form:
//
//	MAQUINISTA_REPOS='{"arapuka":{"path":"~/code/arapuka","gate":"none"}}'
//	MAQUINISTA_REPOS=@/etc/maquinista/repos.json
//
// Entry fields: path (required; repo root sibling worktrees are provisioned
// from), base (default origin/main; merge base), gate (default "go"; "none"
// is the one explicit per-repo opt-out — R-04 turns it into a loud, logged
// task observation at claim time). Validation is eager and typed: bad JSON,
// an unknown gate value, a missing path or an unknown slug surface as
// errors the caller must show a human — never a silent fallback to another
// repo (the wrong-repo worktree is the incident this registry exists to
// prevent). Unset/blank env = zero-config: ResolveOrDefault falls back to
// the deployment repo (WorktreeRepo), identical to today. DB-backed
// registry stays rejected (Option D) until ADR-0014 P3 tenancy demands it.

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/maquinista-labs/maquinista/internal/git"
)

// ReposEnv is the env var carrying the registry: inline JSON or @file.
const ReposEnv = "MAQUINISTA_REPOS"

// RepoLabelPrefix is the intake convention for the target-repo pointer:
// a ticket label named `repo:<slug>`. A label without the prefix is an
// ordinary label; no such label means the deployment repo (back-compat).
const RepoLabelPrefix = "repo:"

// RepoSlugFromLabels returns the slug carried by the first `repo:<slug>`
// label, and whether such a label was present at all. The bool matters:
// no label (false) is the deployment-repo default, while an empty or
// malformed `repo:` label (true with an empty slug) is a bad pointer that
// must be refused, never treated as label-free.
func RepoSlugFromLabels(labels []string) (slug string, labeled bool) {
	for _, label := range labels {
		label = strings.TrimSpace(label)
		if strings.HasPrefix(label, RepoLabelPrefix) {
			return strings.TrimSpace(strings.TrimPrefix(label, RepoLabelPrefix)), true
		}
	}
	return "", false
}

// RepoBaseDefault is the merge base when an entry (or the deployment
// default) configures none.
const RepoBaseDefault = "origin/main"

const (
	// GateProfileGo is the default gate profile (current build+test legs).
	GateProfileGo = "go"
	// GateProfileNone is the explicit per-repo opt-out (ADR-0016 decision
	// 3): legal only when configured, loudly logged downstream — never a
	// silent default.
	GateProfileNone = "none"

	// RepoLabelPrefix is the intake label convention (ADR-0016 decision 2):
	// `repo:<slug>` points a ticket at a registry entry. No label = the
	// deployment repo (today's zero-config behavior).
	RepoLabelPrefix = "repo:"
)

// RepoSlugFromLabels returns the slug from the first `repo:<slug>` label,
// or "" when none is present. Labels are provider data (ADR-0016 R-01) and
// travel on Issue.Labels.
func RepoSlugFromLabels(labels []string) string {
	for _, l := range labels {
		if slug, ok := strings.CutPrefix(strings.TrimSpace(l), RepoLabelPrefix); ok {
			if slug = strings.TrimSpace(slug); slug != "" {
				return slug
			}
		}
	}
	return ""
}

// RepoSlug reports the issue's target repo slug (`repo:<slug>` label), or
// "" for the deployment repo default.
func (i Issue) RepoSlug() string { return RepoSlugFromLabels(i.Labels) }

// RepoEntry is one registry row: what a `repo:<slug>` label points at.
type RepoEntry struct {
	// Path is the repo root sibling worktrees are provisioned from
	// (EnsureIssueWorktree). `~/` is expanded like the other path settings.
	Path string `json:"path"`
	// Base is the merge base; default origin/main.
	Base string `json:"base,omitempty"`
	// Gate is the merge-gate profile ("go" | "none"); default go.
	Gate string `json:"gate,omitempty"`
	// WorkspaceTmpDir is where this repo's throwaway pipeline trees land —
	// the merge-gate clone and the merge-up worktree (ADR-0022 L2). Empty ⇒
	// the deployment default (MAQUINISTA_WORKSPACE_TMP_DIR → os.TempDir()).
	// Set it when /tmp is a small partition and the gate clones overflow it.
	WorkspaceTmpDir string `json:"workspace_tmp_dir,omitempty"`
}

// ReposConfigError reports malformed MAQUINISTA_REPOS config: bad JSON, an
// unreadable @file, an empty slug/path, or a gate value outside
// go|none. Typed so callers can distinguish config rot (deployment-wide,
// fix the env) from an unknown slug (per-ticket, fix the label or the
// registry entry).
type ReposConfigError struct{ Err error }

func (e *ReposConfigError) Error() string {
	return fmt.Sprintf("pipeline: %s: %v", ReposEnv, e.Err)
}

func (e *ReposConfigError) Unwrap() error { return e.Err }

// UnknownRepoError reports a repo:<slug> label with no registry entry.
// Never guessed around: the claim path turns this into a precise
// pending_approval observation (needs a human to add the entry).
type UnknownRepoError struct{ Slug string }

func (e UnknownRepoError) Error() string {
	return fmt.Sprintf("pipeline: %s: no registry entry for repo slug %q", ReposEnv, e.Slug)
}

// RepoRegistry is the parsed slug → entry map. A nil *RepoRegistry is a
// valid empty registry (zero-config deployments).
type RepoRegistry struct {
	repos map[string]RepoEntry
}

// RepoRegistryFromEnv parses MAQUINISTA_REPOS. Unset or blank → nil, nil
// (zero-config; callers treat a nil registry as empty).
func RepoRegistryFromEnv() (*RepoRegistry, error) {
	return ParseRepoRegistry(os.Getenv(ReposEnv))
}

// RegistryReadFreshness states when an operator's registry edit becomes
// visible to a running daemon — the fact a refusal observation has to carry,
// because "fix the registry and retry" is only true for one of the two forms.
// The @file form is re-read on every read (an edit lands on the next attempt);
// inline JSON lives in the process environment, so it only changes on restart.
// Recovery paths (RequeueParkedClaim) read through RepoRegistryFromEnv per
// attempt for exactly this reason; they cannot fix an inline value.
func RegistryReadFreshness() string {
	switch v := strings.TrimSpace(os.Getenv(ReposEnv)); {
	case strings.HasPrefix(v, "@"):
		return "the @file registry is re-read per attempt, so the edit takes effect on the next try"
	case v == "":
		return ReposEnv + " is unset in this process — set it and restart the daemon before retrying"
	default:
		return "inline " + ReposEnv + " is fixed at process start — edit it and restart the daemon before retrying"
	}
}

// ParseRepoRegistry parses raw (inline JSON or @file) into a registry,
// applying defaults (base origin/main, gate go) and validating every entry
// eagerly. Unset/blank input → nil registry, nil error.
func ParseRepoRegistry(raw string) (*RepoRegistry, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	data := []byte(raw)
	if strings.HasPrefix(raw, "@") {
		file := expandHome(strings.TrimSpace(strings.TrimPrefix(raw, "@")))
		if file == "" {
			return nil, &ReposConfigError{fmt.Errorf("@file form needs a path after '@'")}
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, &ReposConfigError{fmt.Errorf("read %s: %v", file, err)}
		}
		data = b
	}

	var entries map[string]RepoEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, &ReposConfigError{fmt.Errorf("invalid JSON: %v", err)}
	}

	reg := &RepoRegistry{repos: make(map[string]RepoEntry, len(entries))}
	for slug, e := range entries {
		if strings.TrimSpace(slug) == "" {
			return nil, &ReposConfigError{fmt.Errorf("entry with empty slug")}
		}
		if strings.TrimSpace(e.Path) == "" {
			return nil, &ReposConfigError{fmt.Errorf("entry %q: path is required", slug)}
		}
		switch gate := strings.TrimSpace(e.Gate); gate {
		case "":
			e.Gate = GateProfileGo
		case GateProfileGo, GateProfileNone:
			e.Gate = gate
		default:
			return nil, &ReposConfigError{fmt.Errorf("entry %q: unknown gate %q (want %s|%s)", slug, e.Gate, GateProfileGo, GateProfileNone)}
		}
		if base := strings.TrimSpace(e.Base); base == "" {
			e.Base = RepoBaseDefault
		} else {
			e.Base = base
		}
		e.Path = expandHome(strings.TrimSpace(e.Path))
		e.WorkspaceTmpDir = expandHome(strings.TrimSpace(e.WorkspaceTmpDir))
		reg.repos[slug] = e
	}
	return reg, nil
}

// Resolve maps a repo slug to its registry entry. Unknown slug →
// UnknownRepoError (typed; the caller refuses loudly, never guesses).
func (r *RepoRegistry) Resolve(slug string) (RepoEntry, error) {
	if r != nil {
		if e, ok := r.repos[slug]; ok {
			return e, nil
		}
	}
	return RepoEntry{}, UnknownRepoError{Slug: slug}
}

// ResolveOrDefault maps a ticket's repo pointer to its entry. An empty
// pointer — no `repo:<slug>` label — is the deployment repo default
// (WorktreeRepo, base origin/main, gate go): today's zero-config behavior,
// unchanged. A nil registry with a label is every slug unknown.
func (r *RepoRegistry) ResolveOrDefault(repoSlug string) (RepoEntry, error) {
	if repoSlug == "" {
		root, err := WorktreeRepo()
		if err != nil {
			return RepoEntry{}, fmt.Errorf("pipeline: deployment repo default: %w", err)
		}
		return RepoEntry{Path: root, Base: RepoBaseDefault, Gate: GateProfileGo}, nil
	}
	return r.Resolve(repoSlug)
}

// expandHome expands a leading `~/` against the user's home directory
// (same convention as internal/config path settings); unresolvable home
// leaves the path untouched.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, path[2:])
	}
	return path
}

// WorkspaceTmpEnv is the deployment-level root for throwaway pipeline trees
// (merge-gate clone, merge-up worktree) — ADR-0022 L2. Unset ⇒ os.TempDir().
const WorkspaceTmpEnv = "MAQUINISTA_WORKSPACE_TMP_DIR"

// ResolveWorkspaceTmpRoot applies the ADR-0022 L2 resolution order for a
// throwaway-tree root: per-repo workspace_tmp_dir → env
// MAQUINISTA_WORKSPACE_TMP_DIR → os.TempDir() (today's behavior, unchanged
// for every deployment that configures neither).
func ResolveWorkspaceTmpRoot(perRepo string) string {
	if v := expandHome(strings.TrimSpace(perRepo)); v != "" {
		return v
	}
	if v := expandHome(strings.TrimSpace(os.Getenv(WorkspaceTmpEnv))); v != "" {
		return v
	}
	return os.TempDir()
}

// WorkspaceTmpRootFor resolves the throwaway-tree root for a repo root. The
// registry entry whose path is that repo wins (its workspace_tmp_dir), else
// the deployment default. A nil registry is the zero-config case.
func (r *RepoRegistry) WorkspaceTmpRootFor(repoRoot string) string {
	if e, ok := r.EntryForRepoRoot(repoRoot); ok {
		return ResolveWorkspaceTmpRoot(e.WorkspaceTmpDir)
	}
	return ResolveWorkspaceTmpRoot("")
}

// EntryForRepoRoot returns the registry entry whose configured path is
// repoRoot. The merge gate resolves the per-repo gate profile this way: the
// task worktree is already the right repo (ADR-0016 R-03), so its git common
// dir identifies the registry row without trusting ambient config per task.
//
// Both sides go through sameRepoRoot — the same canonicalization the claim
// uses — because a registry path is operator-authored and may be a symlinked
// checkout (`~/code/arapuka` → `/data/arapuka`) while repoRoot comes from git
// already resolved. Comparing them with a bare filepath.Clean made a
// symlinked entry miss silently: the merge gate then fell back to `go` for a
// repo that had declared `none`, which is the silent wrong-profile failure
// this lookup exists to prevent. A nil registry has no entries.
func (r *RepoRegistry) EntryForRepoRoot(repoRoot string) (RepoEntry, bool) {
	if r == nil || repoRoot == "" {
		return RepoEntry{}, false
	}
	for _, e := range r.repos {
		if e.Path != "" && sameRepoRoot(repoRoot, e.Path) {
			return e, true
		}
	}
	return RepoEntry{}, false
}

// workspaceTmpRoot resolves the throwaway-tree root for worktreeDir's repo.
// Config rot must never kill a gate it can route around: a malformed
// registry falls back to the deployment default, loudly.
func workspaceTmpRoot(worktreeDir string) string {
	root := worktreeDir
	if admin, err := git.CommonDir(worktreeDir); err == nil {
		root = admin
	}
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		log.Printf("pipeline: workspace tmp root: %v — using deployment default", err)
		reg = nil
	}
	return reg.WorkspaceTmpRootFor(root)
}

// gateProfileForWorktree resolves the merge-gate profile for worktreeDir's
// repo (ADR-0016 decision 3, R-04): the registry `gate` field of the entry
// whose path is the repo's common dir. No matching entry (zero-config, the
// deployment repo, or an undeclared worktree) is the `go` default — the
// legs stay byte-identical to pre-ADR behavior. Config rot falls back to
// `go` with a loud log: the gate never silently disappears because the
// registry failed to parse. `none` is returned only from explicit,
// validated registry config; callers log it loudly.
func gateProfileForWorktree(worktreeDir string) (profile, repoRoot string) {
	repoRoot = worktreeDir
	if admin, err := git.CommonDir(worktreeDir); err == nil {
		repoRoot = admin
	}
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		log.Printf("pipeline: gate profile: %v — falling back to %s", err, GateProfileGo)
		return GateProfileGo, repoRoot
	}
	if e, ok := reg.EntryForRepoRoot(repoRoot); ok {
		return e.Gate, repoRoot
	}
	return GateProfileGo, repoRoot
}

// ensureWorkspaceTmpRoot creates the resolved throwaway-tree root 0700 on
// first use (lazy: per-repo roots are created only when their gate runs).
func ensureWorkspaceTmpRoot(root string) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("pipeline: workspace tmp root %s: %w", root, err)
	}
	return nil
}
