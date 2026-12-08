package firecracker

// Unit tests for the MAQ-293 orphan sweep: dead runDirs lose their
// space-heavy artifacts (disk.img, serial.log, sockets), live-bound dirs
// and fresh (grace-window) dirs are untouched, hibernated (snapshot)
// dirs are never collected, and the /proc arg parsing that decides
// "bound" matches the launcher's exact invocation shape.

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeLive builds a procScanner over a fixed set of bound dirs.
func fakeLive(dirs ...string) procScanner {
	set := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		set[d] = true
	}
	return func() (map[string]bool, error) { return set, nil }
}

// seedVMRunDir writes a full runDir layout: runtime artifacts the sweep
// should collect plus the durable record it must keep.
func seedVMRunDir(t *testing.T, root, id string) string {
	t.Helper()
	dir := filepath.Join(root, id)
	if err := os.MkdirAll(filepath.Join(dir, "transcript"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	files := map[string]int{
		"disk.img":           415 << 20, // the ≥400MB prize
		"serial.log":         12_345,
		"api.sock":           0,
		"vmux.sock":          0,
		"vmux.sock_5004":     0, // egress listener socket
		"config.json":        512,
		"profile.txt":        3,
		"transcript/t.jsonl": 4096,
	}
	for name, size := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// ageDir backdates a dir's mtime past any sane grace window.
func ageDir(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

func TestSweepOrphans_CollectsDeadDirArtifacts(t *testing.T) {
	root := t.TempDir()
	dir := seedVMRunDir(t, root, "agent-1")
	ageDir(t, dir)

	collected, err := sweepOrphans(root, 5*time.Minute, time.Now, fakeLive())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 1 {
		t.Fatalf("collected %d dir(s), want 1: %+v", len(collected), collected)
	}
	got := map[string]bool{}
	for _, f := range collected[0].Files {
		got[f] = true
	}
	for _, want := range []string{"disk.img", "serial.log", "api.sock", "vmux.sock", "vmux.sock_5004"} {
		if !got[want] {
			t.Errorf("%s not collected (files: %v)", want, collected[0].Files)
		}
	}
	if len(collected[0].Files) != 5 {
		t.Errorf("collected %d file(s), want 5: %v", len(collected[0].Files), collected[0].Files)
	}
	wantBytes := int64(415<<20) + 12_345 // disk.img + serial.log; sockets are empty
	if collected[0].Bytes != wantBytes {
		t.Errorf("bytes = %d, want %d (sockets are empty files)", collected[0].Bytes, wantBytes)
	}

	// The durable record stays: transcript mirror, config, profile.
	for _, kept := range []string{"config.json", "profile.txt", "transcript/t.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(kept))); err != nil {
			t.Errorf("%s was removed — the durable record must stay", kept)
		}
	}
	// The artifacts are really gone.
	for _, gone := range []string{"disk.img", "serial.log", "vmux.sock_5004"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s still present after collection", gone)
		}
	}
}

func TestSweepOrphans_SkipsLiveBoundDir(t *testing.T) {
	root := t.TempDir()
	dir := seedVMRunDir(t, root, "agent-2")
	ageDir(t, dir)

	collected, err := sweepOrphans(root, 5*time.Minute, time.Now, fakeLive(dir))
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 0 {
		t.Fatalf("live-bound dir collected: %+v", collected)
	}
	if _, err := os.Stat(filepath.Join(dir, "disk.img")); err != nil {
		t.Errorf("disk.img of a LIVE VM was removed")
	}
}

func TestSweepOrphans_GraceSkipsFreshDir(t *testing.T) {
	root := t.TempDir()
	// Fresh dir, no process bound — the just-booting VM race: dir mtime
	// inside the grace window must mask the missing /proc binding.
	dir := seedVMRunDir(t, root, "agent-3")

	collected, err := sweepOrphans(root, 5*time.Minute, time.Now, fakeLive())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 0 {
		t.Fatalf("fresh dir collected within grace: %+v", collected)
	}
	if _, err := os.Stat(filepath.Join(dir, "disk.img")); err != nil {
		t.Errorf("disk.img of a booting VM was removed")
	}
}

func TestSweepOrphans_GraceExpiredCollects(t *testing.T) {
	root := t.TempDir()
	dir := seedVMRunDir(t, root, "agent-3b")
	// Same dir but the clock moved past grace: the VM never bound a
	// process, its artifacts are garbage.
	collected, err := sweepOrphans(root, time.Minute, func() time.Time {
		return time.Now().Add(2 * time.Minute)
	}, fakeLive())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 1 {
		t.Fatalf("collected %d dir(s), want 1", len(collected))
	}
	if _, err := os.Stat(filepath.Join(dir, "disk.img")); !os.IsNotExist(err) {
		t.Errorf("disk.img survived an expired grace window")
	}
}

func TestSweepOrphans_SnapshotArtifactsKept(t *testing.T) {
	root := t.TempDir()
	dir := seedVMRunDir(t, root, "agent-4")
	ageDir(t, dir)
	// FC snapshot artifacts: a hibernated (restorable) VM. Its disk.img
	// backs the snapshot — collecting it would destroy resume state.
	for _, s := range []string{"snapshot-memory", "snapshot-disk"} {
		if err := os.WriteFile(filepath.Join(dir, s), []byte("x"), 0o644); err != nil {
			t.Fatalf("write %s: %v", s, err)
		}
	}

	collected, err := sweepOrphans(root, 5*time.Minute, time.Now, fakeLive())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 0 {
		t.Fatalf("hibernated dir collected: %+v", collected)
	}
	if _, err := os.Stat(filepath.Join(dir, "disk.img")); err != nil {
		t.Errorf("disk.img of a HIBERNATED VM was removed — snapshots need it to resume")
	}
}

func TestSweepOrphans_MissingRunDirIsNoop(t *testing.T) {
	root := filepath.Join(t.TempDir(), "never-spawned")
	collected, err := sweepOrphans(root, time.Minute, time.Now, fakeLive())
	if err != nil {
		t.Fatalf("missing run dir must be a no-op, got error: %v", err)
	}
	if len(collected) != 0 {
		t.Fatalf("collected from a missing dir: %+v", collected)
	}
}

func TestSweepOrphans_IgnoresNonVMDirsAndFiles(t *testing.T) {
	root := t.TempDir()
	// Names outside vmIDRe's contract are not VM run dirs — leave them.
	for _, name := range []string{"lost+found", "with space", "UPPER-ok", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "disk.img"), []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	ageDir(t, root)
	// A stray file at the top level is not a per-VM dir either.
	if err := os.WriteFile(filepath.Join(root, "disk.img"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	collected, err := sweepOrphans(root, time.Minute, time.Now, fakeLive())
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 0 {
		t.Fatalf("non-VM dirs collected: %+v", collected)
	}
	for _, name := range []string{"lost+found", "with space", "UPPER-ok", ".hidden"} {
		if _, err := os.Stat(filepath.Join(root, name, "disk.img")); err != nil {
			t.Errorf("%s/disk.img was removed — not a VM run dir", name)
		}
	}
}

func TestSweepOrphans_RelativeRunDirMatchesAbsBinding(t *testing.T) {
	// A relative runDir must normalize to the same dir the /proc args
	// name — otherwise a live VM's dir would look orphaned.
	root := t.TempDir()
	dir := seedVMRunDir(t, root, "agent-5")
	ageDir(t, dir)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(wd) })

	collected, err := sweepOrphans(".", 5*time.Minute, time.Now, fakeLive(dir))
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(collected) != 0 {
		t.Fatalf("relative runDir broke the live binding: %+v", collected)
	}
}

func TestBoundRunDir(t *testing.T) {
	dir := "/home/o/sandbox-run/agent-1"
	for _, tc := range []struct {
		name string
		args []string
		want string
		ok   bool
	}{
		{
			name: "config-file arg (launcher shape)",
			args: []string{"firecracker-v1.7-x86_64", "--api-sock", dir + "/api.sock", "--config-file", dir + "/config.json"},
			want: dir, ok: true,
		},
		{
			name: "api-sock only",
			args: []string{"firecracker", "--api-sock", dir + "/api.sock"},
			want: dir, ok: true,
		},
		{
			name: "flag without value",
			args: []string{"firecracker", "--config-file"},
			want: "", ok: false,
		},
		{
			name: "no binding flags",
			args: []string{"firecracker", "--version"},
			want: "", ok: false,
		},
		{
			name: "empty cmdline (zombie)",
			args: []string{""},
			want: "", ok: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := boundRunDir(tc.args)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v (got %q)", ok, tc.ok, got)
			}
			if ok && got != tc.want {
				t.Errorf("dir = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLiveProcRunDirs_NoError(t *testing.T) {
	// Sanity: the real scan works on Linux (barceloneta) and never binds
	// this test process (it carries no --api-sock/--config-file args).
	bound, err := liveProcRunDirs()
	if err != nil {
		t.Fatalf("proc scan: %v", err)
	}
	if bound == nil {
		t.Fatal("nil map — callers would treat every dir as unbound by accident")
	}
	if bound["/definitely/not/a/run-dir"] {
		t.Fatal("phantom binding")
	}
}

func TestIsPIDName(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"123", true}, {"0", true}, {"", false}, {"1a", false}, {"acpi", false},
	} {
		if got := isPIDName(tc.in); got != tc.want {
			t.Errorf("isPIDName(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
