package pipeline

// Registry tests (ADR-0016 R-02): the three env paths — inline JSON, @file,
// unset — plus the typed-error contract. Parse failures are eager and
// *ReposConfigError; resolve failures on unknown slugs are
// UnknownRepoError carrying the slug. Nothing falls back silently.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRepoRegistry_UnsetEnv(t *testing.T) {
	t.Setenv(ReposEnv, "")
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		t.Fatalf("unset env: %v", err)
	}
	if reg != nil {
		t.Fatalf("unset env: want nil registry, got %+v", reg)
	}
	// A nil registry resolves nothing: any slug is a typed unknown.
	if _, err := reg.Resolve("arapuka"); !errors.As(err, &UnknownRepoError{}) {
		t.Fatalf("nil registry Resolve: want UnknownRepoError, got %v", err)
	}
}

func TestParseRepoRegistry_BlankEnv(t *testing.T) {
	reg, err := ParseRepoRegistry("   ")
	if err != nil {
		t.Fatalf("blank env: %v", err)
	}
	if reg != nil {
		t.Fatalf("blank env: want nil registry, got %+v", reg)
	}
}

func TestParseRepoRegistry_Inline(t *testing.T) {
	raw := `{
		"arapuka": {"path": "~/code/arapuka", "gate": "none"},
		"maquinista": {"path": "~/code/maquinista", "base": "origin/develop"},
		"brisar": {"path": "/srv/brisar"}
	}`
	reg, err := ParseRepoRegistry(raw)
	if err != nil {
		t.Fatalf("inline parse: %v", err)
	}

	e, err := reg.Resolve("arapuka")
	if err != nil {
		t.Fatalf("resolve arapuka: %v", err)
	}
	if !strings.HasSuffix(e.Path, "code/arapuka") {
		t.Errorf("arapuka path: want ~/ expanded, got %q", e.Path)
	}
	if e.Gate != GateProfileNone {
		t.Errorf("arapuka gate: want none, got %q", e.Gate)
	}
	if e.Base != RepoBaseDefault {
		t.Errorf("arapuka base: want default %q, got %q", RepoBaseDefault, e.Base)
	}

	e, err = reg.Resolve("maquinista")
	if err != nil {
		t.Fatalf("resolve maquinista: %v", err)
	}
	if e.Base != "origin/develop" {
		t.Errorf("maquinista base: want explicit origin/develop, got %q", e.Base)
	}
	if e.Gate != GateProfileGo {
		t.Errorf("maquinista gate: want default go, got %q", e.Gate)
	}

	e, err = reg.Resolve("brisar")
	if err != nil {
		t.Fatalf("resolve brisar: %v", err)
	}
	if e.Path != "/srv/brisar" || e.Base != RepoBaseDefault || e.Gate != GateProfileGo {
		t.Errorf("brisar entry: got %+v", e)
	}
}

