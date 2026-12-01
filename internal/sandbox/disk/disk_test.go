package disk

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(t.TempDir())
}

func TestEnsureSparse(t *testing.T) {
	s := newTestStore(t)
	path, err := s.Ensure("agent-a", 1<<30) // 1 GiB apparent
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() != 1<<30 {
		t.Fatalf("apparent size = %d, want %d", fi.Size(), 1<<30)
	}
	if alloc := AllocatedOf(fi); alloc > 1<<20 { // sparse: far below apparent
		t.Fatalf("allocated = %d bytes, want sparse (<1 MiB)", alloc)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Fatalf("perm = %o, want 600", mode)
	}
}

func TestEnsureNeverShrinksOrRewrites(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Ensure("agent-a", 1<<20); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	// Write a marker inside the sparse image, then re-Ensure smaller.
	f, err := os.OpenFile(s.Path("agent-a"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := f.WriteAt([]byte("keep-me"), 10); err != nil {
		t.Fatalf("write: %v", err)
	}
	f.Close()

	if _, err := s.Ensure("agent-a", 512); err != nil {
		t.Fatalf("Ensure smaller: %v", err)
	}
	fi, err := os.Stat(s.Path("agent-a"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() != 1<<20 {
		t.Fatalf("size = %d, want unchanged %d", fi.Size(), 1<<20)
	}
	got := make([]byte, 7)
	rf, _ := os.Open(s.Path("agent-a"))
	defer rf.Close()
	if _, err := rf.ReadAt(got, 10); err != nil || string(got) != "keep-me" {
		t.Fatalf("content rewritten: %q err=%v", string(got), err)
	}

	if _, err := s.Ensure("agent-c", 0); err == nil {
		t.Fatal("Ensure size 0: expected error")
	}
}

func TestListAndStats(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Ensure("b-agent", 2<<20); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := s.Ensure("a-agent", 1<<20); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	// Foreign file in the overlay dir must be ignored by List and GC.
	if err := os.WriteFile(filepath.Join(s.OverlayDir(), "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write notes: %v", err)
	}

	files, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("List len = %d, want 2", len(files))
	}
	if files[0].AgentID != "a-agent" || files[1].AgentID != "b-agent" {
		t.Fatalf("List not sorted by agent: %v, %v", files[0].AgentID, files[1].AgentID)
	}

	st, err := s.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.Files != 2 || st.Apparent != 3<<20 {
		t.Fatalf("Stats = %+v, want files=2 apparent=%d", st, 3<<20)
	}
	if st.Allocated >= st.Apparent {
		t.Fatalf("allocated %d >= apparent %d, expected sparse", st.Allocated, st.Apparent)
	}
	if st.Free <= 0 {
		t.Fatalf("free bytes = %d, want > 0", st.Free)
	}
}

func TestGCSafety(t *testing.T) {
	s := newTestStore(t)
	old := time.Now().Add(-48 * time.Hour)
	for _, id := range []string{"old-stale", "fresh-stale", "old-active"} {
		if _, err := s.Ensure(id, 1<<20); err != nil {
			t.Fatalf("Ensure %s: %v", id, err)
		}
	}
	for _, id := range []string{"old-stale", "old-active"} {
		if err := os.Chtimes(s.Path(id), old, old); err != nil {
			t.Fatalf("Chtimes %s: %v", id, err)
		}
	}

	active := map[string]bool{"old-active": true}
	removed, err := s.GC(24*time.Hour, active)
	if err != nil {
		t.Fatalf("GC: %v", err)
	}
	if len(removed) != 1 || removed[0].AgentID != "old-stale" {
		t.Fatalf("GC removed %v, want only old-stale", removed)
	}
	for _, id := range []string{"fresh-stale", "old-active"} {
		if _, err := os.Stat(s.Path(id)); err != nil {
			t.Fatalf("%s was removed by GC: %v", id, err)
		}
	}

	if _, err := s.GC(0, active); err == nil {
		t.Fatal("GC min-age 0: expected error")
	}
}

func TestRemove(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Ensure("agent-a", 1<<20); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	ok, err := s.Remove("agent-a")
	if err != nil || !ok {
		t.Fatalf("Remove = %v, %v; want true, nil", ok, err)
	}
	ok, err = s.Remove("agent-a") // idempotent
	if err != nil || ok {
		t.Fatalf("second Remove = %v, %v; want false, nil", ok, err)
	}
}
