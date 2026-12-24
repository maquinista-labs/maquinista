package verification

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %s: %v", args, dir, string(out), err)
	}
	return strings.TrimSpace(string(out))
}

func seedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	gitRun(t, dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "tracked.txt")
	gitRun(t, dir, "commit", "-q", "-m", "base")
	return dir
}

func TestEvaluateDone_CleanAndUntrackedIgnored(t *testing.T) {
	dir := seedRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "scratch.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := EvaluateDone(dir, time.Time{}, "")
	if v.Verdict != DoneClean || len(v.DirtyFiles) != 0 {
		t.Fatalf("verdict=%q dirty=%v, want clean", v.Verdict, v.DirtyFiles)
	}
}

func TestEvaluateDone_TrackedDirtyWouldRefuse(t *testing.T) {
	dir := seedRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v := EvaluateDone(dir, time.Time{}, "")
	if v.Verdict != DoneWouldRefuse {
		t.Fatalf("verdict=%q, want %s", v.Verdict, DoneWouldRefuse)
	}
	if len(v.DirtyFiles) != 1 || v.DirtyFiles[0] != "tracked.txt" {
		t.Fatalf("dirty files=%v, want [tracked.txt]", v.DirtyFiles)
	}
}

func TestEvaluateDone_CommitAfterEpisodeBypasses(t *testing.T) {
	dir := seedRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("committed but worktree dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "tracked.txt")
	gitRun(t, dir, "commit", "-q", "-m", "episode work")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("dirty after commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitAt := HEADCommitTime(dir)
	episode := commitAt.Add(-time.Minute)
	v := EvaluateDone(dir, episode, "")
	if v.Verdict != DoneBypassed || v.Bypass != BypassCommitAfterEpisode {
		t.Fatalf("verdict=%q bypass=%q, want bypassed/%s", v.Verdict, v.Bypass, BypassCommitAfterEpisode)
	}
}

func TestEvaluateDone_PRHeadMatchBypasses(t *testing.T) {
	dir := seedRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head := WorktreeHead(dir)
	v := EvaluateDone(dir, time.Time{}, head)
	if v.Verdict != DoneBypassed || v.Bypass != BypassPRHeadMatch {
		t.Fatalf("verdict=%q bypass=%q, want bypassed/%s", v.Verdict, v.Bypass, BypassPRHeadMatch)
	}
}

func TestEvaluateDone_NonGitPathRecordsErrorWithoutRefusal(t *testing.T) {
	v := EvaluateDone(t.TempDir(), time.Time{}, "")
	if v.Verdict != DoneClean || v.Err == "" {
		t.Fatalf("verdict=%q err=%q, want clean with error", v.Verdict, v.Err)
	}
}
