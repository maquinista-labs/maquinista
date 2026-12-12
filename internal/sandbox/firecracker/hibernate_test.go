// hibernate_test.go — MAQ-290 mechanics: suspend snapshots through the FC API
// and stops the process with the per-VM disk intact; resume restarts FC,
// loads the snapshot, removes the snapshot files and reattaches the PTY;
// Discard collects a terminal hibernated leg including its disk. The policy
// tests pin the idle threshold and LRU overflow ordering.
package firecracker

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeFCAPI serves the two FC endpoints Suspend/Resume use. It records the
// request sequence and materializes snapshot files on create.
type fakeFCAPI struct {
	mu       sync.Mutex
	requests []string
	ln       net.Listener
}

func startFakeFCAPI(t *testing.T, runDir string) *fakeFCAPI {
	t.Helper()
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(runDir, "api.sock")
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen api.sock: %v", err)
	}
	f := &fakeFCAPI{ln: ln}
	mux := http.NewServeMux()
	mux.HandleFunc("/vm", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.record("patch /vm " + body["state"])
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/snapshot/create", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := os.WriteFile(body["snapshot_path"], []byte("state"), 0o644); err != nil {
			t.Errorf("write snapshot state: %v", err)
		}
		if err := os.WriteFile(body["mem_file_path"], []byte("memory"), 0o644); err != nil {
			t.Errorf("write snapshot memory: %v", err)
		}
		f.record("put /snapshot/create " + body["snapshot_type"])
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/snapshot/load", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["resume_vm"] != true {
			t.Errorf("snapshot load resume_vm = %v, want true", body["resume_vm"])
		}
		f.record("put /snapshot/load")
		w.WriteHeader(http.StatusNoContent)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return f
}

func (f *fakeFCAPI) record(s string) {
	f.mu.Lock()
	f.requests = append(f.requests, s)
	f.mu.Unlock()
}

func (f *fakeFCAPI) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// Restore gives fakeLauncher the optional Restorer capability: start a new
// fake guest (the snapshot's guest process is already running in memory) with
// an active child so the provider's PTY Attach succeeds.
func (l *fakeLauncher) Restore(spec RestoreSpec) (VMProcess, error) {
	uds := filepath.Join(spec.RunDir, "vmux.sock")
	g := newFakeGuest(l.t, uds)
	g.mu.Lock()
	g.child = &fakeChild{}
	g.mu.Unlock()
	l.mu.Lock()
	l.guests = append(l.guests, g)
	l.mu.Unlock()
	return &fakeProc{l: l, uds: uds, done: make(chan struct{})}, nil
}

