package pipeline

// Tests for the merge-leg build gate (MAQ-20). The gate materializes the
// pushed branch in a detached throwaway worktree and compiles it with the
// REAL Go toolchain (tiny stdlib-only modules — fast, no network), because
// the acceptance test must prove a branch that redeclares an existing
// symbol cannot be squash-merged. GitHub is faked at the GhRunner seam, as
// in merge_test.go.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
)

// gateGoMod is a stdlib-only module: `go build ./...` never touches the
// network and compiles in well under a second warm.
const gateGoMod = "module maqgate\n\ngo 1.21\n"

// gateMain is main's copy of the symbol; gateDup redeclares it on the
// branch — the exact PR-#21 failure shape (duplicate const across files,
// invisible in a per-file diff read).
const gateMain = "package main\n\nconst GateSym = \"main\"\n\nfunc main() { _ = GateSym }\n"

const gateDup = "package main\n\nconst GateSym = \"branch\"\n\nvar _ = GateSym\n"

const gateClean = "package main\n\nconst ExtraSym = \"branch-only\"\n\nfunc helper() { _ = ExtraSym }\n"

// gateRedTest / gatePassingTest: the test leg's inputs — a branch whose test
// fails (deterministic red) and one whose test passes.
const gateRedTest = "package main\n\nimport \"testing\"\n\nfunc TestGateMustNotPass(t *testing.T) { t.Fatal(\"test gate rejects this branch\") }\n"

// gateNestedGoMod / gateNestedRouter / gateNestedPassingTest: a nested
// module (the ADR-0019 slice shape) — invisible to the root module's ./...
// wildcard, so it is the fixture that proves the gate addresses module roots
// explicitly (MAQ-85 review round 3).
const gateNestedGoMod = "module maqgate/router\n\ngo 1.21\n"

const gateNestedRouter = "package router\n\nconst Route = \"/\"\n"

const gateNestedRedTest = "package router\n\nimport \"testing\"\n\nfunc TestGateMustNotPass(t *testing.T) { t.Fatal(\"test gate rejects this branch\") }\n"

const gateNestedPassingTest = "package router\n\nimport \"testing\"\n\nfunc TestRoute(t *testing.T) {\n\tif Route != \"/\" {\n\t\tt.Fatal(\"unexpected route\")\n\t}\n}\n"

const gatePassingTest = "package main\n\nimport \"testing\"\n\nfunc TestGatePasses(t *testing.T) {\n\tif GateSym != \"main\" {\n\t\tt.Fatal(\"unexpected symbol\")\n\t}\n}\n"

// VG-3 fixtures: a read-only pseudo-assertion (passes go test, witnesses
// nothing), a clean content comparison, and a near-miss whose only witness is
// a length check (logged as evidence, never blocking).
const gatePseudoAssertionTest = `package main

import (
	"os"
	"testing"
)

func TestPseudoRead(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(data))
}
`

const gateCleanReadTest = `package main

import (
	"os"
	"strings"
	"testing"
)

func TestReadCompares(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "module maqgate") {
		t.Fatal("go.mod content differs")
	}
}
`

const gateNearMissReadTest = `package main

import (
	"os"
	"testing"
)

func TestReadLengthOnly(t *testing.T) {
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("go.mod is empty")
	}
}
`

// gateSub / gateSubTest: a second package used to prove deleted packages
// drop out of the test-leg selection.
const gateSub = "package sub\n\nconst SubSym = \"s\"\n"

const gateSubTest = "package sub\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) { _ = SubSym }\n"

// pushGoBase gives main a compiling Go module (after initRemoteTrio, whose
// branch was cut from the pre-module tip — the rebase in the merge flow is
// what brings go.mod onto the branch, exactly as in production).
func pushGoBase(t *testing.T, admin string) {
	t.Helper()
	gitCommitFile(t, admin, "go.mod", gateGoMod)
	gitCommitFile(t, admin, "main.go", gateMain)
	gitRun(t, admin, "push", "origin", "main")
}

// assertNoGateLeak is the acceptance leak check: no throwaway gate worktree
// survives on disk or in the repo's worktree registry — on success AND
// failure paths.
func assertNoGateLeak(t *testing.T, admin string) {
	t.Helper()
	// The suite may be RUNNING INSIDE a gate tree (every gate on a
	// pipeline-touching branch runs the package from the gate's own
	// materialized clone — see gateTree). That host tree is alive for the
	// whole run and is not a leak; a clone stamped with a LIVE foreign
	// owner pid is a concurrent run on this shared box (healer fleet,
	// daemon gate — see gateOwnerMarker), also not a leak. Everything else
	// under a gate prefix is: a tree abandoned by an earlier failed run is
	// never an ancestor of the current cwd and never carries a live owner.
	//
	// Check both the configured workspace root (private per test via
	// initRemoteTrio) and the legacy shared TempDir so a leak cannot hide
	// just because the test pinned a private root.
	roots := []string{workspaceTmpRoot(admin)}
	if tmp := os.TempDir(); filepath.Clean(tmp) != filepath.Clean(roots[0]) {
		roots = append(roots, tmp)
	}
	for _, root := range roots {
		leaks, skipped := gateLeaks(root, cwdForLeakCheck(t), mergeGateDirPrefix, gateCloneDirPrefix)
		for _, s := range skipped {
			t.Logf("gate worktree owned by a live concurrent run, not counted: %s", s)
		}
		if len(leaks) != 0 {
			t.Errorf("gate worktree(s) leaked under %s: %v", root, leaks)
		}
	}
	// A registered worktree path may legitimately carry a gate prefix in an
	// ANCESTOR: when this suite runs inside a gate clone, TMPDIR points at
	// that clone's root, so every t.TempDir() repo/worktree is under a
	// gateclone path. Only entries that are themselves gate trees (or that
	// live under an abandoned clone) are leaks; the helper draws the same
	// host/live-foreign-owner distinction as gateLeaks (see
	// gateRegisteredPathIsLeak).
	cwd := cwdForLeakCheck(t)
	out := gitRun(t, admin, "worktree", "list", "--porcelain")
	for _, line := range strings.Split(out, "\n") {
		path, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		if gateRegisteredPathIsLeak(path, cwd, mergeGateDirPrefix, gateCloneDirPrefix) {
			t.Errorf("gate worktree still registered in the repo:\n%s", out)
			break
		}
	}
}

// cwdForLeakCheck returns the test binary's working directory (the host
// tree the suite may be running inside). Split out so the hermetic

// TestGateLeaksConcurrentOwner exercises gateLeaks against a private root
// without touching the shared TempDir other suites on this box are
// globbing at the same moment.
func cwdForLeakCheck(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return cwd
}