func TestParseRepoRegistry_FileForm(t *testing.T) {
	file := filepath.Join(t.TempDir(), "repos.json")
	if err := os.WriteFile(file, []byte(`{"arapuka":{"path":"/srv/arapuka","gate":"none"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := ParseRepoRegistry("@" + file)
	if err != nil {
		t.Fatalf("@file parse: %v", err)
	}
	e, err := reg.Resolve("arapuka")
	if err != nil {
		t.Fatalf("resolve arapuka: %v", err)
	}
	if e.Path != "/srv/arapuka" || e.Gate != GateProfileNone {
		t.Errorf("arapuka entry: got %+v", e)
	}
}

func TestParseRepoRegistry_FileFormTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	file := filepath.Join(home, "repos.json")
	if err := os.WriteFile(file, []byte(`{"arapuka":{"path":"/srv/arapuka"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := ParseRepoRegistry("@~/repos.json")
	if err != nil {
		t.Fatalf("@~/ parse: %v", err)
	}
	if _, err := reg.Resolve("arapuka"); err != nil {
		t.Fatalf("resolve arapuka: %v", err)
	}
}

func TestParseRepoRegistry_Errors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.json")
	file := filepath.Join(t.TempDir(), "repos.json")
	if err := os.WriteFile(file, []byte(`{"arapuka":{"path":"/srv/arapuka"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		raw  string
		want string // substring of the error
	}{
		{"invalid JSON", `{"arapuka":`, "invalid JSON"},
		{"JSON not an object", `["arapuka"]`, "invalid JSON"},
		{"unknown gate", `{"arapuka":{"path":"/srv/a","gate":"rust"}}`, `unknown gate "rust" (want go|none)`},
		{"uppercase gate is not tolerated", `{"arapuka":{"path":"/srv/a","gate":"GO"}}`, `unknown gate "GO"`},
		{"missing path", `{"arapuka":{"gate":"none"}}`, `path is required`},
		{"blank path", `{"arapuka":{"path":"  "}}`, `path is required`},
		{"empty slug", `{" ":{"path":"/srv/a"}}`, "empty slug"},
		{"missing file", "@" + missing, "read "},
		{"bare @", "@", "@file form needs a path"},
		{"bare @ with spaces", "@   ", "@file form needs a path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRepoRegistry(tc.raw)
			var cfgErr *ReposConfigError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("want *ReposConfigError, got %v", err)
			}
			if !strings.Contains(err.Error(), ReposEnv) {
				t.Errorf("error should name the env var: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q: want substring %q", err, tc.want)
			}
		})
	}
}

func TestRepoSlugFromLabels(t *testing.T) {
	cases := []struct {
		name    string
		labels  []string
		slug    string
		labeled bool
	}{
		{"nil (label-free)", nil, "", false},
		{"ordinary labels only", []string{"pipeline", "heal"}, "", false},
		{"pointer", []string{"pipeline", "repo:arapuka"}, "arapuka", true},
		{"spaces trimmed", []string{" repo: arapuka "}, "arapuka", true},
		{"empty pointer is still labeled", []string{"repo:"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			slug, labeled := RepoSlugFromLabels(tc.labels)
			if slug != tc.slug || labeled != tc.labeled {
				t.Fatalf("RepoSlugFromLabels(%v) = (%q, %v), want (%q, %v)", tc.labels, slug, labeled, tc.slug, tc.labeled)
			}
		})
	}
	if slug, labeled := (Issue{Labels: []string{"repo:arapuka"}}).RepoSlug(); slug != "arapuka" || !labeled {
		t.Errorf("Issue.RepoSlug() = (%q, %v), want (arapuka, true)", slug, labeled)
	}
}

func TestEntryForRepoRoot(t *testing.T) {
	reg, err := ParseRepoRegistry(`{"arapuka":{"path":"/srv/arapuka","gate":"none"}}`)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := reg.EntryForRepoRoot("/srv/arapuka/")
	if !ok || e.Gate != GateProfileNone {
		t.Errorf("EntryForRepoRoot = %+v, %v; want the none entry", e, ok)
	}
	if _, ok := reg.EntryForRepoRoot("/srv/other"); ok {
		t.Error("undeclared repo root matched a registry entry")
	}
	var nilReg *RepoRegistry
	if _, ok := nilReg.EntryForRepoRoot("/srv/arapuka"); ok {
		t.Error("nil registry matched an entry")
	}
}

// A registry path is operator-authored and routinely a symlink into another
// volume (`~/code/arapuka` → `/data/arapuka`); the worktree root arrives from
// git already resolved. The lookup must not depend on which spelling the
// operator used — a miss here silently downgrades the merge gate to `go`.
func TestEntryForRepoRoot_SymlinkedPath(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "arapuka-link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	reg, err := ParseRepoRegistry(`{"arapuka":{"path":"` + link + `","gate":"none"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := reg.EntryForRepoRoot(real); !ok || e.Gate != GateProfileNone {
		t.Errorf("EntryForRepoRoot(%s) = %+v, %v; want the none entry behind the symlink", real, e, ok)
	}
	if e, ok := reg.EntryForRepoRoot(link); !ok || e.Gate != GateProfileNone {
		t.Errorf("EntryForRepoRoot(%s) = %+v, %v; want the none entry by its own spelling", link, e, ok)
	}
	// Symlinks must not turn a genuine mismatch into a match.
	if _, ok := reg.EntryForRepoRoot(filepath.Join(t.TempDir(), "other")); ok {
		t.Error("unrelated repo root matched a symlinked entry")
	}
}

func TestResolve_UnknownSlug(t *testing.T) {
	reg, err := ParseRepoRegistry(`{"arapuka":{"path":"/srv/arapuka"}}`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reg.Resolve("nope")
	var unknown UnknownRepoError
	if !errors.As(err, &unknown) {
		t.Fatalf("want UnknownRepoError, got %v", err)
	}
	if unknown.Slug != "nope" {
		t.Errorf("error should carry the slug: got %q", unknown.Slug)
	}
	// The known slug still resolves: one bad label doesn't poison the rest.
	if _, err := reg.Resolve("arapuka"); err != nil {
		t.Fatalf("resolve arapuka after unknown: %v", err)
	}
}

func TestResolveOrDefault_EmptySlugIsDeploymentRepo(t *testing.T) {
	t.Setenv(ReposEnv, "")
	dep := t.TempDir() // WorktreeRepo honors MAQUINISTA_TICKETS_REPO
	t.Setenv(WorktreeRepoEnv, dep)

	reg, err := RepoRegistryFromEnv() // unset → nil registry
	if err != nil {
		t.Fatal(err)
	}
	e, err := reg.ResolveOrDefault("")
	if err != nil {
		t.Fatalf("empty slug: %v", err)
	}
	if e.Path != dep || e.Base != RepoBaseDefault || e.Gate != GateProfileGo {
		t.Errorf("deployment default: got %+v, want path=%s base=%s gate=%s", e, dep, RepoBaseDefault, GateProfileGo)
	}
	// Label-free with a populated registry is still the deployment default.
	reg, err = ParseRepoRegistry(`{"arapuka":{"path":"/srv/arapuka"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if e, err := reg.ResolveOrDefault(""); err != nil || e.Path != dep {
		t.Fatalf("empty slug with registry: got %+v, %v", e, err)
	}
}

func TestResolveOrDefault_RegistryHit(t *testing.T) {
	t.Setenv(ReposEnv, "")
	dep := t.TempDir()
	t.Setenv(WorktreeRepoEnv, dep) // must NOT win over the label
	reg, err := ParseRepoRegistry(`{"arapuka":{"path":"/srv/arapuka","base":"origin/trunk"}}`)
	if err != nil {
		t.Fatal(err)
	}
	e, err := reg.ResolveOrDefault("arapuka")
	if err != nil {
		t.Fatalf("labeled slug: %v", err)
	}
	if e.Path != "/srv/arapuka" || e.Base != "origin/trunk" {
		t.Errorf("labeled entry: got %+v", e)
	}
}

func TestResolveOrDefault_UnknownSlug(t *testing.T) {
	t.Setenv(ReposEnv, "")
	t.Setenv(WorktreeRepoEnv, t.TempDir())
	reg, err := ParseRepoRegistry(`{"arapuka":{"path":"/srv/arapuka"}}`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reg.ResolveOrDefault("nope")
	if !errors.As(err, &UnknownRepoError{}) {
		t.Fatalf("want UnknownRepoError, got %v", err)
	}
}
