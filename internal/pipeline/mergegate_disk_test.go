package pipeline

// MAQ-298: the merge gate must not materialize or spill into a small /tmp.
// The clone root comes from the configured workspace root (ADR-0022 L2),
// the gate's TMPDIR/GOTMPDIR are forced to that same per-gate root instead
// of inheriting the daemon's ambient /tmp, and abandoned trees/stale Go work
// dirs are reclaimed before materialization.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestGateEnv_ForcesConfiguredTmpDir(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp/ambient")
	t.Setenv("GOTMPDIR", "/tmp/ambient-go")
	t.Setenv("GOWORK", "/ambient/go.work")
	t.Setenv("DATABASE_URL", "postgres://secret")

	env := gateEnv("/home/maquinista/gateclone-123")
	got := envMap(env)
	if got["TMPDIR"] != "/home/maquinista/gateclone-123" {
		t.Errorf("TMPDIR = %q, want the gate clone root", got["TMPDIR"])
	}
	if got["GOTMPDIR"] != "/home/maquinista/gateclone-123" {
		t.Errorf("GOTMPDIR = %q, want the gate clone root", got["GOTMPDIR"])
	}
	if _, leak := got["DATABASE_URL"]; leak {
		t.Error("DATABASE_URL leaked into the gate env")
	}
	if got["GOWORK"] != "off" {
		t.Errorf("GOWORK = %q, want off (ambient workspaces must not capture fixtures)", got["GOWORK"])
	}
	// The ambient TMPDIR must be replaced, not merely shadowed by a later
	// duplicate (exec env order is not a contract).
	var tmpCount int
	for _, kv := range env {
		if strings.HasPrefix(kv, "TMPDIR=") {
			tmpCount++
		}
	}
	if tmpCount != 1 {
		t.Errorf("TMPDIR appears %d times in gate env, want exactly 1", tmpCount)
	}
	var goworkCount int
	for _, kv := range env {
		if strings.HasPrefix(kv, "GOWORK=") {
			goworkCount++
		}
	}
	if goworkCount != 1 {
		t.Errorf("GOWORK appears %d times in gate env, want exactly 1", goworkCount)
	}
}

func TestCleanupGateRoot_ReclaimsAbandonedAndStale(t *testing.T) {
	root := t.TempDir()
	cwd := t.TempDir() // unrelated: never the host tree being swept

	// An abandoned gate clone (no owner marker, not the current cwd).
	clone := filepath.Join(root, gateCloneDirPrefix+"abandoned")
	if err := os.MkdirAll(clone, 0o755); err != nil {
		t.Fatal(err)
	}
	// A stale Go work dir and a live-looking recent one.
	stale := filepath.Join(root, goBuildDirPrefix+"stale")
	fresh := filepath.Join(root, goBuildDirPrefix+"fresh")
	for _, dir := range []string{stale, fresh} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	old := now.Add(-staleGateTempAge - time.Minute)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	cleanupGateRoot(root, cwd, now)

	for _, gone := range []string{clone, stale} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still exists after cleanup (err=%v)", gone, err)
		}
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("fresh go-build dir was removed (concurrent compile): %v", err)
	}
}