// TestGateLeaksConcurrentOwner (MAQ-275 regression): the leak check globs
// the SHARED TempDir, and dozens of healer panes run this suite on the same
// box at the same time — a sibling run's live clone used to read as this
// run's leak (red seen while ~10 sibling PgContainer suites ran
// concurrently). gateLeaks must skip trees stamped with a live foreign
// owner, and still flag unmarked trees (legacy/abandoned) and trees whose
// owner is dead. Runs against a private root; no /tmp pollution that could
// red a concurrently-running sibling suite.
func TestGateLeaksConcurrentOwner(t *testing.T) {
	root := t.TempDir()
	cwd := cwdForLeakCheck(t)

	// A live foreign process: a long sleep whose pid we hold. The
	// duration is generously longer than this test can plausibly take —
	// a 60s child was observed to exit while a loaded box delayed the
	// test body, turning the "live neighbor" into a dead-tree leak and
	// red-ing the suite for reasons unrelated to the branch.
	neighbor := exec.Command("sleep", "600")
	if err := neighbor.Start(); err != nil {
		t.Skipf("no sleep(1) on this box: %v", err)
	}
	defer func() { _ = neighbor.Process.Kill(); _, _ = neighbor.Process.Wait() }()

	stamp := func(name, pid string) string {
		t.Helper()
		dir := filepath.Join(root, gateCloneDirPrefix+name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if pid != "" {
			if err := os.WriteFile(filepath.Join(dir, gateOwnerMarker), []byte(pid), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}

	// A pid that cannot name a live process: above Linux's PID_MAX_LIMIT
	// (1<<22). Using a just-reaped child here is racy under load — the pid
	// can be reused before gateLeaks checks it, turning a dead owner into a
	// live one and red-ing the suite for reasons unrelated to the branch.
	deadPID := strconv.Itoa(1 << 30)

	liveDir := stamp("live", strconv.Itoa(neighbor.Process.Pid))
	deadDir := stamp("dead", deadPID)
	ghostDir := stamp("ghost", "") // no marker: legacy or abandoned mid-write
	selfDir := stamp("self", strconv.Itoa(os.Getpid()))

	leaks, skipped := gateLeaks(root, cwd, gateCloneDirPrefix)
	wantLeaks := map[string]bool{deadDir: true, ghostDir: true, selfDir: true}
	if len(leaks) != len(wantLeaks) {
		t.Fatalf("leaks = %v, want exactly the dead/ghost/self trees", leaks)
	}
	for _, l := range leaks {
		if !wantLeaks[l] {
			t.Errorf("unexpected leak %q", l)
		}
	}
	if len(skipped) != 1 || skipped[0] != liveDir+fmt.Sprintf(" (live owner pid %d)", neighbor.Process.Pid) {
		t.Errorf("skipped = %v, want only the live neighbor %q", skipped, liveDir)
	}
}

// TestGateLeaks_LiveSelfCloneNotLeak (2026-12-19 regression): the owner marker
// holds the creating PROCESS's pid, but one process (the daemon) can own
// several live gates at once. Cleanup in that process used to see its own
// other gate clone as an abandoned self-owned tree and delete it, taking the
// running test binary's TMPDIR with it (every later t.TempDir() failed with
// stat on the clone root). A registered live root must be skipped; an
// unregistered self-pid root (legacy/abandoned) must still leak.
func TestGateLeaks_LiveSelfCloneNotLeak(t *testing.T) {
	root := t.TempDir()
	cwd := t.TempDir() // unrelated: never the host tree being swept

	stamp := func(name string) string {
		t.Helper()
		dir := filepath.Join(root, gateCloneDirPrefix+name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, gateOwnerMarker), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}

	live := stamp("self-live")
	markGateRootLive(live)
	t.Cleanup(func() { unmarkGateRootLive(live) })
	abandoned := stamp("self-abandoned")

	leaks, skipped := gateLeaks(root, cwd, gateCloneDirPrefix)
	if len(leaks) != 1 || leaks[0] != abandoned {
		t.Fatalf("leaks = %v, want exactly the unregistered self-owned tree %q", leaks, abandoned)
	}
	if len(skipped) != 1 || skipped[0] != live+" (live in this process)" {
		t.Errorf("skipped = %v, want only the registered live self clone %q", skipped, live)
	}
	if gateRegisteredPathIsLeak(filepath.Join(live, "tree"), cwd, gateCloneDirPrefix) {
		t.Errorf("registered live self clone %q read as a leaked worktree", live)
	}
	if !gateRegisteredPathIsLeak(filepath.Join(abandoned, "tree"), cwd, gateCloneDirPrefix) {
		t.Errorf("unregistered self-owned tree %q did not read as a leak", abandoned)
	}
}

// TestGateRegisteredPath_LiveHostCloneNotLeak (gate round 6 regression): the
// registry half of assertNoGateLeak used to flag any worktree path containing
// a gate prefix. When the suite runs inside a gate, TMPDIR is the host
// clone's root, so every t.TempDir() repo (branch refs/heads/main) lives
// under a gateclone ancestor and read as a leak. Only the gate tree itself
// (or a tree under an abandoned clone) is a leak; host ancestry and a live
// foreign clone are not.
func TestGateRegisteredPath_LiveHostCloneNotLeak(t *testing.T) {
	root := t.TempDir()
	cwd := cwdForLeakCheck(t)

	neighbor := exec.Command("sleep", "600")
	if err := neighbor.Start(); err != nil {
		t.Skipf("no sleep(1) on this box: %v", err)
	}
	defer func() { _ = neighbor.Process.Kill(); _, _ = neighbor.Process.Wait() }()

	mkdir := func(dir, pid string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if pid != "" {
			if err := os.WriteFile(filepath.Join(dir, gateOwnerMarker), []byte(pid), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}

	liveRoot := mkdir(filepath.Join(root, gateCloneDirPrefix+"live"), strconv.Itoa(neighbor.Process.Pid))
	deadRoot := mkdir(filepath.Join(root, gateCloneDirPrefix+"dead"), strconv.Itoa(1<<30))
	hostRoot := mkdir(filepath.Join(root, gateCloneDirPrefix+"host"), strconv.Itoa(os.Getpid()))
	hostTree := filepath.Join(hostRoot, "tree", "internal", "pipeline")
	plainRepo := filepath.Join(root, "TestTask", "003")

	cases := []struct {
		name string
		path string
		cwd  string
		want bool
	}{
		{"task repo under a live foreign clone", filepath.Join(liveRoot, "TestTask", "003"), cwd, false},
		{"gate tree under a live foreign clone", filepath.Join(liveRoot, "tree"), cwd, false},
		{"registrar under the host clone", filepath.Join(hostRoot, "TestTask", "003"), hostTree, false},
		{"tree under a dead clone", filepath.Join(deadRoot, "tree"), cwd, true},
		{"dead clone root itself", deadRoot, cwd, true},
		{"plain repo outside any gate clone", plainRepo, cwd, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := gateRegisteredPathIsLeak(tc.path, tc.cwd, mergeGateDirPrefix, gateCloneDirPrefix); got != tc.want {
				t.Errorf("gateRegisteredPathIsLeak(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestGateTree_InvisibleToLeakChecks (MAQ-29/30 regression): the gate used
// to materialize its tree as a worktree of the TASK repo, under a
// mergegate prefix in TempDir — so when the pipeline suite ran INSIDE that
// tree (every gate on a pipeline-touching branch), the leak checks saw the
// gate's own crime scene and went red: five consecutive gate reds while
// every manual run of the same commits passed. The gate must materialize
// from a throwaway shared clone under its own prefix — invisible to both
// checks until cleanup removes it.
func TestGateTree_InvisibleToLeakChecks(t *testing.T) {
	admin, worktree := initRemoteTrio(t, "gatetree")
	pushGoBase(t, admin)

	dir, cleanup, err := gateTree(worktree, "origin/main")
	if err != nil {
		t.Fatalf("gateTree: %v", err)
	}
	defer cleanup()

	// The materialized tree must NOT be a mergegate-prefixed path in the
	// resolved workspace root (private per test via initRemoteTrio) or the
	// legacy shared TempDir, and must NOT be registered in the task repo's
	// worktree registry — both are things the suite asserts on while running
	// inside the gate. Same roots as assertNoGateLeak, deduped: gateTree now
	// materializes under workspaceTmpRoot, so globbing only os.TempDir()
	// would silently stop observing the tree this test guards.
	roots := []string{workspaceTmpRoot(admin)}
	if tmp := os.TempDir(); filepath.Clean(tmp) != filepath.Clean(roots[0]) {
		roots = append(roots, tmp)
	}
	for _, root := range roots {
		if leftovers, _ := filepath.Glob(filepath.Join(root, mergeGateDirPrefix+"*")); len(leftovers) != 0 {
			t.Errorf("gate tree visible to the mergegate leak glob under %s: %v", root, leftovers)
		}
	}
	if out := gitRun(t, admin, "worktree", "list", "--porcelain"); strings.Contains(out, dir) {
		t.Errorf("gate tree registered in the task repo's worktree registry:\n%s", out)
	}
	// ...and it is the tree it claims to be: go.mod present, at origin/main.
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		t.Errorf("gate tree has no go.mod: %v", err)
	}
	want := gitRun(t, admin, "rev-parse", "origin/main")
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != want {
		t.Errorf("gate tree at %s, want origin/main %s", got, want)
	}

	// Cleanup removes the whole clone root — nothing left to leak.
	root := filepath.Dir(dir)
	cleanup()
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("clone root %s still exists after cleanup: %v", root, err)
	}
	assertNoGateLeak(t, admin)
}

// TestProcessMergeGH_BuildGateBlocksBrokenBranch (MAQ-20 acceptance #1, #2,
// #3, #4): a branch that redeclares an existing symbol must not reach
// `gh pr merge --squash`; the entry fails, the task routes back to the
// fixer (changes_requested — fixer round 1), and both the notification and
// the task observation carry the compiler output.
func TestProcessMergeGH_BuildGateBlocksBrokenBranch(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "buildgate")
	entry := seedReadyTask(t, pool, worktree)
	taskID := entry.TaskID

	// main gets a compiling module; the branch redeclares GateSym.
	pushGoBase(t, admin)
	gitCommitFile(t, worktree, "dup.go", gateDup)
	gitRun(t, worktree, "push", "origin", entry.Branch)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if gh.mergeCalls != 0 {
		t.Errorf("squash-merge fired %d times on a branch that does not compile", gh.mergeCalls)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Errorf("entry status = %q, want failed", got)
	}
	if status, _ := taskRow(t, pool, taskID); status != "changes_requested" {
		t.Errorf("task status = %q, want changes_requested (fixer round 1)", status)
	}
	// Not merged: the remote branch survives for the fix + re-approve.
	if out := gitRun(t, admin, "ls-remote", "--heads", "origin", entry.Branch); out == "" {
		t.Error("branch vanished from the remote — the gate must not clean up work it rejected")
	}

	// The question carries the compiler output (acceptance #2).
	texts := pipelineNotifyTextsPool(t, pool)
	if len(texts) != 1 {
		t.Fatalf("emitted %d notes, want 1: %q", len(texts), texts)
	}
	for _, want := range []string{"🆘", "build gate failed", "go build ./...", "redeclared", "Sending it back to the fixer", "attempt 1 of 3"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("note %q missing %q", texts[0], want)
		}
	}
	// The observation carries the same errors for downstream tasks.
	obs := taskContextTexts(t, pool, taskID, "merger")
	found := false
	for _, o := range obs {
		if strings.Contains(o, "Build gate failed") && strings.Contains(o, "redeclared") {
			found = true
		}
	}
	if !found {
		t.Errorf("no build-gate observation with compiler output, got %q", obs)
	}

	// The throwaway worktree is gone on the failure path too (acceptance #3).
	assertNoGateLeak(t, admin)
	// ...and the task worktree stays for the fix (only the gate's own
	// throwaway is cleaned up).
	if _, err := os.Stat(worktree); err != nil {
		t.Errorf("task worktree %s must survive a build-gate park: %v", worktree, err)
	}
}

// TestProcessMergeGH_BuildGatePassesCleanBranch: a compiling branch merges
// as before — the gate adds latency, never a dead end.
func TestProcessMergeGH_BuildGatePassesCleanBranch(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "gateok")
	entry := seedReadyTask(t, pool, worktree)
	taskID := entry.TaskID

	pushGoBase(t, admin)
	gitCommitFile(t, worktree, "extra.go", gateClean)
	gitRun(t, worktree, "push", "origin", entry.Branch)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if gh.mergeCalls != 1 {
		t.Fatalf("merge calls = %d, want 1 (clean branch must pass the gate)", gh.mergeCalls)
	}
	if status, prState := taskRow(t, pool, taskID); status != "done" || prState != "merged" {
		t.Errorf("task = %s/%s, want done/merged", status, prState)
	}
	if got := entryStatus(t, pool, entry.ID); got != "merged" {
		t.Errorf("entry status = %q, want merged", got)
	}
	assertNoGateLeak(t, admin)
}

// TestRunBuildGate_VacuousWithoutGoMod: non-Go branches pass without paying
// for a build (this is also what keeps the README-only merge_test trio
// green through the gate).
func TestRunBuildGate_VacuousWithoutGoMod(t *testing.T) {
	repo := initGateRepo(t, map[string]string{"README.md": "# no go here\n"})
	passed, _, _, err := runBuildGate(context.Background(), repo, "HEAD")
	if err != nil {
		t.Fatalf("vacuous gate: %v", err)
	}
	if !passed {
		t.Error("non-Go branch must pass vacuously")
	}
	assertNoGateLeak(t, repo)
}

// TestRunBuildGate_InfraTroubleFailsEntry: a missing toolchain is an
// infrastructure error (distinct from a compile rejection) and still cleans
// up its worktree.
func TestRunBuildGate_InfraTroubleFailsEntry(t *testing.T) {
	repo := initGateRepo(t, map[string]string{
		"go.mod":  gateGoMod,
		"main.go": gateMain,
	})
	old := buildGateCmd
	// Bare name: the production failure mode is `go` missing from PATH,
	// which surfaces as exec.ErrNotFound from the LookPath probe.
	buildGateCmd = []string{"definitely-not-go-anywhere"}
	defer func() { buildGateCmd = old }()

	_, _, _, err := runBuildGate(context.Background(), repo, "HEAD")
	if err == nil {
		t.Fatal("missing toolchain must be an infra error, not a pass")
	}
	if !errors.Is(err, exec.ErrNotFound) && !strings.Contains(err.Error(), "not on PATH") {
		t.Errorf("err = %v, want a not-found flavor", err)
	}
	assertNoGateLeak(t, repo)
}

// TestRunBuildGate_CompilesDetachedHead: the gate checks out the ref
// content, not the task worktree's dirty state — a stray uncommitted file
// in the worktree must not leak into the build.
func TestRunBuildGate_CompilesDetachedHead(t *testing.T) {
	repo := initGateRepo(t, map[string]string{
		"go.mod":  gateGoMod,
		"main.go": gateMain,
	})
	// Uncommitted garbage in the source tree — the gate builds HEAD's tree,
	// so this must be invisible to it.
	if err := os.WriteFile(filepath.Join(repo, "broken.go"), []byte(gateDup), 0644); err != nil {
		t.Fatal(err)
	}
	passed, _, _, err := runBuildGate(context.Background(), repo, "HEAD")
	if err != nil || !passed {
		t.Fatalf("gate built something other than the committed tree: passed=%v err=%v", passed, err)
	}
	assertNoGateLeak(t, repo)
}

// TestTrimLines: the payload carries the FIRST ~20 lines, with an ellipsis
// count when truncated.
func TestTrimLines(t *testing.T) {
	if got := trimLines("a\nb\n", 20); got != "a\nb" {
		t.Errorf("short input: got %q", got)
	}
	long := strings.Repeat("line\n", 30)
	got := trimLines(long, 20)
	lines := strings.Split(got, "\n")
	if len(lines) != 21 || !strings.HasPrefix(lines[20], "… (+10 more lines)") {
		t.Errorf("truncated output = %d lines, tail %q; want 20 + ellipsis", len(lines), lines[len(lines)-1])
	}
	if !strings.HasPrefix(got, "line\n") {
		t.Errorf("truncation must keep the FIRST lines, got %q", lines[0])
	}
}

// TestTrimTailLines: the test-gate payload carries the LAST ~20 lines —
// go test prints its --- FAIL blocks at the very end, after all the suites'
// log output, so keeping the head buries the failure under the ellipsis
// (2026-10-06 merge gates: 20 lines of log noise, failure unseen).
func TestTrimTailLines(t *testing.T) {
	if got := trimTailLines("a\nb\n", 20); got != "a\nb" {
		t.Errorf("short input: got %q", got)
	}
	long := strings.Repeat("noise\n", 30) + "--- FAIL: TestGateMustNotPass\nFAIL"
	got := trimTailLines(long, 3)
	lines := strings.Split(got, "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "… (-29 earlier lines)") {
		t.Errorf("truncated output = %d lines, head %q; want ellipsis + 3 lines", len(lines), lines[0])
	}
	wantTail := "--- FAIL: TestGateMustNotPass\nFAIL"
	if !strings.HasSuffix(got, wantTail) {
		t.Errorf("tail trim must keep the LAST lines; got tail %q", got[len(got)-60:])
	}
}

// ---- test leg (MAQ-21) ----

// gateRepoAtBase commits files, returns the base SHA, then commits more.
func gateRepoAtBase(t *testing.T, base, branch map[string]string) (repo, baseRef string) {
	t.Helper()
	repo = initGateRepo(t, base)
	baseRef = gitRun(t, repo, "rev-parse", "HEAD")
	paths := make([]string, 0, len(branch))
	for p := range branch {
		paths = append(paths, p)
	}
	sortStrings(paths)
	for _, p := range paths {
		gitCommitFile(t, repo, p, branch[p])
	}
	return repo, baseRef
}

// TestRunTestGate_RedTestFails: a branch whose own test fails is a
// deterministic red — passed=false with the failing test named in the output
// and the exact `go test` command returned for the payload.
func TestRunTestGate_RedTestFails(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"red_test.go": gateRedTest})

	passed, gateCmd, out, err := runTestGate(context.Background(), repo, "HEAD", base)
	if err != nil {
		t.Fatalf("red test must be deterministic, not infra: %v", err)
	}
	if passed {
		t.Fatal("a failing test passed the gate")
	}
	if got, want := gateCmd, "go test -p 1 -timeout 25m ."; got != want {
		t.Errorf("gateCmd = %q, want %q", got, want)
	}
	for _, want := range []string{"--- FAIL: TestGateMustNotPass", "test gate rejects this branch"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q missing %q", out, want)
		}
	}
	assertNoGateLeak(t, repo)
}

// TestRunTestGate_PassingTestMerges: a green test costs the run and passes.
func TestRunTestGate_PassingTestPasses(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"ok_test.go": gatePassingTest})

	passed, gateCmd, out, err := runTestGate(context.Background(), repo, "HEAD", base)
	if err != nil || !passed {
		t.Fatalf("passing test must pass: passed=%v err=%v out=%q", passed, err, out)
	}
	if got, want := gateCmd, "go test -p 1 -timeout 25m ."; got != want {
		t.Errorf("gateCmd = %q, want %q", got, want)
	}
	assertNoGateLeak(t, repo)
}

