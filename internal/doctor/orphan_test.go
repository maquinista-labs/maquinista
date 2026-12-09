package doctor

// Unit tests for the MAQ-293 firecracker arm of the doctor sweep loop:
// the orphan run-dir collector runs where its premise holds (firecracker
// backend + a run dir), its tallies land in Result, and the tmux-only
// session arm stays untouched. The seam var (sweepOrphans) is swapped so
// no /proc scan or filesystem staging is needed; the collector's own
// behavior is tested in internal/sandbox/firecracker.

import (
	"errors"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker"
)

func withOrphanSeam(t *testing.T, result []firecracker.CollectedDir, err error) *[]string {
	t.Helper()
	var calls []string
	prev := sweepOrphans
	sweepOrphans = func(runDir string, grace time.Duration) ([]firecracker.CollectedDir, error) {
		calls = append(calls, runDir)
		return result, err
	}
	t.Cleanup(func() { sweepOrphans = prev })
	return &calls
}

func TestSweep_FirecrackerRunsOrphanSweep(t *testing.T) {
	calls := withOrphanSeam(t, []firecracker.CollectedDir{
		{Dir: "/home/o/sandbox-run/agent-1", Files: []string{"disk.img", "serial.log"}, Bytes: 435 << 20},
		{Dir: "/home/o/sandbox-run/agent-2", Files: []string{"disk.img"}, Bytes: 435 << 20},
	}, nil)

	cfg := Config{
		SandboxBackend: "firecracker",
		SandboxRunDir:  "/home/o/sandbox-run",
		OrphanGrace:    7 * time.Minute,
	}
	// MAQ-321: the task sweep (backend-independent, host-side task state)
	// runs BEFORE the firecracker gate and needs the DB — the old nil-pool
	// shortcut is gone. The session sweep's no-run proof is the zeroed
	// session fields below; the empty tasks table keeps the task arm silent.
	pool := testPool(t)
	res, err := SweepOnce(t.Context(), pool, cfg)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("orphan sweep called %d time(s), want 1", len(*calls))
	}
	if (*calls)[0] != "/home/o/sandbox-run" {
		t.Errorf("runDir = %q, want the config's run dir", (*calls)[0])
	}
	if res.Orphans != 2 {
		t.Errorf("Orphans = %d, want 2", res.Orphans)
	}
	if res.OrphanBytes != 870<<20 {
		t.Errorf("OrphanBytes = %d, want %d", res.OrphanBytes, 870<<20)
	}
	// The session arm must not have produced anything.
	if res.Detected != 0 || res.Opened != 0 || res.AutoHealed != 0 {
		t.Errorf("session sweep ran under firecracker: %+v", res)
	}
}

func TestSweep_FirecrackerOrphanSweepErrorPropagates(t *testing.T) {
	withOrphanSeam(t, nil, errors.New("proc scan failed"))

	res, err := SweepOnce(t.Context(), testPool(t), Config{
		SandboxBackend: "firecracker",
		SandboxRunDir:  "/home/o/sandbox-run",
	})
	if err == nil {
		t.Fatal("sweep error swallowed — the boot/periodic logs would stay silent")
	}
	if res.Orphans != 0 {
		t.Errorf("Orphans = %d on error, want 0", res.Orphans)
	}
}

func TestSweep_FirecrackerNoRunDirSkipsOrphanSweep(t *testing.T) {
	calls := withOrphanSeam(t, nil, nil)

	res, err := SweepOnce(t.Context(), testPool(t), Config{SandboxBackend: "firecracker"})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("orphan sweep ran without a run dir: %v", *calls)
	}
	if res.Orphans != 0 {
		t.Errorf("Orphans = %d, want 0", res.Orphans)
	}
}

func TestSweep_TmuxBackendSkipsOrphanSweep(t *testing.T) {
	pool := testPool(t)
	calls := withOrphanSeam(t, nil, nil)

	// tmux backend: the orphan premise (firecracker runDirs) does not
	// hold — the arm must stay off even when a run dir is configured.
	res, err := SweepOnce(t.Context(), pool, Config{
		SandboxRunDir: "/home/o/sandbox-run",
	})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("orphan sweep ran under tmux backend: %v", *calls)
	}
	if res.Orphans != 0 {
		t.Errorf("Orphans = %d, want 0", res.Orphans)
	}
}

func TestEffectiveOrphanGrace(t *testing.T) {
	if got := (Config{}).EffectiveOrphanGrace(); got != DefaultOrphanGrace {
		t.Errorf("zero config grace = %s, want default %s", got, DefaultOrphanGrace)
	}
	if got := (Config{OrphanGrace: time.Second}).EffectiveOrphanGrace(); got != time.Second {
		t.Errorf("configured grace = %s, want 1s", got)
	}
}

func TestHumanBytes(t *testing.T) {
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{0, "0B"},
		{512, "512B"},
		{1024, "1.0KiB"},
		{15 * 1024, "15KiB"},
		{435 << 20, "435MiB"},
		{3 * 1024 * 1024, "3.0MiB"},
		{7 * 1024 * 1024 * 1024, "7.0GiB"},
	} {
		if got := humanBytes(tc.in); got != tc.want {
			t.Errorf("humanBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
