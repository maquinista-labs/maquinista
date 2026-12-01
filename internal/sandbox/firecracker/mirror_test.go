package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMirrorRotationAndAppend exercises the sink contract directly: header
// switches/truncates the local file, appends land in the current one.
func TestMirrorRotationAndAppend(t *testing.T) {
	dir := t.TempDir()
	m, err := newTranscriptMirror(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	m.StartFile("/g/sess-1.jsonl")
	m.Append([]byte("one\\n"))
	m.Append([]byte("two\\n"))

	b, err := os.ReadFile(filepath.Join(dir, "sess-1.jsonl"))
	if err != nil {
		t.Fatalf("mirror file: %v", err)
	}
	if string(b) != "one\\ntwo\\n" {
		t.Fatalf("content = %q", b)
	}

	// Rotation: header for a new guest file opens a NEW local file; the old
	// one keeps its bytes.
	m.StartFile("/g/sess-2.jsonl")
	m.Append([]byte("fresh\\n"))
	b2, err := os.ReadFile(filepath.Join(dir, "sess-2.jsonl"))
	if err != nil {
		t.Fatalf("rotated file: %v", err)
	}
	if string(b2) != "fresh\\n" {
		t.Fatalf("rotated content = %q", b2)
	}
	b1, _ := os.ReadFile(filepath.Join(dir, "sess-1.jsonl"))
	if string(b1) != "one\\ntwo\\n" {
		t.Fatalf("old file changed on rotation: %q", b1)
	}

	// Re-header for the SAME file truncates (VM restart replays the file).
	m.StartFile("/g/sess-2.jsonl")
	m.Append([]byte("replay\\n"))
	b3, _ := os.ReadFile(filepath.Join(dir, "sess-2.jsonl"))
	if string(b3) != "replay\\n" {
		t.Fatalf("re-truncate failed: %q", b3)
	}
}

func TestMirrorDropsDataBeforeHeader(t *testing.T) {
	dir := t.TempDir()
	m, err := newTranscriptMirror(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.Append([]byte("orphan\\n")) // no header yet: protocol violation, dropped
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("data before header created files: %v", entries)
	}
	m.StartFile("/g/sess.jsonl")
	m.Append([]byte("good\\n"))
	b, _ := os.ReadFile(filepath.Join(dir, "sess.jsonl"))
	if string(b) != "good\\n" {
		t.Fatalf("content = %q", b)
	}
}

func TestMirrorCloseIdempotent(t *testing.T) {
	dir := t.TempDir()
	m, err := newTranscriptMirror(dir)
	if err != nil {
		t.Fatal(err)
	}
	m.StartFile("/g/sess.jsonl")
	if err := m.Close(); err != nil {
		t.Fatalf("first close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	// Appends after close must not panic.
	m.Append([]byte("late\\n"))
}