// TestRunTestGate_PackageSelection: only touched Go packages run; docs-only
// branches are vacuous; go.mod/go.sum shifts widen to the whole module; a
// package the branch DELETES drops out of the selection (testing a vanished
// directory would red-flag a legitimate removal), as does a directory kept
// alive by a non-Go file after its last .go file is deleted (`go test`
// there hard-fails "no Go files" — the round-2 false-red shape).
func TestRunTestGate_PackageSelection(t *testing.T) {
	t.Run("docs only is vacuous", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{"README.md": "# docs\n"})
		passed, gateCmd, _, err := runTestGate(context.Background(), repo, "HEAD", base)
		if err != nil || !passed {
			t.Fatalf("docs-only branch must pass vacuously: %v", err)
		}
		if gateCmd != "" {
			t.Errorf("vacuous pass must not name a command, got %q", gateCmd)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("go.mod widens to the module", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{"go.mod": gateGoMod + "\n"})
		passed, gateCmd, _, err := runTestGate(context.Background(), repo, "HEAD", base)
		if err != nil || !passed {
			t.Fatalf("go.mod-only branch must pass: %v", err)
		}
		if got, want := gateCmd, "go test -p 1 -timeout 25m ./..."; got != want {
			t.Errorf("gateCmd = %q, want the whole module", got)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("deleted package drops out", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{
				"go.mod":          gateGoMod,
				"main.go":         gateMain,
				"sub/sub.go":      gateSub,
				"sub/sub_test.go": gateSubTest,
			},
			map[string]string{"ok_test.go": gatePassingTest})
		// The branch deletes sub/ entirely; the selection must shrink to the
		// surviving package.
		gitRun(t, repo, "rm", "-q", "-r", "sub")
		gitRun(t, repo, "commit", "-q", "-m", "delete sub")

		passed, gateCmd, _, err := runTestGate(context.Background(), repo, "HEAD", base)
		if err != nil || !passed {
			t.Fatalf("deleting a package must not red-flag the branch: %v", err)
		}
		if got, want := gateCmd, "go test -p 1 -timeout 25m ."; got != want {
			t.Errorf("gateCmd = %q, want only the surviving package", got)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("directory kept alive by a non-Go file drops out", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{
				"go.mod":        gateGoMod,
				"main.go":       gateMain,
				"sub/sub.go":    gateSub,
				"sub/README.md": "# survives the deletion\n",
			},
			map[string]string{"ok_test.go": gatePassingTest})
		// The branch deletes the package's LAST .go file but the directory
		// survives on the README: os.Stat on the directory would keep ./sub
		// selected and `go test ./sub` would hard-fail [setup failed] — a
		// permanent false red on a legitimate removal. The selection must
		// shrink to the surviving package instead.
		gitRun(t, repo, "rm", "-q", "sub/sub.go")
		gitRun(t, repo, "commit", "-q", "-m", "delete last go file, keep dir")

		passed, gateCmd, _, err := runTestGate(context.Background(), repo, "HEAD", base)
		if err != nil || !passed {
			t.Fatalf("emptying a package must not red-flag the branch: %v", err)
		}
		if got, want := gateCmd, "go test -p 1 -timeout 25m ."; got != want {
			t.Errorf("gateCmd = %q, want only the surviving package", got)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("renderGateCmd caps the path wall", func(t *testing.T) {
		var pkgs []string
		for i := 0; i < 12; i++ {
			pkgs = append(pkgs, fmt.Sprintf("./p%02d", i))
		}
		got := renderGateCmd([]string{"go", "test"}, pkgs)
		if !strings.HasPrefix(got, "go test ./p00 ") || !strings.Contains(got, "… (+4 more)") {
			t.Errorf("renderGateCmd = %q, want capped list with a count", got)
		}
	})
}

// ---- per-repo gate profile (ADR-0016 R-04) ----

// captureLog redirects the standard logger for the duration of fn and
// returns everything written. Tests asserting the loud profiles need the
// actual log line, not just the pass/fail outcome.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	}()
	fn()
	return buf.String()
}

// TestRunMergeGate_GoProfileByteIdentical: an explicit `gate: "go"` registry
// entry must drive the exact same legs as the default — the broken branch is
// still rejected by the build leg (AC 1).
func TestRunMergeGate_GoProfileByteIdentical(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"dup.go": gateDup})
	t.Setenv(ReposEnv, fmt.Sprintf(`{"maquinista":{"path":%q,"gate":"go"}}`, repo))

	passed, step, gateCmd, out, err := runMergeGate(context.Background(), repo, "HEAD", base)
	if err != nil {
		t.Fatalf("go profile is an infra error, not a rejection: %v", err)
	}
	if passed {
		t.Fatal("gate: go must reject the duplicate-const branch (same legs as today)")
	}
	if step != buildGateStep {
		t.Errorf("failing step = %q, want %q", step, buildGateStep)
	}
	if !strings.HasPrefix(gateCmd, "go build") {
		t.Errorf("gate cmd = %q, want the stock build command", gateCmd)
	}
	if !strings.Contains(out, "GateSym") {
		t.Errorf("compiler output should name the redeclared symbol, got %q", out)
	}
	assertNoGateLeak(t, repo)
}

// TestRunMergeGate_NoneProfileSkipsLegs: `gate: "none"` is the explicit
// per-repo opt-out — both legs are skipped (a branch that would fail the Go
// build passes), and the skip is logged loudly (AC 2).
func TestRunMergeGate_NoneProfileSkipsLegs(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"dup.go": gateDup})
	t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, repo))

	var passed bool
	var step, gateCmd, out string
	var err error
	logs := captureLog(t, func() {
		passed, step, gateCmd, out, err = runMergeGate(context.Background(), repo, "HEAD", base)
	})
	if err != nil {
		t.Fatalf("none profile must be a skip, not infra: %v", err)
	}
	if !passed {
		t.Fatal("gate: none must skip the legs (vacuous pass)")
	}
	if step != "" || gateCmd != "" || out != "" {
		t.Errorf("skipped gate must report no failing leg, got step=%q cmd=%q out=%q", step, gateCmd, out)
	}
	for _, want := range []string{"gate profile none", ReposEnv, "build/test legs skipped"} {
		if !strings.Contains(logs, want) {
			t.Errorf("none-profile log %q missing %q", logs, want)
		}
	}
	// The gate must not even materialize a throwaway tree on a skip.
	assertNoGateLeak(t, repo)
}

