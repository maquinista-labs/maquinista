package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMaquinistaDir_EnvOverride(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("MAQUINISTA_DIR", tmp)
	if got := maquinistaDir(); got != tmp {
		t.Fatalf("maquinistaDir() = %q; want env override %q", got, tmp)
	}
}

func TestMaquinistaDir_EnvOverrideTilde(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	t.Setenv("MAQUINISTA_DIR", "~/.maquinista-e2e-test")
	want := filepath.Join(home, ".maquinista-e2e-test")
	got := maquinistaDir()
	if got != want {
		t.Fatalf("maquinistaDir() = %q; want %q", got, want)
	}
	_ = os.RemoveAll(want)
}

func TestMaquinistaDir_DefaultHome(t *testing.T) {
	t.Setenv("MAQUINISTA_DIR", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	want := filepath.Join(home, ".maquinista")
	if got := maquinistaDir(); got != want {
		t.Fatalf("maquinistaDir() = %q; want default %q", got, want)
	}
}
