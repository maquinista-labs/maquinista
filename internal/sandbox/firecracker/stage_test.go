package firecracker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// findBin resolves a binary off-PATH too (Debian keeps e2fsprogs in /sbin,
// absent from an unprivileged daemon's PATH); "" when unavailable.
func findBin(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, c := range []string{"/sbin/" + name, "/usr/sbin/" + name} {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// debugfsBanner is the stderr version line debugfs prints on every run;
// CombinedOutput rides it alongside any stdout readback.
var debugfsBanner = "debugfs 1.47.2 (1-Jan-2025)\n"

func runBin(bin string, args ...string) (string, error) {
	out, err := exec.Command(bin, args...).CombinedOutput()
	return string(out), err
}

// ---------------------------------------------------------------- StageIn

func TestStageInWritesFilesUnderRunDir(t *testing.T) {
	p, runDir := testProvider(t, &fakeLauncher{t: t})
	files := map[string][]byte{
		"worktree.tar": []byte("TARDATA"),
		"task.bundle":  []byte("BUNDLEDATA"),
	}
	if err := p.StageIn("agent-1", files); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(runDir, "agent-1", stageDirName, name))
		if err != nil {
			t.Fatalf("staged file %s: %v", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("staged %s = %q, want %q", name, got, want)
		}
	}
}

// Staging starts clean: leftovers from an earlier round of the same id
// must not survive into the next stage (crash-consistency contract:
// every spawn stages fresh).
func TestStageInReplacesStaleStage(t *testing.T) {
	p, runDir := testProvider(t, &fakeLauncher{t: t})
	stale := filepath.Join(runDir, "agent-1", stageDirName)
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "stale.bin"), []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.StageIn("agent-1", map[string][]byte{"fresh.bin": []byte("NEW")}); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stale, "stale.bin")); !os.IsNotExist(err) {
		t.Errorf("stale stage file survived StageIn")
	}
	if got, _ := os.ReadFile(filepath.Join(stale, "fresh.bin")); string(got) != "NEW" {
		t.Errorf("fresh stage file = %q", got)
	}
}

func TestStageInValidation(t *testing.T) {
	p, _ := testProvider(t, &fakeLauncher{t: t})
	if err := p.StageIn("../escape", map[string][]byte{"x": []byte("x")}); err == nil {
		t.Error("bad instance id accepted")
	}
	if err := p.StageIn("a1", map[string][]byte{"../evil": []byte("x")}); err == nil {
		t.Error("bad file name accepted")
	}
	if err := p.StageIn("a1", map[string][]byte{"empty.bin": nil}); err == nil {
		t.Error("empty file accepted")
	}
	if err := p.StageIn("a1", map[string][]byte{}); err == nil {
		t.Error("empty file set accepted")
	}
	big := make([]byte, stageMaxFileBytes+1)
	if err := p.StageIn("a1", map[string][]byte{"big.bin": big}); err == nil {
		t.Error("oversize file accepted")
	}
}

// ------------------------------------------------- Spawn consumes stage