// TestRunMergeGate_NoneProfileSymlinkedRegistryPath: operators routinely
// spell a registry path through a symlink (a checkout mounted on another
// volume). The gate must find that entry through the same canonicalization
// the claim uses; a miss silently runs the go legs for a repo declared
// `none`, contradicting the claim's skip observation.
func TestRunMergeGate_NoneProfileSymlinkedRegistryPath(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"dup.go": gateDup})
	link := filepath.Join(t.TempDir(), "arapuka")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, link))

	var passed bool
	var step, gateCmd, out string
	var err error
	logs := captureLog(t, func() {
		passed, step, gateCmd, out, err = runMergeGate(context.Background(), repo, "HEAD", base)
	})
	if err != nil {
		t.Fatalf("none profile through a symlinked registry path must be a skip, not infra: %v", err)
	}
	if !passed {
		t.Fatal("gate: none through a symlinked registry path must skip the legs (vacuous pass)")
	}
	if step != "" || gateCmd != "" || out != "" {
		t.Errorf("skipped gate must report no failing leg, got step=%q cmd=%q out=%q", step, gateCmd, out)
	}
	for _, want := range []string{"gate profile none", ReposEnv, "build/test legs skipped"} {
		if !strings.Contains(logs, want) {
			t.Errorf("none-profile log %q missing %q", logs, want)
		}
	}
	assertNoGateLeak(t, repo)
}

// TestRunMergeGate_UndeclaredNonGoVacuousAndLoud: an undeclared non-Go
// worktree keeps the interim vacuous pass but now logs it loudly (AC 3).
func TestRunMergeGate_UndeclaredNonGoVacuousAndLoud(t *testing.T) {
	repo := initGateRepo(t, map[string]string{"README.md": "# no go here\n"})
	t.Setenv(ReposEnv, "")

	var passed bool
	var err error
	logs := captureLog(t, func() {
		passed, _, _, _, err = runMergeGate(context.Background(), repo, "HEAD", "HEAD")
	})
	if err != nil || !passed {
		t.Fatalf("undeclared non-Go worktree must pass vacuously: passed=%v err=%v", passed, err)
	}
	for _, want := range []string{"no go.mod", "passes vacuously", ReposEnv} {
		if !strings.Contains(logs, want) {
			t.Errorf("vacuous-pass log %q missing %q", logs, want)
		}
	}
	assertNoGateLeak(t, repo)
}

