package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAttachProfileGlob checks the adoption-side profile resolution: the
// spawn persisted marker wins; a missing or empty marker falls back to the
// P4-7 default sandbox runner (pi); an unknown marker yields no glob (the
// caller skips the follow instead of adopting an unparseable profile).
func TestAttachProfileGlob(t *testing.T) {
	dir := t.TempDir()

	if glob := attachProfileGlob(dir); glob == "" {
		t.Fatal("missing marker: expected pi default glob, got none")
	}

	if err := os.WriteFile(filepath.Join(dir, "profile.txt"), []byte("pi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if glob := attachProfileGlob(dir); glob == "" {
		t.Fatal("pi marker: expected a transcript glob, got none")
	}

	if err := os.WriteFile(filepath.Join(dir, "profile.txt"), []byte("  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if glob := attachProfileGlob(dir); glob == "" {
		t.Fatal("blank marker: expected pi default glob, got none")
	}

	if err := os.WriteFile(filepath.Join(dir, "profile.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if glob := attachProfileGlob(dir); glob != "" {
		t.Fatalf("unknown marker: expected no glob, got %q", glob)
	}
}
