// destroy_test.go — the Destroyer capability (MAQ-335): retirement is not
// teardown, so teardown must be callable by id. These tests pin the three
// enforcement layers (registry Kill, /proc binding enforcement, artifact
// collection with the snapshot guard) against the fake guest/launcher
// harness, with the /proc scan injected.
package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// seedArtifacts writes the space-heavy runtime artifacts a booted VM's
// runDir carries (what collectArtifacts is allowed to remove) plus the
// durable record (what it must keep). Socket names the fake guest already
// bound are left alone — open(2) on a unix socket path is ENXIO.
func seedArtifacts(t *testing.T, runDir string) {
	t.Helper()
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	for _, name := range []string{"disk.img", "serial.log", "api.sock", "vmux.sock", "config.json", "profile.txt"} {
		path := filepath.Join(runDir, name)
		if _, err := os.Stat(path); err == nil {
			continue // already created by the harness (the fake guest's socket)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
}

func TestDestroyProviderOwnedLeg(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, runDir := testProvider(t, l)

	if _, err := p.Spawn("maq", "reviewer-task-r16", "/work", "pi", nil); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	vmDir := filepath.Join(runDir, "reviewer-task-r16")
	seedArtifacts(t, vmDir)

	if err := p.Destroy("reviewer-task-r16"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if got := l.stopCount(); got != 1 {
		t.Fatalf("VM process stops = %d, want 1 (the registry-owned instance dies through its Kill)", got)
	}
	// The registry entry is gone: a destroyed leg never respawns under the
	// same id through the "already running" guard.
	p.mu.Lock()
	_, tracked := p.vms["reviewer-task-r16"]
	p.mu.Unlock()
	if tracked {
		t.Fatal("destroyed leg still tracked in the provider registry")
	}
	// Space-heavy artifacts collected, durable record kept.
	for _, gone := range []string{"disk.img", "serial.log", "api.sock", "vmux.sock"} {
		if _, err := os.Stat(filepath.Join(vmDir, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("artifact %s survived Destroy (err=%v)", gone, err)
		}
	}
	for _, kept := range []string{"config.json", "profile.txt"} {
		if _, err := os.Stat(filepath.Join(vmDir, kept)); err != nil {
			t.Fatalf("durable record %s removed by Destroy: %v", kept, err)
		}
	}
}

func TestDestroyUnbootedIsNoop(t *testing.T) {
	l := &fakeLauncher{t: t}
	p, _ := testProvider(t, l)
	p.stopBound = func(dir string) int { return 0 }

	if err := p.Destroy("never-booted-r99"); err != nil {
		t.Fatalf("Destroy on an unbooted id must be a no-op, got %v", err)
	}
	if err := p.Destroy("../escape"); err == nil {
		t.Fatal("Destroy must reject ids that fail vmIDRe")
	}
}

func TestDestroyUntrackedBootEnforcement(t *testing.T) {
	// An untracked leg: booted by a previous daemon process — no registry
	// entry. Destroy must still (a) run the enforcement stop for the live
	// process and (b) collect the artifacts.
	l := &fakeLauncher{t: t}
	p, runDir := testProvider(t, l)
	vmDir := filepath.Join(runDir, "reviewer-old-r7")
	seedArtifacts(t, vmDir)

	stopped := ""
	p.stopBound = func(dir string) int {
		stopped = dir
		return 1 // one live process was bound
	}
	if err := p.Destroy("reviewer-old-r7"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if stopped != vmDir {
		t.Fatalf("enforcement stop ran on %q, want %q", stopped, vmDir)
	}
	if _, err := os.Stat(filepath.Join(vmDir, "disk.img")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("untracked leg's disk survived Destroy")
	}
}

func TestDestroyKeepsSnapshotArtifacts(t *testing.T) {
	// A hibernated leg's disk.img backs a restorable snapshot (MAQ-290
	// contract, shared with the orphan sweep): Destroy stops the process
	// bookkeeping but keeps the disk.
	l := &fakeLauncher{t: t}
	p, runDir := testProvider(t, l)
	vmDir := filepath.Join(runDir, "reviewer-hib-r2")
	seedArtifacts(t, vmDir)
	if err := os.WriteFile(filepath.Join(vmDir, "snapshot-memory"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	if err := p.Destroy("reviewer-hib-r2"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vmDir, "disk.img")); err != nil {
		t.Fatalf("hibernated leg's disk.img removed by Destroy: %v", err)
	}
}

func TestLiveLegsEnumeratesBoundDirs(t *testing.T) {
	l := &fakeLauncher{t: t}
	p, runDir := testProvider(t, l)

	for _, id := range []string{"leg-live", "leg-dead", "not-a-vm-dir"} {
		if err := os.MkdirAll(filepath.Join(runDir, id), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", id, err)
		}
	}
	p.procScan = func() (map[string]bool, error) {
		return map[string]bool{
			filepath.Join(runDir, "leg-live"): true,
			filepath.Join(runDir, "leg-dead"): false,
		}, nil
	}
	legs, err := p.LiveLegs()
	if err != nil {
		t.Fatalf("LiveLegs: %v", err)
	}
	if len(legs) != 1 || legs[0] != "leg-live" {
		t.Fatalf("LiveLegs = %v, want [leg-live] (only dirs a live process binds; non-VM dir names excluded)", legs)
	}
}

func TestLiveLegsNoRunDir(t *testing.T) {
	l := &fakeLauncher{t: t}
	p, _ := testProvider(t, l)
	if legs, err := p.LiveLegs(); err != nil || legs != nil {
		t.Fatalf("LiveLegs on a never-booted RunDir = %v, %v; want nil, nil", legs, err)
	}
}