// TestRunMergeGate_PseudoAssertionBlocks (ADR-0031 VG-3 AC1): a branch whose
// test reads a file and never compares the content passes build+test but must
// be blocked into a fixer round, with the matched line in the rejection
// context.
func TestRunMergeGate_PseudoAssertionBlocks(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"pseudo_test.go": gatePseudoAssertionTest})

	passed, step, gateCmd, out, err := runMergeGate(context.Background(), repo, "HEAD", base)
	if err != nil {
		t.Fatalf("pseudo-assertion hit must be a deterministic rejection, not infra: %v", err)
	}
	if passed {
		t.Fatal("read-only pseudo-assertion passed the merge gate")
	}
	if step != pseudoAssertionGateStep {
		t.Errorf("failing step = %q, want %q", step, pseudoAssertionGateStep)
	}
	if gateCmd != "pseudo-assertion scan" {
		t.Errorf("gate cmd = %q, want the pseudo-assertion scan", gateCmd)
	}
	for _, want := range []string{"pseudo_test.go:", "D3a", "os.ReadFile"} {
		if !strings.Contains(out, want) {
			t.Errorf("matched-lines output %q missing %q", out, want)
		}
	}
	assertNoGateLeak(t, repo)
}

// TestRunMergeGate_CleanReadTestPasses (VG-3 AC3): a test that compares the
// content it read is not a pseudo-assertion; the existing build/test legs and
// the new scan all stay green.
func TestRunMergeGate_CleanReadTestPasses(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"clean_test.go": gateCleanReadTest})

	passed, step, _, out, err := runMergeGate(context.Background(), repo, "HEAD", base)
	if err != nil || !passed {
		t.Fatalf("clean content-comparing test must pass: passed=%v step=%q out=%q err=%v", passed, step, out, err)
	}
	assertNoGateLeak(t, repo)
}

// TestRunMergeGate_NearMissLogsOnly (VG-3 AC2): a read whose only witness is
// a length check is not a high-confidence hit; it must log as evidence while
// the merge stays green.
func TestRunMergeGate_NearMissLogsOnly(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
		map[string]string{"nearmiss_test.go": gateNearMissReadTest})

	var passed bool
	var step, out string
	var err error
	logs := captureLog(t, func() {
		passed, step, _, out, err = runMergeGate(context.Background(), repo, "HEAD", base)
	})
	if err != nil || !passed {
		t.Fatalf("near-miss must not block: passed=%v step=%q out=%q err=%v", passed, step, out, err)
	}
	for _, want := range []string{"near-miss", "D3a-near", "nearmiss_test.go:"} {
		if !strings.Contains(logs, want) {
			t.Errorf("near-miss log %q missing %q", logs, want)
		}
	}
	assertNoGateLeak(t, repo)
}

// TestRunMergeGateTracked_RecordsEveryLegOutcome (VG-5 AC1): the tracked
// wrapper reports pass for every leg that ran and reject for the failing leg,
// and stops reporting legs after the failure (they never ran).
func TestRunMergeGateTracked_RecordsEveryLegOutcome(t *testing.T) {
	t.Run("all pass", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{"pass_test.go": gatePassingTest})
		var got []string
		passed, step, _, _, err := runMergeGateTracked(context.Background(), repo, "HEAD", base,
			func(gate, outcome string) { got = append(got, gate+"/"+outcome) })
		if err != nil || !passed {
			t.Fatalf("clean branch: passed=%v step=%q err=%v", passed, step, err)
		}
		want := []string{
			buildGateStep + "/" + telemetry.OutcomePass,
			testGateStep + "/" + telemetry.OutcomePass,
			pseudoAssertionGateStep + "/" + telemetry.OutcomePass,
			assertionRemovalGateStep + "/" + telemetry.OutcomePass,
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("events = %v, want %v", got, want)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("pseudo-assertion rejects and later legs do not run", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{"pseudo_test.go": gatePseudoAssertionTest})
		var got []string
		passed, step, _, _, err := runMergeGateTracked(context.Background(), repo, "HEAD", base,
			func(gate, outcome string) { got = append(got, gate+"/"+outcome) })
		if err != nil || passed || step != pseudoAssertionGateStep {
			t.Fatalf("pseudo branch: passed=%v step=%q err=%v", passed, step, err)
		}
		want := []string{
			buildGateStep + "/" + telemetry.OutcomePass,
			testGateStep + "/" + telemetry.OutcomePass,
			pseudoAssertionGateStep + "/" + telemetry.OutcomeReject,
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("events = %v, want %v (no legs after the failure)", got, want)
		}
		assertNoGateLeak(t, repo)
	})
}

// TestParkGateFailure_RecordsGateEvent (VG-5 AC1): the routing transition
// writes one gate_event atomically with the task re-open, carrying the gate
// name, retry outcome, commit, and attempt number.
func TestParkGateFailure_RecordsGateEvent(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gfevent1"
	const sha = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'gate event', 'ready_to_merge', '/tmp/wt-gfevent1',
		        '{"ticket_issue_id":"uuid-gfevent1"}'::jsonb, 2)
	`, taskID)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gfevent-branch', '/tmp/wt-gfevent1', 'main', $2)
	`, taskID, sha)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, pseudoAssertionGateStep,
		"pseudo-assertion scan", "foo_test.go:7: [D3a] read never compared"); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}
	var content string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'gate_event'
		ORDER BY id DESC LIMIT 1
	`, taskID).Scan(&content); err != nil {
		t.Fatalf("gate_event row: %v", err)
	}
	for _, want := range []string{
		`"gate":"` + pseudoAssertionGateStep + `"`,
		`"outcome":"` + telemetry.OutcomeRetry + `"`,
		`"sha":"` + sha + `"`,
		`"attempt":1`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("gate_event = %q, missing %q", content, want)
		}
	}
}

// ---- helpers ----

// initGateRepo builds a minimal single-branch git repo for direct
// runBuildGate tests.
func initGateRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-b", "main", ".")
	gitRun(t, repo, "config", "user.email", "gate@test.com")
	gitRun(t, repo, "config", "user.name", "Gate")
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sortStrings(paths)
	for _, p := range paths {
		gitCommitFile(t, repo, p, files[p])
	}
	return repo
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func taskContextTexts(t *testing.T, pool *pgxpool.Pool, taskID, agentID string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT content FROM task_context WHERE task_id = $1 AND agent_id = $2 ORDER BY id`,
		taskID, agentID)
	if err != nil {
		t.Fatalf("querying observations: %v", err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scanning observation: %v", err)
		}
		texts = append(texts, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("observation rows: %v", err)
	}
	return texts
}

// TestParkGateFailure_ReopenSpawnsFixer (MAQ-331 regression): the incident
// shape — a gate failure re-opened the task to changes_requested while the
// fixer leg saw nothing (the re-open wrote only an observation, never the
// request_changes verdict row fixerCandidatesSQL LATERAL-joins on), so the
// task sat unclaimed for hours until a human requeued it by hand (MAQ-275,
// MAQ-301 ×2, ~9h wall time). Now the re-open records the verdict it is,
// atomically with the transition, and the fixer pass spawns straight away —
// with the gate output (the failing step + test names, the
// merge_queue.error_msg content) as the fix prompt's work order instead of
// reviewer findings. The runaway budget is unchanged: the guarded UPDATE
// still counts failed merge_queue entries and parks at maxGateFixRounds
// (TestRunMergeDrainPass_TestGateLoopsFixerThenParks).
// TestGoModuleRoots: the gate must see the nested monorepo slices (ADR-0019)
// as modules of their own — the root module's ./... wildcard cannot.
// Directories Go's wildcard ignores (vendor, testdata, dot-prefixed) are
// skipped for the same reason, and deeper nesting is found too.
func TestGoModuleRoots(t *testing.T) {
	repo := initGateRepo(t, map[string]string{
		"go.mod":                  gateGoMod,
		"main.go":                 gateMain,
		"router/go.mod":           gateNestedGoMod,
		"router/router.go":        "package router\n",
		"router/tools/go.mod":     gateNestedGoMod,
		"router/tools/tools.go":   "package tools\n",
		"vendor/example/go.mod":   "module example\n\ngo 1.21\n",
		"testdata/fixture/go.mod": "module fixture\n\ngo 1.21\n",
		".scratch/go.mod":         "module scratch\n\ngo 1.21\n",
	})
	got, err := goModuleRoots(repo)
	if err != nil {
		t.Fatalf("goModuleRoots: %v", err)
	}
	want := []string{".", "router", "router/tools"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("goModuleRoots = %v, want %v (vendor/testdata/dot dirs skipped, nesting found)", got, want)
	}
}