// A staged id must reach the launcher as a StageDir on the VMSpec (the
// injection point is inside Launch, pre-boot), and the host copy must be
// consumed by the spawn — removed on the success path.
func TestSpawnConsumesStageDir(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, runDir := testProvider(t, l)
	if err := p.StageIn("a1", map[string][]byte{"worktree.tar": []byte("T")}); err != nil {
		t.Fatalf("StageIn: %v", err)
	}
	if _, err := p.Spawn("maq", "a1", "/work", "", map[string]string{"RUNNER_TYPE": "pi"}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	specs := l.launchSpecs()
	if len(specs) != 1 {
		t.Fatalf("launches = %d, want 1", len(specs))
	}
	want := filepath.Join(runDir, "a1", stageDirName)
	if specs[0].StageDir != want {
		t.Errorf("VMSpec.StageDir = %q, want %q", specs[0].StageDir, want)
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Errorf("stage dir %s survived the spawn — host copy must be consumed", want)
	}
}

func TestSpawnWithoutStagePassesNoStageDir(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, _ := testProvider(t, l)
	if _, err := p.Spawn("maq", "a1", "/work", "", map[string]string{"RUNNER_TYPE": "pi"}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if got := l.launchSpecs()[0].StageDir; got != "" {
		t.Errorf("VMSpec.StageDir = %q, want empty for an unstaged spawn", got)
	}
}

// ------------------------------------------------- debugfs injection

// The real injection path against scratch ext4 images: files land under
// /stage byte-identical, and a silent debugfs failure (allocation overflow
// — debugfs exits 0!) is caught by the size verification. Skipped on hosts
// without e2fsprogs — the gate is the box (barceloneta carries debugfs in
// /sbin), where the run-log proof exercises it for real.
func TestInjectStageIntoScratchDisk(t *testing.T) {
	mke2fs := findBin("mke2fs")
	debugfs := findBin("debugfs")
	if mke2fs == "" || debugfs == "" {
		t.Skip("e2fsprogs (mke2fs/debugfs) unavailable on this host")
	}
	root := t.TempDir()
	empty := filepath.Join(root, "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}

	// -- happy path: fresh 16M disk, two files, byte-exact readback.
	img := filepath.Join(root, "disk.img")
	if out, err := runBin(mke2fs, "-q", "-F", "-t", "ext4", "-d", empty, img, "16M"); err != nil {
		t.Fatalf("mke2fs: %v: %s", err, out)
	}
	stage := filepath.Join(root, "stage")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	payload := []byte(strings.Repeat("STAGE-MAQ301-", 4096)) // ~52 KiB
	if err := os.WriteFile(filepath.Join(stage, "worktree.tar"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "task.bundle"), []byte("BUNDLE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := injectStage(img, stage); err != nil {
		t.Fatalf("injectStage: %v", err)
	}
	if got, err := runBin(debugfs, "-R", "cat /stage/task.bundle", img); err != nil || strings.TrimPrefix(got, debugfsBanner) != "BUNDLE" {
		t.Errorf("readback task.bundle = %q (err %v), want BUNDLE", got, err)
	}
	if got, err := runBin(debugfs, "-R", "cat /stage/worktree.tar", img); err != nil || len(got) != len(payload)+len(debugfsBanner) {
		t.Errorf("readback worktree.tar len = %d (err %v), want payload+%d (stderr banner rides CombinedOutput)", len(got), err, len(debugfsBanner))
	}

	// -- oversize path: a FRESH image (the real flow never re-injects a used
	// one) plus a file bigger than the whole allocation: injectStage must
	// catch the silent allocation failure and return an error. Kept small
	// (16M/32M) — t.TempDir is tmpfs on some boxes and this test must not
	// evict concurrent suites (ADR-0119 burst law).
	img2 := filepath.Join(root, "disk2.img")
	if out, err := runBin(mke2fs, "-q", "-F", "-t", "ext4", "-d", empty, img2, "16M"); err != nil {
		t.Fatalf("mke2fs 2: %v: %s", err, out)
	}
	stage2 := filepath.Join(root, "stage2")
	if err := os.MkdirAll(stage2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage2, "huge.bin"), make([]byte, 32<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := injectStage(img2, stage2); err == nil {
		t.Error("injectStage succeeded with a file over the image's allocation capacity — silent debugfs failure passed as success")
	}
}

// ------------------------------------------------- orphan sweep

// An abandoned stage (StageIn ran, Spawn never did) must be collected by
// the orphan sweep like any other space-heavy artifact.
func TestOrphanSweepCollectsAbandonedStage(t *testing.T) {
	runDir := t.TempDir()
	id := "abandoned"
	stage := filepath.Join(runDir, id, stageDirName)
	if err := os.MkdirAll(stage, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "worktree.tar"), make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(runDir, id), old, old); err != nil {
		t.Fatal(err)
	}
	collected, err := sweepOrphans(runDir, time.Hour, time.Now, func() (map[string]bool, error) {
		return map[string]bool{}, nil
	})
	if err != nil {
		t.Fatalf("sweepOrphans: %v", err)
	}
	if len(collected) != 1 {
		t.Fatalf("collected %d dirs, want 1", len(collected))
	}
	found := false
	for _, f := range collected[0].Files {
		if strings.Contains(f, "worktree.tar") {
			found = true
		}
	}
	if !found {
		t.Errorf("stage file not accounted in %v", collected[0].Files)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Errorf("abandoned stage dir survived the sweep")
	}
}
