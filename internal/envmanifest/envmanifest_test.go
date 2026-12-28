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
		"git.relay is the ONLY outbound host; api.github.com and package CDNs are blocked.",
		"Credentials are host-side",
		"Never grep /proc/*/environ",
		"Allowlisted hosts for this session",
		"git.relay, openrouter.ai",
		"host CI and the merge quality gate",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("manifest missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "git.relay, openrouter.ai") != 1 {
		t.Errorf("allowed hosts were not de-duplicated:\n%s", out)
	}
}

func TestRenderProofPointerIsRoleSpecific(t *testing.T) {
	reviewer := Render(Options{Role: "reviewer"})
	if !strings.Contains(reviewer, "VERDICT: approve") || strings.Contains(reviewer, "--force-with-lease") {
		t.Errorf("reviewer proof pointer wrong:\n%s", reviewer)
	}
	merger := Render(Options{Role: "merger", ConflictFiles: []string{"internal/a.go", "web/b.ts"}})
	if !strings.Contains(merger, "VERDICT: merged") || !strings.Contains(merger, "git push --force-with-lease") {
		t.Errorf("merger proof pointer wrong:\n%s", merger)
	}
	if !strings.Contains(merger, "internal/a.go") || !strings.Contains(merger, "web/b.ts") {
		t.Errorf("parked conflict list missing:\n%s", merger)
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
	tools := LoadRootfsTools(dir)
	if len(tools) != 1 || tools[0].Name != "rg" {
		t.Fatalf("generated manifest not preferred: %#v", tools)
	}
	fallback := LoadRootfsTools(t.TempDir())
	if len(fallback) == 0 {
		t.Fatal("missing manifest should fall back to DefaultTools")
	}
}