func TestSuspendResumeRoundtrip(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, runDir := testProvider(t, l)
	api := startFakeFCAPI(t, filepath.Join(runDir, "a1"))

	inst, err := p.Spawn("maq", "a1", "/work", "pi", nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := inst.SendKeys("hello"); err != nil {
		t.Fatalf("SendKeys: %v", err)
	}
	// Keep a disk.img around: Suspend must preserve it for resume.
	if err := os.WriteFile(filepath.Join(runDir, "a1", "disk.img"), []byte("rootfs"), 0o644); err != nil {
		t.Fatalf("seed disk: %v", err)
	}
	// Seed profile.txt so the resumed Attach reopens the pi transcript mirror.
	if err := os.WriteFile(filepath.Join(runDir, "a1", "profile.txt"), []byte("pi\n"), 0o644); err != nil {
		t.Fatalf("seed profile: %v", err)
	}

	if err := p.Suspend("a1"); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	reqs := api.snapshot()
	want := []string{"patch /vm Paused", "put /snapshot/create Full"}
	if len(reqs) != len(want) || reqs[0] != want[0] || reqs[1] != want[1] {
		t.Fatalf("FC API requests = %v, want %v", reqs, want)
	}
	if _, err := os.Stat(filepath.Join(runDir, "a1", "disk.img")); err != nil {
		t.Fatalf("Suspend removed disk.img: %v", err)
	}
	hib, err := p.Hibernated()
	if err != nil || len(hib) != 1 || hib[0] != "a1" {
		t.Fatalf("Hibernated = %v, %v; want [a1]", hib, err)
	}
	if got := l.stopCount(); got != 1 {
		t.Fatalf("process stops = %d, want 1", got)
	}
	// The old guest listener will not exist after a real FC stop; emulate the
	// process teardown so Attach cannot accidentally reach it.
	l.guests[0].shutdown()

	if err := p.Resume("a1"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	reqs = api.snapshot()
	if reqs[len(reqs)-1] != "put /snapshot/load" {
		t.Fatalf("resume did not load snapshot: %v", reqs)
	}
	for _, f := range []string{"snapshot-state", "snapshot-memory"} {
		if _, err := os.Stat(filepath.Join(runDir, "a1", f)); !os.IsNotExist(err) {
			t.Fatalf("resume left %s behind (err=%v)", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(runDir, "a1", "disk.img")); err != nil {
		t.Fatalf("resume removed disk.img: %v", err)
	}
	resumed, err := p.Attach("maq", "a1")
	if err != nil || !resumed.Alive() {
		t.Fatalf("Attach after resume = %v, %v; want live", resumed, err)
	}
	if err := resumed.SendKeys("again"); err != nil {
		t.Fatalf("resumed drive: %v", err)
	}
	waitContains(t, resumed.(*Instance), "again")
}

func TestResumeReattachFailureKeepsDiskAndSnapshot(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, runDir := testProvider(t, l)
	vmDir := filepath.Join(runDir, "a1")
	startFakeFCAPI(t, vmDir)
	for _, f := range []string{"snapshot-state", "snapshot-memory", "disk.img"} {
		if err := os.WriteFile(filepath.Join(vmDir, f), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", f, err)
		}
	}
	if err := os.WriteFile(filepath.Join(vmDir, "profile.txt"), []byte("pi\n"), 0o644); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	// A file where the transcript mirror expects its directory forces the
	// reattach to fail after the snapshot has loaded.
	if err := os.WriteFile(filepath.Join(vmDir, "transcript"), []byte("not a dir"), 0o644); err != nil {
		t.Fatalf("seed transcript file: %v", err)
	}

	if err := p.Resume("a1"); err == nil {
		t.Fatal("Resume succeeded despite a failed reattach; want an error")
	}
	if _, err := os.Stat(filepath.Join(vmDir, "disk.img")); err != nil {
		t.Fatalf("failed resume removed disk.img (snapshot would be unrestorable): %v", err)
	}
	for _, f := range []string{"snapshot-state", "snapshot-memory"} {
		if _, err := os.Stat(filepath.Join(vmDir, f)); err != nil {
			t.Fatalf("failed resume removed %s; snapshot must stay retryable: %v", f, err)
		}
	}
	if got := l.keepDiskStopCount(); got != 1 {
		t.Fatalf("keep-disk stops = %d, want 1 (reattach failure must preserve disk)", got)
	}
}

func TestPlanHibernationIdleAndCap(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	cands := []HibernateCandidate{
		{ID: "old-idle", LastActivity: now.Add(-2 * time.Hour)},
		{ID: "busy-old", LastActivity: now.Add(-3 * time.Hour), Busy: true},
		{ID: "recent", LastActivity: now.Add(-1 * time.Minute)},
		{ID: "idle-2", LastActivity: now.Add(-45 * time.Minute)},
	}
	got := PlanHibernation(cands, now, 30*time.Minute, 0)
	want := []string{"old-idle", "idle-2"} // LRU order, busy never idle-suspended
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("idle plan = %v, want %v", got, want)
	}

	// Cap 2 with four live VMs: suspend least-recently-active until 2 remain,
	// including busy sessions only because overflow must be enforced.
	got = PlanHibernation(cands, now, 0, 2)
	want = []string{"busy-old", "old-idle"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("cap plan = %v, want %v", got, want)
	}

	if got := PlanHibernation(cands, now, 0, 0); len(got) != 0 {
		t.Fatalf("disabled policy suspended %v", got)
	}
}

func TestDiscardHibernatedLegRemovesSnapshotAndDisk(t *testing.T) {
	l := &fakeLauncher{t: t}
	p, runDir := testProvider(t, l)
	vmDir := filepath.Join(runDir, "dead-hib")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, f := range []string{"snapshot-state", "snapshot-memory", "disk.img", "config.json"} {
		if err := os.WriteFile(filepath.Join(vmDir, f), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", f, err)
		}
	}
	p.stopBound = func(dir string) int { return 0 }

	if err := p.Discard("dead-hib"); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	for _, f := range []string{"snapshot-state", "snapshot-memory", "disk.img"} {
		if _, err := os.Stat(filepath.Join(vmDir, f)); !os.IsNotExist(err) {
			t.Fatalf("Discard left %s (err=%v)", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(vmDir, "config.json")); err != nil {
		t.Fatalf("Discard removed durable config: %v", err)
	}
}

func TestSpawnRefusesToOverwriteHibernatedDisk(t *testing.T) {
	l := &fakeLauncher{t: t, startGuest: true}
	p, runDir := testProvider(t, l)
	vmDir := filepath.Join(runDir, "hib-spawn")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, f := range []string{"snapshot-state", "snapshot-memory", "disk.img"} {
		if err := os.WriteFile(filepath.Join(vmDir, f), []byte("x"), 0o644); err != nil {
			t.Fatalf("seed %s: %v", f, err)
		}
	}
	if _, err := p.Spawn("maq", "hib-spawn", "/work", "pi", nil); err == nil {
		t.Fatal("Spawn overwrote a hibernated disk; want a loud refusal")
	}
	if data, err := os.ReadFile(filepath.Join(vmDir, "disk.img")); err != nil || string(data) != "x" {
		t.Fatalf("hibernated disk changed: %q, %v", data, err)
	}
}
