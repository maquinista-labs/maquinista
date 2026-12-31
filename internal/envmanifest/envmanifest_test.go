package envmanifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderCarriesTheKnownFacts(t *testing.T) {
	out := Render(Options{
		Role:         "implementor",
		TaskID:       "task-1",
		Tools:        []Tool{{Name: "git", Version: "2.47.1"}, {Name: "pi", Version: "0.73.1"}},
		AllowedHosts: []string{"git.relay", "openrouter.ai", "git.relay"},
	})
	for _, want := range []string{
		Header,
		"git — 2.47.1",
		"pi — 0.73.1",
		"Allowlisted egress hosts for this session (from sandbox_egress_rules): git.relay, openrouter.ai",
		"Model-provider calls and the git relay use these rules",
		"git.relay is the dedicated repository fetch/push host, not a general-purpose web host",
		"Credentials are host-side",
		"Never grep /proc/*/environ",
		"host CI/merge gate",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("manifest missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "git.relay is the ONLY outbound host") {
		t.Errorf("manifest still contradicts the live allowlist:\n%s", out)
	}
	if strings.Count(out, "git.relay, openrouter.ai") != 1 {
		t.Errorf("allowed hosts were not de-duplicated:\n%s", out)
	}
}

func TestRenderProofPointerIsRoleSpecific(t *testing.T) {
	reviewer := Render(Options{Role: "reviewer"})
	if !strings.Contains(reviewer, "VERDICT: approve") ||
		!strings.Contains(reviewer, "VERDICT: needs_human") ||
		!strings.Contains(reviewer, "go test") ||
		strings.Contains(reviewer, "--force-with-lease") {
		t.Errorf("reviewer proof pointer wrong:\n%s", reviewer)
	}
	merger := Render(Options{Role: "merger", ConflictFiles: []string{"internal/a.go", "web/b.ts"}})
	if !strings.Contains(merger, "VERDICT: merged") || !strings.Contains(merger, "git push --force-with-lease") {
		t.Errorf("merger proof pointer wrong:\n%s", merger)
	}
	if !strings.Contains(merger, "PROOF: go-test packages=") {
		t.Errorf("merger should run the baked in-guest toolchain proof:\n%s", merger)
	}
	if !strings.Contains(merger, "internal/a.go") || !strings.Contains(merger, "web/b.ts") {
		t.Errorf("parked conflict list missing:\n%s", merger)
	}
	implementor := Render(Options{Role: "implementor"})
	if !strings.Contains(implementor, "PROOF: go-test packages=") {
		t.Errorf("implementor with the baked toolchain should name go-test:\n%s", implementor)
	}
}

// TestRenderProofPointerFallsBackWithoutToolchain pins the MAQ-492 boundary:
// an image that predates the baked toolchain must delegate to host-gate
// instead of telling the guest to run a binary it does not have.
func TestRenderProofPointerFallsBackWithoutToolchain(t *testing.T) {
	old := Render(Options{Role: "implementor", Tools: []Tool{{Name: "git", Version: "2.47.1"}}})
	if !strings.Contains(old, "PROOF: host-gate branch=<branch> sha=<pushed-commit>") {
		t.Errorf("toolchain-less image should name host-gate:\n%s", old)
	}
	if strings.Contains(old, "PROOF: go-test") {
		t.Errorf("toolchain-less image must not name go-test:\n%s", old)
	}
	if !strings.Contains(old, "predates the MAQ-492 proof toolchain") {
		t.Errorf("toolchain-less image should explain the fallback:\n%s", old)
	}
}

func TestRenderEgressDerivesFromAllowlist(t *testing.T) {
	empty := Render(Options{Role: "implementor", Tools: []Tool{{Name: "git", Version: "2.47.1"}}})
	if !strings.Contains(empty, "No egress hosts are allowlisted for this session") {
		t.Errorf("empty allowlist should be stated as blocked, not implied open:\n%s", empty)
	}
	if strings.Contains(empty, "Allowlisted egress hosts for this session") {
		t.Errorf("empty allowlist still rendered an allowed-hosts line:\n%s", empty)
	}
	withModel := Render(Options{Role: "reviewer", Tools: []Tool{{Name: "git", Version: "2.47.1"}}, AllowedHosts: []string{"openrouter.ai"}})
	if !strings.Contains(withModel, "Allowlisted egress hosts for this session (from sandbox_egress_rules): openrouter.ai") {
		t.Errorf("model-provider allowlist missing from egress text:\n%s", withModel)
	}
}

func TestRenderOnlyClaimsAbsentTools(t *testing.T) {
	absent := Render(Options{Role: "implementor", Tools: []Tool{
		{Name: "git", Version: "2.47.1"},
	}})
	if !strings.Contains(absent, "Not installed: Go toolchain, gh, docker, package managers with network access.") {
		t.Errorf("default bake list should name the absent toolchain/tools:\n%s", absent)
	}

	// A later image that bakes Go/gh/docker must not keep claiming they are
	// missing: the negative list is derived from the generated manifest.
	present := Render(Options{Role: "implementor", Tools: []Tool{
		{Name: "go", Version: "1.25.0"},
		{Name: "gh", Version: "2.63.0"},
		{Name: "docker", Version: "27.3.1"},
	}})
	for _, stale := range []string{"Go toolchain", "Not installed: gh", "Not installed: docker"} {
		if strings.Contains(present, stale) {
			t.Errorf("manifest still claims %q is absent:\n%s", stale, present)
		}
	}
	if !strings.Contains(present, "Not installed: package managers with network access.") {
		t.Errorf("networked package managers are always policy-blocked:\n%s", present)
	}
	if !strings.Contains(present, "proof toolchain (go/make/python3/psql) is installed") {
		t.Errorf("baked toolchain must be stated as present in-guest:\n%s", present)
	}
}

func TestLoadRootfsManifestPlainAndJSON(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "rootfs.manifest")
	if err := os.WriteFile(plain, []byte("# generated\nnode\t22.11.0\ngit 2.47.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tools, err := LoadRootfsManifest(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 || tools[0].Name != "git" || tools[0].Version != "2.47.1" || tools[1].Name != "node" {
		t.Fatalf("plain tools = %#v", tools)
	}
	js := filepath.Join(dir, "rootfs.manifest.json")
	if err := os.WriteFile(js, []byte(`{"schema":"maquinista.rootfs/v1","tools":[{"name":"jq","version":"1.8.2"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	tools, err = LoadRootfsManifest(js)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || tools[0].Name != "jq" || tools[0].Version != "1.8.2" {
		t.Fatalf("json tools = %#v", tools)
	}
}

func TestLoadRootfsToolsPrefersGeneratedManifestAndFallsBack(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rootfs.manifest"), []byte("rg 14.1.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// mkrootfs.sh writes <image>.manifest next to the booted rootfs.img.
	// When a stale alternate manifest is also present, the deployed image
	// must win — otherwise an image refresh silently reports old tools.
	if err := os.WriteFile(filepath.Join(dir, "rootfs.img.manifest"), []byte("git 2.47.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tools := LoadRootfsTools(dir)
	if len(tools) != 1 || tools[0].Name != "git" {
		t.Fatalf("deployed image manifest not preferred over stale alternate: %#v", tools)
	}
	fallback := LoadRootfsTools(t.TempDir())
	if len(fallback) == 0 {
		t.Fatal("missing manifest should fall back to DefaultTools")
	}
	if !hasTool(fallback, "go") || !hasTool(fallback, "make") || !hasTool(fallback, "python3") || !hasTool(fallback, "psql") {
		t.Fatalf("DefaultTools fallback must include the MAQ-492 proof toolchain: %#v", fallback)
	}
}
