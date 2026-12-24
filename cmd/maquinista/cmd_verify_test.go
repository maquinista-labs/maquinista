package main

import "testing"

func TestParseShadowRow_JSON(t *testing.T) {
	row := parseShadowRow(`{"verdict":"would_refuse","worktree":"/w","bypass":"","dirty_files":["a.go","b.go"]}`)
	if row.Verdict != "would_refuse" || row.Worktree != "/w" {
		t.Fatalf("row = %+v, want would_refuse at /w", row)
	}
	if len(row.DirtyFiles) != 2 || row.DirtyFiles[0] != "a.go" || row.DirtyFiles[1] != "b.go" {
		t.Fatalf("dirty files = %v, want [a.go b.go]", row.DirtyFiles)
	}
}

func TestParseShadowRow_Shell(t *testing.T) {
	row := parseShadowRow(`verdict=would_refuse bypass= dirty_files=[a.go;b.go;]`)
	if row.Verdict != "would_refuse" {
		t.Fatalf("verdict = %q, want would_refuse", row.Verdict)
	}
	if len(row.DirtyFiles) != 2 || row.DirtyFiles[0] != "a.go" || row.DirtyFiles[1] != "b.go" {
		t.Fatalf("dirty files = %v, want [a.go b.go]", row.DirtyFiles)
	}
}

func TestParseShadowRow_CleanShell(t *testing.T) {
	row := parseShadowRow(`verdict=clean bypass= dirty_files=[]`)
	if row.Verdict != "clean" || len(row.DirtyFiles) != 0 {
		t.Fatalf("row = %+v, want clean with no dirty files", row)
	}
}
