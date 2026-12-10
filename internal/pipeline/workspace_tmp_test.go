package pipeline

// ADR-0022 L2: throwaway pipeline trees (merge-gate clone, merge-up
// worktree) land in a resolved workspace temp root — per-repo
// workspace_tmp_dir → MAQUINISTA_WORKSPACE_TMP_DIR → os.TempDir() — instead
// of blindly in /tmp, which on our instance is a 2.7G partition that one
// full clone + build cache overflows (the 90% alert).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRepoRegistry_WorkspaceTmpDir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	reg, err := ParseRepoRegistry(`{"maquinista":{"path":"~/code/maquinista","workspace_tmp_dir":"~/maquinista/tmp"}}`)
	if err != nil {
		t.Fatalf("ParseRepoRegistry: %v", err)
	}
	e, err := reg.Resolve("maquinista")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if want := filepath.Join(home, "maquinista", "tmp"); e.WorkspaceTmpDir != want {
		t.Errorf("WorkspaceTmpDir = %q, want %q (~/ expanded)", e.WorkspaceTmpDir, want)
	}

	// Unset entry keeps the empty default — resolution falls through.
	reg, err = ParseRepoRegistry(`{"x":{"path":"/srv/x"}}`)
	if err != nil {
		t.Fatalf("ParseRepoRegistry: %v", err)
	}
	if e, _ := reg.Resolve("x"); e.WorkspaceTmpDir != "" {
		t.Errorf("WorkspaceTmpDir = %q, want empty default", e.WorkspaceTmpDir)
	}
}

func TestResolveWorkspaceTmpRoot_Precedence(t *testing.T) {
	t.Setenv(WorkspaceTmpEnv, "/env/root")
	if got := ResolveWorkspaceTmpRoot("/repo/root"); got != "/repo/root" {
		t.Errorf("per-repo must win: got %q, want /repo/root", got)
	}
	if got := ResolveWorkspaceTmpRoot("  "); got != "/env/root" {
		t.Errorf("blank per-repo must fall through to env: got %q", got)
	}
	t.Setenv(WorkspaceTmpEnv, "")
	if got := ResolveWorkspaceTmpRoot(""); got != os.TempDir() {
		t.Errorf("no config must be os.TempDir(): got %q", got)
	}
}

func TestWorkspaceTmpRootFor_RegistryMatch(t *testing.T) {
	repoRoot := t.TempDir()
	t.Setenv(ReposEnv, `{"r":{"path":"`+repoRoot+`","workspace_tmp_dir":"/repo/tmp"}}`)
	t.Setenv(WorkspaceTmpEnv, "")
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		t.Fatalf("RepoRegistryFromEnv: %v", err)
	}
	if got := reg.WorkspaceTmpRootFor(repoRoot); got != "/repo/tmp" {
		t.Errorf("matching entry must win: got %q, want /repo/tmp", got)
	}
	if got := reg.WorkspaceTmpRootFor("/somewhere/else"); got != os.TempDir() {
		t.Errorf("non-matching repo must be the default: got %q", got)
	}
	// Nil registry (zero-config) is the default, never a panic.
	var nilReg *RepoRegistry
	if got := nilReg.WorkspaceTmpRootFor(repoRoot); got != os.TempDir() {
		t.Errorf("nil registry must be the default: got %q", got)
	}
}

// TestGateTree_LandsInWorkspaceTmpRoot pins the wiring end to end: with
// MAQUINISTA_WORKSPACE_TMP_DIR set, the gate clone is created UNDER it (and
// auto-created 0700 if missing), not in os.TempDir().
func TestGateTree_LandsInWorkspaceTmpRoot(t *testing.T) {
	admin, worktree := initRemoteTrio(t, "gatetmproot")
	pushGoBase(t, admin)

	root := filepath.Join(t.TempDir(), "maquinista-tmp") // does not exist yet
	t.Setenv(WorkspaceTmpEnv, root)
	t.Setenv(ReposEnv, "")

	dir, cleanup, err := gateTree(worktree, "origin/main")
	if err != nil {
		t.Fatalf("gateTree: %v", err)
	}
	defer cleanup()
	if !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
		t.Errorf("gate tree at %q, want under %q", dir, root)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		t.Errorf("workspace tmp root not created: %v", err)
	}
}