// TestTouchedModules_SelectsOwningModule: each changed file belongs to the
// deepest module that contains it, and only a module's own go.mod/go.sum
// widens that module — a nested module's manifest change must not drag the
// root module's suite along, and vice versa.
func TestTouchedModules_SelectsOwningModule(t *testing.T) {
	t.Run("nested module manifest widens only itself", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": gateNestedRouter,
				"docs/README.md":   "# docs\n",
			})
		got := mustTouchedModules(t, repo, base)
		want := "router<|>./..."
		if got != want {
			t.Errorf("selection = %q, want %q", got, want)
		}
	})

	t.Run("nested package stays inside its module", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{
				"go.mod":           gateGoMod,
				"main.go":          gateMain,
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": gateNestedRouter,
			},
			map[string]string{"router/pkg/edge.go": "package pkg\n"})
		got := mustTouchedModules(t, repo, base)
		want := "router<|>./pkg"
		if got != want {
			t.Errorf("selection = %q, want %q", got, want)
		}
	})

	t.Run("root package stays inside the root module", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{
				"go.mod":           gateGoMod,
				"main.go":          gateMain,
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": gateNestedRouter,
				"sub/sub.go":       gateSub,
			},
			map[string]string{"sub/sub_test.go": gateSubTest})
		got := mustTouchedModules(t, repo, base)
		want := ".<|>./sub"
		if got != want {
			t.Errorf("selection = %q, want %q", got, want)
		}
	})

	t.Run("single-character nested module owns its files", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{
				"a/go.mod": "module maqgate/a\n\ngo 1.21\n",
				"a/a.go":   "package a\n",
			})
		got := mustTouchedModules(t, repo, base)
		want := "a<|>./..."
		if got != want {
			t.Errorf("selection = %q, want %q (raw path-length comparison must not prefer the root sentinel)", got, want)
		}
	})
}

// TestRunBuildGate_CompilesNestedModule (MAQ-85 review round 3, the blocking
// finding): a nested module's code must be COMPILED by the gate. Before the
// module-aware legs, `go build ./...` from the root skipped ./router
// entirely, so a branch that introduced a nested slice merged with code that
// does not build. The failure must name the module — the payload tells the
// fixer where to look — and a clean nested module must still go green.
func TestRunBuildGate_CompilesNestedModule(t *testing.T) {
	t.Run("broken nested module fails the gate", func(t *testing.T) {
		repo, _ := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": "package router\n\nvar Broken = undefinedSymbol\n",
			})
		passed, gateCmd, output, err := runBuildGate(context.Background(), repo, "HEAD")
		if err != nil {
			t.Fatalf("compile failure must be deterministic, not infra: %v", err)
		}
		if passed {
			t.Fatal("gate passed a nested module that does not compile")
		}
		if want := "cd ./router && go build ./..."; gateCmd != want {
			t.Errorf("gateCmd = %q, want %q", gateCmd, want)
		}
		if !strings.Contains(output, "in ./router:") || !strings.Contains(output, "undefinedSymbol") {
			t.Errorf("output = %q, want the nested module's compiler error", output)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("clean nested module passes", func(t *testing.T) {
		repo, _ := gateRepoAtBase(t,
			map[string]string{"go.mod": gateGoMod, "main.go": gateMain},
			map[string]string{
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": gateNestedRouter,
			})
		passed, _, _, err := runBuildGate(context.Background(), repo, "HEAD")
		if err != nil || !passed {
			t.Fatalf("clean nested module must pass: passed=%v err=%v", passed, err)
		}
		assertNoGateLeak(t, repo)
	})
}

// TestRunTestGate_NestedModule (MAQ-85 review round 3): a red test inside a
// nested module must be caught too — the review asked for end-to-end proof
// (nested package + fixture), not just the build leg. The gate runs the
// nested module from its own root, so the payload must name that directory;
// a green nested suite must stay green.
func TestRunTestGate_NestedModule(t *testing.T) {
	t.Run("red test in nested module fails the gate", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{
				"go.mod":           gateGoMod,
				"main.go":          gateMain,
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": gateNestedRouter,
			},
			map[string]string{"router/router_test.go": gateNestedRedTest})
		passed, gateCmd, output, err := runTestGate(context.Background(), repo, "HEAD", base)
		if err != nil {
			t.Fatalf("red test must be deterministic, not infra: %v", err)
		}
		if passed {
			t.Fatal("gate passed a red test in a nested module")
		}
		if want := "cd ./router && go test -p 1 -timeout 25m ."; gateCmd != want {
			t.Errorf("gateCmd = %q, want %q", gateCmd, want)
		}
		if !strings.Contains(output, "test gate rejects this branch") {
			t.Errorf("output = %q, want the failing test's message", output)
		}
		assertNoGateLeak(t, repo)
	})

	t.Run("green nested suite passes", func(t *testing.T) {
		repo, base := gateRepoAtBase(t,
			map[string]string{
				"go.mod":           gateGoMod,
				"main.go":          gateMain,
				"router/go.mod":    gateNestedGoMod,
				"router/router.go": gateNestedRouter,
			},
			map[string]string{"router/router_test.go": gateNestedPassingTest})
		passed, gateCmd, _, err := runTestGate(context.Background(), repo, "HEAD", base)
		if err != nil || !passed {
			t.Fatalf("green nested suite must pass: passed=%v err=%v", passed, err)
		}
		if want := "cd ./router && go test -p 1 -timeout 25m ."; gateCmd != want {
			t.Errorf("gateCmd = %q, want %q", gateCmd, want)
		}
		assertNoGateLeak(t, repo)
	})
}

// mustTouchedModules renders touchedModules as "<mod><|><pkg,pkg>;..." so a
// selection is described in one comparable string.
func mustTouchedModules(t *testing.T, repo, base string) string {
	t.Helper()
	mods, err := goModuleRoots(repo)
	if err != nil {
		t.Fatalf("goModuleRoots: %v", err)
	}
	sels, err := touchedModules(repo, mods, base)
	if err != nil {
		t.Fatalf("touchedModules: %v", err)
	}
	parts := make([]string, 0, len(sels))
	for _, sel := range sels {
		parts = append(parts, sel.Mod+"<|>"+strings.Join(sel.Pkgs, ","))
	}
	return strings.Join(parts, ";")
}

