package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeRuntimeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, p := range []string{
		"Makefile",
		filepath.Join("cmd", "maquinista"),
		filepath.Join("internal", "db", "migrations"),
	} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestResolveRepoDirHonorsEnv(t *testing.T) {
	dir := fakeRuntimeRepo(t)
	t.Setenv(EnvRepoDir, dir)
	got, err := ResolveRepoDir()
	if err != nil {
		t.Fatal(err)
	}
	if got != dir {
		t.Errorf("ResolveRepoDir() = %q, want %q", got, dir)
	}
}

func TestRequestDeployWritesUniqueRequestForRuntimeRepo(t *testing.T) {
	runtimeDir := fakeRuntimeRepo(t)
	reqDir := t.TempDir()
	t.Setenv(EnvRepoDir, runtimeDir)
	t.Setenv(EnvRequestDir, reqDir)

	p1, ok, err := RequestDeploy(runtimeDir, "abcdef123456")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected a request for the runtime repo")
	}
	p2, ok, err := RequestDeploy(runtimeDir, "abcdef123456")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || p1 == p2 {
		t.Fatalf("requests should be unique, got %q and %q (ok=%v)", p1, p2, ok)
	}
	paths, err := PendingRequests(reqDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 2 {
		t.Fatalf("PendingRequests() = %v, want 2", paths)
	}
	for _, p := range paths {
		if !strings.HasSuffix(p, RequestSuffix) {
			t.Errorf("request %q lacks %s suffix", p, RequestSuffix)
		}
		if _, err := os.Stat(p); err != nil {
			t.Errorf("request %q missing: %v", p, err)
		}
	}
}

func TestRequestDeployIgnoresForeignRepo(t *testing.T) {
	runtimeDir := fakeRuntimeRepo(t)
	foreignDir := fakeRuntimeRepo(t)
	reqDir := t.TempDir()
	t.Setenv(EnvRepoDir, runtimeDir)
	t.Setenv(EnvRequestDir, reqDir)

	if _, ok, err := RequestDeploy(foreignDir, "deadbeef"); err != nil {
		t.Fatal(err)
	} else if ok {
		t.Fatal("a merge in a foreign repo must not request a maquinista deploy")
	}
	paths, err := PendingRequests(reqDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 0 {
		t.Fatalf("PendingRequests() = %v, want empty", paths)
	}
}

func TestPendingRequestsMissingDir(t *testing.T) {
	got, err := PendingRequests(filepath.Join(t.TempDir(), "missing"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("PendingRequests() = %v, want empty", got)
	}
}

func TestParseGoVersionM(t *testing.T) {
	out := `binary: /box/maquinista
	path	github.com/maquinista-labs/maquinista/cmd/maquinista
	mod	github.com/maquinista-labs/maquinista	(devel)
	build	-buildmode=exe
	build	-compiler=gc
	build	vcs=git
	build	vcs.revision=8f3a2c1d4e5f60718293a4b5c6d7e8f901234567
	build	vcs.modified=false
`
	if got := parseGoVersionM(out); got != "8f3a2c1d4e5f60718293a4b5c6d7e8f901234567" {
		t.Fatalf("parseGoVersionM() = %q", got)
	}
	if got := parseGoVersionM("no build info here\n"); got != "" {
		t.Fatalf("parseGoVersionM(no info) = %q, want empty", got)
	}
}