func TestParkGateFailure_ReopenSpawnsFixer(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gf1"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'gate fail me', 'ready_to_merge', '/tmp/wt-gf1',
		        '{"ticket_issue_id":"uuid-gf1"}'::jsonb, 2)
	`, taskID)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gf-branch', '/tmp/wt-gf1', 'main', '')
	`, taskID)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	// Round 1's consumed fix episode: the gate episode must key to the
	// CURRENT review round (2), not collide with it.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'fixer-gf1', 'fix', 'round 1')
	`, taskID)

	gateOut := "=== RUN   TestGateMustNotPass\n--- FAIL: TestGateMustNotPass (0.00s)\nFAIL\n"
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, testGateStep,
		"go test -p 1 -timeout 25m .", gateOut); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}

	if got := taskCol(t, pool, taskID, "status"); got != "changes_requested" {
		t.Fatalf("PASS-check: task = %q, want changes_requested (routed back to the fixer)", got)
	}
	var verdict string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'verdict'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&verdict); err != nil {
		t.Fatalf("verdict row: %v", err)
	}
	if !strings.HasPrefix(verdict, "VERDICT: request_changes") {
		t.Fatalf("PASS-check: gate verdict = %q, want the request_changes verdict the fixer leg keys on", verdict)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Errorf("entry = %q, want failed", got)
	}

	// THE fix: the fixer pass now sees the re-opened task — exactly one
	// spawn, episode keyed to the current review round, and the fix prompt
	// carries the gate output (the work order) instead of reviewer findings.
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 1 || sp.spawns[0].AgentID != "fixer-gf1" || sp.spawns[0].Role != "fixer" {
		t.Fatalf("PASS-check: spawns = %+v, want exactly one gate-episode fixer", sp.spawns)
	}
	var prompt string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id = 'fixer-gf1' AND external_msg_id = 'fix:gf1:2'
	`).Scan(&prompt); err != nil {
		t.Fatalf("fix prompt row: %v", err)
	}
	if !strings.Contains(prompt, "Test gate failed on branch gf-branch") ||
		!strings.Contains(prompt, "--- FAIL: TestGateMustNotPass") {
		t.Fatalf("PASS-check: fix prompt missing the gate work order: %q", prompt)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='gf1' AND kind='fix' AND content='round 2'`); n != 1 {
		t.Fatalf("PASS-check: gate fix rows = %d, want exactly 'round 2' (no collision with round 1's episode)", n)
	}

	// Idempotent: the episode is consumed once — a second pass no-ops.
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass 2: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("PASS-check: second pass spawned %d extra fixers", len(sp.spawns)-1)
	}
	t.Log("PASS TestParkGateFailure_ReopenSpawnsFixer")
}

// TestProofGateReject_NeverLeavesReadyToMergeLimbo pins MAQ-532: a sandbox
// worker round closing without a named PROOF line must end in a state the
// pipeline can act on — never the silent limbo of a failed merge entry on a
// task still sitting ready_to_merge. Even when the current review round
// already carries a consumed fix episode marker (which used to block
// fixerCandidatesSQL), the reject releases it and the fixer pass mints a
// round deterministically, with the card derived out of Ready to Merge and
// an operator-visible notification.
func TestProofGateReject_NeverLeavesReadyToMergeLimbo(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gfp1"
	// The MAQ-515 shape: ready_to_merge with done_at already stamped by the
	// worker completion.
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds, done_at)
		VALUES ($1, 'proof gate limbo', 'ready_to_merge', '/tmp/wt-gfp1',
		        '{"ticket_issue_id":"uuid-gfp1"}'::jsonb, 2, NOW())
	`, taskID)
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, started_at, last_seen)
		VALUES ('worker-gfp1', 'sess', 'w', 'implementor', $1, 'dead', 'vm', NOW(), NOW())
	`, taskID)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'worker-gfp1', 'result', 'implemented feature without a proof line')
	`, taskID)
	// A consumed fix marker for the CURRENT round (the force-approve shape):
	// the re-open must release it or fixerCandidatesSQL skips the task forever.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'fixer-gfp1', 'fix', 'round 2')
	`, taskID)
	// The consumed episode's baseline must go with the marker: otherwise a
	// re-armed fixer keeps the old pre-push tip and looks advanced without
	// pushing anything.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'pipeline', 'fix_base', 'round 2 deadbeef deadbeef')
	`, taskID)
	// The completed fixer's prompt row survives its episode (processed inbox
	// rows are not deleted). Its round-scoped key would swallow the fresh
	// fixer's prompt unless the spawn path repoints it.
	execOK(t, pool, `
		INSERT INTO agent_inbox (agent_id, from_kind, from_id, origin_channel, external_msg_id, content, status, processed_at)
		VALUES ('worker-gfp1', 'system', 'pipeline', 'task', 'fix:gfp1:2',
		        '{"type":"fix","prompt":"stale consumed prompt"}'::jsonb, 'processed', NOW())
	`, taskID)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gfp1-branch', '/tmp/wt-gfp1', 'main', '')
	`, taskID)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}

	out := "proof contract: implementor round carries no named PROOF line (one of: go-test, host-gate, docs-check)"
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, proofContractGateStep,
		proofContractGateCmd, out); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}

	// Deterministic post-state: entry terminal, task moved out of
	// ready_to_merge, and the derived card lane no longer says Ready to Merge.
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Errorf("entry = %q, want failed", got)
	}
	status := taskCol(t, pool, taskID, "status")
	if status != "changes_requested" {
		t.Fatalf("task = %q, want changes_requested (fixer round), never ready_to_merge limbo", status)
	}
	if col, ok := DerivedStateFor(status, true, ""); !ok || col != ColChangesRequested {
		t.Errorf("derived card = %v (ok=%v), want Changes Requested", col, ok)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'fix' AND content = 'round 2'`, taskID); n != 0 {
		t.Errorf("consumed fix marker still present (%d) — fixerCandidatesSQL would skip the round", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'fix_base' AND content LIKE 'round 2 %'`, taskID); n != 0 {
		t.Errorf("consumed fix baseline still present (%d) — the fresh episode would inherit the old tip", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'verdict' AND content LIKE 'VERDICT: request_changes%'`, taskID); n != 1 {
		t.Errorf("gate request_changes verdict rows = %d, want 1", n)
	}
	texts := pipelineNotifyTextsPool(t, pool)
	if len(texts) == 0 || !strings.Contains(texts[len(texts)-1], "proof-contract gate failed") ||
		!strings.Contains(texts[len(texts)-1], "Sending it back to the fixer") {
		t.Fatalf("notifications = %q, want operator-visible proof-gate reject routing to fixer", texts)
	}

	// The pipeline can act: the fixer pass claims the re-opened round and
	// carries the gate output as its work order.
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 1 || sp.spawns[0].Role != "fixer" || sp.spawns[0].TaskID != taskID {
		t.Fatalf("fixer spawns = %+v, want exactly one fixer for %s", sp.spawns, taskID)
	}
	var prompt string
	var promptAgent, promptStatus string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'prompt', agent_id, status FROM agent_inbox
		WHERE external_msg_id = 'fix:gfp1:2'
	`).Scan(&prompt, &promptAgent, &promptStatus); err != nil {
		t.Fatalf("fix prompt row: %v", err)
	}
	if promptAgent != sp.spawns[0].AgentID || promptStatus != "pending" {
		t.Errorf("fix prompt row = agent %s status %s, want new fixer %s pending (stale key must be repointed)",
			promptAgent, promptStatus, sp.spawns[0].AgentID)
	}
	if !strings.Contains(prompt, "Proof contract gate failed on branch gfp1-branch") ||
		!strings.Contains(prompt, "no named PROOF line") {
		t.Errorf("fix prompt missing proof-gate work order: %q", prompt)
	}
}

// TestProofGateReject_ParksTaskStillReadyToMergeLimbo pins the explicit-park
// half of MAQ-532: when the guarded routing UPDATE misses (a race moved the
// task off ready_to_merge) but the task is STILL ready_to_merge by the time
// the merge entry is terminal, the post-state guard parks it needs-human
// instead of leaving the card silently sitting in Ready to Merge.
func TestProofGateReject_ParksTaskStillReadyToMergeLimbo(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gfp2"
	// Started outside ready_to_merge so the routing UPDATE misses. A trigger
	// on the gate observation reproduces the race: the task lands back in
	// ready_to_merge before the transaction commits.
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'proof gate limbo race', 'review', '/tmp/wt-gfp2',
		        '{"ticket_issue_id":"uuid-gfp2"}'::jsonb, 2)
	`, taskID)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gfp2-branch', '/tmp/wt-gfp2', 'main', '')
	`, taskID)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	execOK(t, pool, `
		CREATE OR REPLACE FUNCTION test_limbo_race() RETURNS trigger AS $$
		BEGIN
		  -- One-shot race: only fire while the task is still in the seeded
		  -- review state. The gate observation inside the tx flips it to
		  -- ready_to_merge; the limbo guard's own observation then sees a
		  -- pending_approval task and must not re-arm the race.
		  IF NEW.kind = 'observation' AND NEW.agent_id = 'merger'
		     AND EXISTS (SELECT 1 FROM tasks WHERE id = NEW.task_id AND status = 'review') THEN
		    UPDATE tasks SET status = 'ready_to_merge' WHERE id = NEW.task_id;
		  END IF;
		  RETURN NEW;
		END;
		$$ LANGUAGE plpgsql
	`)
	execOK(t, pool, `DROP TRIGGER IF EXISTS test_limbo_race ON task_context`)
	execOK(t, pool, `
		CREATE TRIGGER test_limbo_race AFTER INSERT ON task_context
		FOR EACH ROW EXECUTE FUNCTION test_limbo_race()
	`)
	defer func() {
		execOK(t, pool, `DROP TRIGGER IF EXISTS test_limbo_race ON task_context`)
		execOK(t, pool, `DROP FUNCTION IF EXISTS test_limbo_race()`)
	}()

	out := "proof contract: implementor round carries no named PROOF line (one of: go-test, host-gate, docs-check)"
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, proofContractGateStep,
		proofContractGateCmd, out); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}

	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Errorf("entry = %q, want failed", got)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
		t.Fatalf("task = %q, want pending_approval (explicit park, never ready_to_merge limbo)", got)
	}
	if col, ok := DerivedStateFor("pending_approval", true, ""); !ok || col != ColNeedsHuman {
		t.Errorf("derived card = %v (ok=%v), want Needs Human", col, ok)
	}
	texts := pipelineNotifyTextsPool(t, pool)
	if len(texts) == 0 || !strings.Contains(texts[len(texts)-1], "proof-contract gate failed") ||
		!strings.Contains(texts[len(texts)-1], "Parked for you after") {
		t.Fatalf("notifications = %q, want operator-visible explicit park", texts)
	}
}

// TestParkGateFailure_BudgetIsPerCommit (MAQ-353): the gate round cap is spent
// against the commit the entry was pinned to, so a fix pushed after a failed
// gate is judged on its own record. Counting the task's whole history parked
// branches whose break was already fixed two commits ago, and made re-approving
// a no-op against an already-spent counter.
func TestParkGateFailure_BudgetIsPerCommit(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gfsha1"
	const oldCommit = "aaaabbbbccccddddeeeeffff0000111122223333"
	const newCommit = "9999888877776666555544443333222211110000"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'per-commit budget', 'ready_to_merge', '/tmp/wt-gfsha1',
		        '{"ticket_issue_id":"uuid-gfsha1"}'::jsonb, 2)
	`, taskID)
	// Three spent failures against the PREVIOUS commit.
	for i := 0; i < 3; i++ {
		insertFailedEntry(t, pool, taskID, "/tmp/wt-gfsha1", oldCommit, time.Hour)
	}
	// The entry currently at the gate is pinned to the NEW commit.
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gfsha1-branch', '/tmp/wt-gfsha1', 'main', $2)
	`, taskID, newCommit)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}

	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, testGateStep,
		"go test ./...", "--- FAIL: TestPerCommitGate\n"); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "changes_requested" {
		t.Fatalf("status = %q, want changes_requested: the previous commit's failures must not park the new tree", got)
	}
}

// TestParkGateFailure_ParksOnSameCommitHistory (MAQ-353): the runaway guard
// still bites — three failures against THIS commit park the task.
func TestParkGateFailure_ParksOnSameCommitHistory(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gfsha2"
	const sameCommit = "5555444433332222111100009999888877776666"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'same-commit budget', 'ready_to_merge', '/tmp/wt-gfsha2',
		        '{"ticket_issue_id":"uuid-gfsha2"}'::jsonb, 2)
	`, taskID)
	for i := 0; i < 2; i++ {
		insertFailedEntry(t, pool, taskID, "/tmp/wt-gfsha2", sameCommit, time.Hour)
	}
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gfsha2-branch', '/tmp/wt-gfsha2', 'main', $2)
	`, taskID, sameCommit)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}

	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, testGateStep,
		"go test ./...", "--- FAIL: TestSameCommitGate\n"); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
		t.Fatalf("status = %q, want pending_approval: three failures on one commit is a real break", got)
	}
}

// TestGateTree_BuildsTheRemoteTipNotTheLocalBranch (MAQ-348 regression): a
// push can move the remote branch without moving the host's refs/heads
// (fixer/agent-worktree pushes, guest write-back). gateTree used to pass
// origin/<branch> into a clone whose origin IS the host, so the clone
// resolved the host's LOCAL branch tip and gated the stale tree. The gate
// must materialize the SHA the caller's origin/<branch> names.
func TestGateTree_BuildsTheRemoteTipNotTheLocalBranch(t *testing.T) {
	admin, worktree := initRemoteTrio(t, "gatetip")
	branch := "t-gatetip/feature"

	// A guest pushes a fix to the remote; the host fetches but its local
	// branch ref stays at the old tip (the shape MAQ-297 hit).
	guest := t.TempDir()
	gitRun(t, guest, "clone", mustRemoteURL(t, admin), ".")
	gitRun(t, guest, "config", "user.email", "g@t")
	gitRun(t, guest, "config", "user.name", "Guest")
	gitRun(t, guest, "checkout", branch)
	gitCommitFile(t, guest, "fix.txt", "remote fix\n")
	gitRun(t, guest, "push", "origin", branch)
	gitRun(t, admin, "fetch", "origin")

	localTip := gitRun(t, admin, "rev-parse", "refs/heads/"+branch)
	remoteTip := gitRun(t, admin, "rev-parse", "origin/"+branch)
	if localTip == remoteTip {
		t.Fatalf("fixture is not exercising the bug: local and remote tips are both %s", localTip)
	}

	dir, cleanup, err := gateTree(worktree, "origin/"+branch)
	if err != nil {
		t.Fatalf("gateTree: %v", err)
	}
	defer cleanup()

	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != remoteTip {
		t.Errorf("gate tree built %s (local branch %s), want the remote tip %s", got, localTip, remoteTip)
	}
	if _, err := os.Stat(filepath.Join(dir, "fix.txt")); err != nil {
		t.Errorf("gate tree is missing the remote fix: %v", err)
	}
}

// mustRemoteURL returns the origin URL of admin (the bare repo path).
func mustRemoteURL(t *testing.T, admin string) string {
	t.Helper()
	return gitRun(t, admin, "remote", "get-url", "origin")
}

func TestFailureDigestNamesTheFailingTest(t *testing.T) {
	out := strings.Join([]string{
		"2026/12/13 14:13:47 pipeline: dispatch: posted pickup marker on PR #99",
		"=== RUN   TestProcessMergeGH",
		"    mergegate_test.go:318: want status ready_to_merge, got pending_approval",
		"--- FAIL: TestProcessMergeGH (1.20s)",
		"2026/12/13 14:14:04 pipeline: pr-link uuid-uncertain: linear api error",
		"2026/12/13 14:14:15 pipeline: dispatch: nudge: fixer fixer-v3 on v3",
		"FAIL",
		"FAIL\tgithub.com/maquinista-labs/maquinista/internal/pipeline\t374.798s",
	}, "\n")
	got := trimGateFailure(out, 20)
	if !strings.Contains(got, "--- FAIL: TestProcessMergeGH") {
		t.Fatalf("digest lost the failing test: %q", got)
	}
	if !strings.Contains(got, "mergegate_test.go:318") {
		// The assertion sits ABOVE the --- FAIL header; the header alone
		// names the test but not the reason.
		t.Fatalf("digest lost the assertion above the header: %q", got)
	}
	if strings.Contains(got, "fixer-v3") {
		t.Fatalf("digest kept log noise from tests that ran after the failure: %q", got)
	}
}

func TestTrimGateFailureFallsBackToTail(t *testing.T) {
	out := "compile: cannot use x\nbuild failed\n"
	if got, want := trimGateFailure(out, 20), "compile: cannot use x\nbuild failed"; got != want {
		t.Fatalf("trimGateFailure fallback = %q, want %q", got, want)
	}
}

func TestSignalKilledErrDistinguishesSignals(t *testing.T) {
	// A gate subprocess killed by a signal (OOM sweep, SIGKILL) exits
	// non-zero exactly like a red suite; only the wait status tells them
	// apart, and the difference decides whether the BRANCH is charged a
	// gate-fix round or the queue entry just fails as infrastructure.
	var exitErr *exec.ExitError
	if err := exec.Command("sh", "-c", "kill -KILL $$").Run(); !errors.As(err, &exitErr) {
		t.Fatalf("SIGKILL run: want *exec.ExitError, got %v", err)
	}
	if !signalKilledErr(exitErr) {
		t.Fatalf("SIGKILL run not classified as signal-killed")
	}
	if err := exec.Command("sh", "-c", "exit 3").Run(); !errors.As(err, &exitErr) {
		t.Fatalf("exit 3 run: want *exec.ExitError, got %v", err)
	}
	if signalKilledErr(exitErr) {
		t.Fatalf("plain exit 3 classified as signal-killed")
	}
}

// TestParkGateFailure_TelemetryFailureDoesNotAbortTransition (VG-5): the gate
// event is instrumentation, not a load-bearing write. A telemetry insert
// failure after the transition commits must be logged and swallowed, never
// roll back the task re-open or the queue failure.
func TestParkGateFailure_TelemetryFailureDoesNotAbortTransition(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "gfeventfail"
	const sha = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'gate event failure', 'ready_to_merge', '/tmp/wt-gfeventfail',
		        '{"ticket_issue_id":"uuid-gfeventfail"}'::jsonb, 2)
	`, taskID)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'gfeventfail-branch', '/tmp/wt-gfeventfail', 'main', $2)
	`, taskID, sha)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	execOK(t, pool, `
		CREATE OR REPLACE FUNCTION reject_gate_event() RETURNS trigger AS $$
		BEGIN
			IF NEW.kind = 'gate_event' THEN
				RAISE EXCEPTION 'gate telemetry unavailable';
			END IF;
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql
	`)
	execOK(t, pool, `DROP TRIGGER IF EXISTS reject_gate_event ON task_context`)
	execOK(t, pool, `
		CREATE TRIGGER reject_gate_event BEFORE INSERT ON task_context
		FOR EACH ROW EXECUTE FUNCTION reject_gate_event()
	`)
	defer func() {
		execOK(t, pool, `DROP TRIGGER IF EXISTS reject_gate_event ON task_context`)
		execOK(t, pool, `DROP FUNCTION IF EXISTS reject_gate_event()`)
	}()

	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, pseudoAssertionGateStep,
		"pseudo-assertion scan", "foo_test.go:7: [D3a] read never compared"); err != nil {
		t.Fatalf("telemetry failure aborted the transition: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "changes_requested" {
		t.Fatalf("status = %q, want changes_requested (transition must survive telemetry failure)", got)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Fatalf("entry = %q, want failed", got)
	}
	var events int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context WHERE task_id = $1 AND kind = 'gate_event'
	`, taskID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("gate_event rows = %d, want 0 (the trigger rejected them)", events)
	}
}
