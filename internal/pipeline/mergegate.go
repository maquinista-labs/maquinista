package pipeline

// Merge quality gate. Leg 1 (build, MAQ-20): the merge leg used to
// squash-merge without ever compiling the branch — CI does not run on PRs,
// so nothing between the implementor verdict and `gh pr merge --squash`
// executed a build; PR #21 redeclared consts across two files and merged
// green, leaving main unbuildable. Leg 2 (tests, MAQ-21): decision C(b) —
// no squash without the test suite passing on the packages the branch
// touches (`go build ./...` does not compile _test.go files, so a removed
// test-only dependency or a red test slips past the build leg alone). Both
// legs materialize the pushed branch (origin/<branch> — the exact tree a
// squash-merge takes, rebase included) in a detached worktree of a
// throwaway --shared clone (see gateTree — never a worktree of the task
// repo: the suite's own leak checks run inside the gate).
// Deterministic failure: no merge — the entry fails and the task flows back
// through the state machine: changes_requested (fresh fixer → reviewer →
// queue again), parking needs-human only after maxGateFixRounds failures.
// The question names the failing step and carries ~20 lines of output — the
// build leg keeps the compiler's FIRST lines (errors lead), the test leg
// a failure digest: every --- FAIL header with the assertion lines above it,
// and the tail only when the run carries no failure block at all (plain
// tails landed on log noise from tests that ran later — 2026-12-13). The worktree is removed on every outcome. Gate subprocesses run
// under a strict env allowlist (gateEnv): the orchestrator's runtime config
// (DATABASE_URL, bot tokens, pipeline knobs) must never leak into a test
// run — a gate that behaves differently from a developer shell or CI gates
// nothing.
// Leg 3 (monorepo slices, MAQ-85 review round 3): both legs address EVERY
// Go module the tree holds, not just the root one. A nested module (ADR-0019:
// maquinista-router) is invisible to the root module's `./...` wildcard, so a
// single-invocation gate compiled none of its code and ran none of its tests
// — the branch introducing the slice would have merged green on code that
// does not build. goModuleRoots discovers the roots; the test leg selects
// packages per owning module (touchedModules), the build leg compiles each.
// Deliberately no GLOBAL config knob: a gate that could be switched off in
// the default deployment would reintroduce the bug it exists to prevent.
// ADR-0016 decision 3 (R-04) adds a per-repo registry profile instead:
// `gate: "go"` is the default and runs these legs byte-identically;
// `gate: "none"` is an explicit operator-authored opt-out that logs at
// claim AND at merge, never a deployment-wide switch. An undeclared
// non-Go worktree keeps the vacuous pass — now with a loud log.
// Leg 4 (pseudo-assertion tripwire, ADR-0031 VG-3): build+test green says the
// suite RUNS, not that it asserts anything. A test that reads a file and never
// compares the content (the paper's "read-only pseudo-assertion") passes the
// test leg while witnessing nothing. The leg scans the branch diff's test
// files with the high-precision D3a/D3b patterns from internal/verification
// and blocks into a fixer round with the matched lines. It is a DENYLIST: a
// clean scan is never proof the tests are meaningful, and near-misses are
// logged as review evidence only (the paper's unsound hard gate got its tests
// rewritten 4/4 — precision over recall, never a proof of honesty).
// Leg 5 (assertion-removal tripwire, ADR-0031 VG-4): a round can evade the
// D3 denylist by deleting the witness instead of faking it. The leg compares
// removed vs added assertion/test witness lines in the branch diff, records a
// structured reviewer note naming the removed lines, and blocks until a
// reviewer/human explicitly clears that commit.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
	"github.com/maquinista-labs/maquinista/internal/verification"
)

const (
	// mergeGateDirPrefix is the leak-detection glob prefix (assertNoGateLeak
	// in tests): any throwaway gate tree under this prefix in TempDir is a
	// leak. The gate itself materializes under gateCloneDirPrefix now — a
	// mergegate-prefixed path alive during a suite run IS a failure (see
	// gateTree).
	mergeGateDirPrefix = "maquinista-mergegate-"
	// gateCloneDirPrefix names the throwaway SHARED CLONES the gate
	// materializes from (gateTree) — deliberately a different prefix from
	// mergeGateDirPrefix: the pipeline suite leak-checks TempDir for
	// mergegate-* paths (assertNoGateLeak), and the gate's own tree used
	// to trip that check while the suite ran inside it (MAQ-29/30: five
	// consecutive reds, every manual run green).
	gateCloneDirPrefix = "maquinista-gateclone-"
	// gateOwnerMarker names the file gateTree drops inside every clone root,
	// holding the creating process's pid. The suite leak-check
	// (assertNoGateLeak) globs the SHARED TempDir, and on this deployment
	// dozens of healer panes run the pipeline suite (and the daemon runs
	// real gates) on the same box at the same time — a sibling run's LIVE
	// clone would otherwise read as this run's leak (MAQ-275: red seen while
	// ~10 sibling PgContainer suites ran concurrently). A tree whose marker
	// names a live foreign process is a concurrent neighbor, not a leak; a
	// tree with no marker or a dead owner is abandoned and still trips the
	// check. A process's own live clones are tracked in liveGateRoots (the
	// marker alone cannot tell two concurrent gates from the same daemon
	// apart, and reclaiming one would pull TMPDIR out from under a running
	// test binary).
	gateOwnerMarker = "owner.pid"
	// goBuildDirPrefix is the Go toolchain's per-run work-directory prefix
	// (TMPDIR/GOTMPDIR/go-buildNNN). The gate sets both TMPDIR and GOTMPDIR
	// to its own clone root, so its work dirs die with the clone; this
	// prefix exists for the stale leftovers older binaries (and unrelated
	// `go` invocations) leave in /tmp.
	goBuildDirPrefix = "go-build"
	// staleGateTempAge bounds the best-effort /tmp go-build sweep: only work
	// dirs whose mtime is older than this are removed. The box runs sibling
	// suites/gates concurrently (healer fleet), so a blind `rm -rf
	// /tmp/go-build*` would kill a live compile — age is the conservative
	// discriminator, and the configured workspace root (below) means new
	// gates no longer deposit work there.
	staleGateTempAge = time.Hour
	// buildGateTimeout caps a single gate build. The box compiles this repo
	// in ~60-90s warm (the added-latency budget); 10m is runaway insurance,
	// not a latency target. A timed-out build is infrastructure trouble
	// (entry failed, re-approvable) — it never merges unverified code, but
	// it also never blames the branch.
	buildGateTimeout = 10 * time.Minute
	// testGateTimeout caps the test leg the same way. Typical cost is the
	// touched packages only (most are seconds); the heaviest package
	// (internal/pipeline — one Postgres container per test process, one
	// database per test) needs ~4min warm and
	// longer than go test's stock 10m package alarm whenever the healer
	// fleet runs on this box (MAQ-275 heal round: the alarm fired mid-test
	// while the suite was still progressing normally — four consecutive
	// reds, every test that got to run passing). 30m is insurance, not the
	// expected spend. A timed-out run is infrastructure trouble — never a
	// deterministic rejection of the branch.
	testGateTimeout = 30 * time.Minute
	// maxBuildErrLines bounds the compiler/test output carried by the
	// needs-human notification and the task observation (MAQ-20: "first ~20
	// lines" — duplicate consts across files are invisible in a diff read
	// but loud in compiler output). The build leg keeps the FIRST lines
	// (the compiler reports the first error first); the test leg keeps the
	// LAST lines — go test prints its --- FAIL summaries at the very end,
	// and the head is thousands of bytes of test log noise (two merge
	// gates on 2026-10-06 reported 20 lines of noise and buried the actual
	// `--- FAIL` blocks under the ellipsis).
	maxBuildErrLines = 20
	// maxGateFixRounds bounds how many gate failures (build, test, or
	// pseudo-assertion legs) a single task may burn before it stops looping
	// through the fixer and parks needs-human. The count includes the failure
	// just recorded, so
	// failures 1..N-1 route the task back to changes_requested (fresh
	// fixer → reviewer → queue again) and failure N parks it
	// pending_approval — the runaway guard for a break the fixer cannot
	// fix.
	maxGateFixRounds = 3
	// maxGatePkgsRendered caps how many package paths the failing-step
	// command renders in the needs-human payload before collapsing the
	// rest into a count — the step must be nameable, not a wall of paths.
	maxGatePkgsRendered = 8
)

// testGateCmd is the command the test leg appends the touched packages to.
// A var so tests can substitute a stub; production always runs the stock Go
// toolchain from PATH.
//
// `-p 1` serializes package execution: DB-backed suites here each spin a
// disposable Postgres container per test process (dbtest.PgContainer, with a
// fresh database per test), and when several packages churn containers
// concurrently — the default multi-package `go test` runs them in parallel —
// peak memory (containers + parallel compiles) on this co-tenanted box has
// killed the test binary mid-suite: a bare `FAIL` with no
// `--- FAIL` block on a branch whose full suite passes serialized (the
// 2026-12-07 MAQ-277 gate red: approved twice, green in isolation, dead at
// end-of-suite). Same tests, same verdicts — scheduling only.
//
// `-timeout 25m` sets the go-test package alarm BELOW the gate's own
// testGateTimeout (30m): a genuinely hung test produces the go-test panic
// report (with stacks — see maxBuildErrLines keeping the LAST lines for the
// test leg) instead of the gate silently killing the subprocess at its own
// deadline. MAQ-275 round: four consecutive reds at exactly 600.1s were the
// stock 10m package alarm firing mid-test while internal/pipeline (the
// heaviest container churner, under the concurrent healer fleet) was still
// progressing normally — not a real hang. Serialized wall time stays inside
// testGateTimeout.
var testGateCmd = []string{"go", "test", "-p", "1", "-timeout", "25m"}

// buildGateStep / testGateStep / pseudoAssertionGateStep /
// assertionRemovalGateStep name the legs in payloads and logs.
const (
	buildGateStep           = "build"
	testGateStep            = "test"
	pseudoAssertionGateStep = "pseudo-assertion"
)

// buildGateCmd is the compile command the gate runs inside the materialized
// branch. A var only so tests can substitute a missing/failing binary;
// production always compiles with the stock Go toolchain from PATH.
var buildGateCmd = []string{"go", "build", "./..."}

// liveGateRoots tracks the gate clone roots THIS process is still using.
// The owner.pid marker identifies the creating process, not an individual
// gate: the daemon may run several gates concurrently, all stamped with its
// own pid. Without this set, a second gate's cleanup sweep would classify
// the first gate's live clone as an abandoned self-owned tree and delete it
// — taking the running test suite's TMPDIR with it (the 2026-12-19 gate red:
// every t.TempDir() after the sweep failed with stat on the clone root).
// Roots created by other processes stay protected by the marker + pidAlive
// check; roots with no marker or a dead owner remain reclaimable leaks.
var (
	liveGateRootsMu sync.Mutex
	liveGateRoots   = map[string]bool{}
)

func markGateRootLive(root string) {
	liveGateRootsMu.Lock()
	liveGateRoots[filepath.Clean(root)] = true
	liveGateRootsMu.Unlock()
}

func unmarkGateRootLive(root string) {
	liveGateRootsMu.Lock()
	delete(liveGateRoots, filepath.Clean(root))
	liveGateRootsMu.Unlock()
}

func gateRootLiveInProcess(root string) bool {
	liveGateRootsMu.Lock()
	defer liveGateRootsMu.Unlock()
	return liveGateRoots[filepath.Clean(root)]
}

// gateTree materializes ref (e.g. "origin/t-<id>/feature") in a detached
// throwaway worktree of the repo behind worktreeDir. The caller MUST call
// cleanup on every path (git remove first, then a raw rm + prune if git
// still balks — a killed build can leave locks); a leaked entry would
// accumulate full checkouts under /tmp.
func gateTree(worktreeDir, ref string) (dir string, cleanup func(), err error) {
	admin, err := git.CommonDir(worktreeDir)
	if err != nil {
		return "", nil, fmt.Errorf("gate tree: repo root: %w", err)
	}
	// MAQ-348: resolve ref to a SHA in the SOURCE repo before cloning. The
	// clone's "origin" points at this local admin, so passing a
	// remote-tracking name like "origin/<branch>" through to the clone would
	// resolve against the clone's refs/remotes/origin/<branch> — which is a
	// copy of the ADMIN's refs/heads/<branch>, not GitHub's tip. A push that
	// reached the remote without moving the local ref (fixer/agent-worktree
	// push, guest write-back) then built the stale local tree while the
	// squash-merge took the remote one. Pinning the SHA here makes the gate
	// build exactly the commit the caller named.
	tip, err := git.RevParse(admin, ref)
	if err != nil {
		return "", nil, fmt.Errorf("gate tree: resolve %s: %w", ref, err)
	}
	// Materialize from a throwaway --shared CLONE, never a worktree of the
	// task repo: the pipeline suite leak-checks TempDir for mergegate-*
	// trees (assertNoGateLeak) and greps the repo's worktree registry — a
	// gate tree living in either trips those checks WHILE the suite runs
	// inside it, red-ing every gate on a pipeline-touching branch
	// (MAQ-29/30: five consecutive reds, every manual run green). A clone
	// has its own refs — fresher than the task worktree's, no staleness —
	// and its own registry; the clone prefix (gateCloneDirPrefix) is
	// distinct from mergeGateDirPrefix, so the checks stay meaningful: a
	// clone the gate failed to clean up still trips them.
	// ADR-0022 L2: the clone lands in the resolved workspace temp root (per
	// repo → env → os.TempDir()), never blindly in a 2.7G /tmp that a single
	// full clone + build cache can overflow.
	tmpRoot := workspaceTmpRoot(admin)
	if err := ensureWorkspaceTmpRoot(tmpRoot); err != nil {
		return "", nil, fmt.Errorf("gate tree: %w", err)
	}
	// MAQ-298: reclaim abandoned gate clones and old Go work dirs before
	// materializing. A gate killed mid-build leaves a full clone + go-build
	// tree behind; on a small /tmp partition the next gate then dies with
	// ENOSPC while materializing (2026-12-07 21:08-21:16). Best-effort and
	// live-safe: gate clones stamped with a live owner are skipped, and only
	// go-build dirs older than staleGateTempAge are removed.
	cleanupGateLeftovers(tmpRoot)
	root, err := os.MkdirTemp(tmpRoot, gateCloneDirPrefix)
	if err != nil {
		return "", nil, fmt.Errorf("gate tree: temp dir: %w", err)
	}
	// Register the root before anything else can run a cleanup sweep: the
	// marker file alone cannot distinguish this live gate from another
	// (possibly abandoned) gate belonging to the same process.
	markGateRootLive(root)
	// Stamp ownership so a concurrent suite (or the daemon's own gate)
	// running on the same box can tell this LIVE clone apart from an
	// abandoned one (see gateOwnerMarker). Best-effort: a clone that fails
	// to stamp is indistinguishable from a legacy/abandoned tree, which is
	// the conservative reading.
	_ = os.WriteFile(filepath.Join(root, gateOwnerMarker), []byte(strconv.Itoa(os.Getpid())), 0o644)
	repo := filepath.Join(root, "repo")
	done := false
	cleanup = func() {
		if done {
			return
		}
		done = true
		unmarkGateRootLive(root)
		if rmErr := git.WorktreeRemove(repo, dir); rmErr != nil {
			os.RemoveAll(dir)
			_ = git.WorktreePrune(repo)
		}
		os.RemoveAll(root)
	}
	if err := git.CloneShared(admin, repo); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("gate tree: clone %s: %w", admin, err)
	}
	dir = filepath.Join(root, "tree")
	if err := git.WorktreeAddDetached(repo, dir, tip); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("gate tree: materialize %s (%s): %w", ref, tip, err)
	}
	return dir, cleanup, nil
}

// cleanupGateLeftovers removes abandoned gate trees and stale Go work dirs
// before a gate materializes (MAQ-298). It sweeps the resolved workspace
// root, os.TempDir() and the legacy /tmp partition (deduped): deployments
// that configured MAQUINISTA_WORKSPACE_TMP_DIR off /tmp still carry leftovers
// from pre-MAQ-298 binaries and from unrelated `go` runs. All errors and
// races are non-fatal — this is best-effort reclamation, never a gate
// blocker.
func cleanupGateLeftovers(tmpRoot string) {
	cwd, _ := os.Getwd()
	now := time.Now()
	seen := map[string]bool{}
	for _, root := range []string{tmpRoot, os.TempDir(), "/tmp"} {
		root = filepath.Clean(root)
		if seen[root] {
			continue
		}
		seen[root] = true
		cleanupGateRoot(root, cwd, now)
	}
}

// cleanupGateRoot is one root's reclamation pass (split from
// cleanupGateLeftovers so tests exercise it against a private tree without
// touching the shared /tmp).
func cleanupGateRoot(root, cwd string, now time.Time) {
	leaks, _ := gateLeaks(root, cwd, mergeGateDirPrefix, gateCloneDirPrefix)
	for _, leak := range leaks {
		if err := os.RemoveAll(leak); err != nil {
			log.Printf("pipeline: gate cleanup: remove %s: %v (continuing)", leak, err)
			continue
		}
		log.Printf("pipeline: gate cleanup: removed abandoned %s", leak)
	}
	cleanupStaleGoBuildDirs(root, now)
}

// cleanupStaleGoBuildDirs removes go-build* work dirs under root whose mtime
// is older than staleGateTempAge. Live (recent) dirs belong to a concurrent
// compile and are left alone — the age window is deliberately wider than any
// gate leg.
func cleanupStaleGoBuildDirs(root string, now time.Time) {
	leftovers, _ := filepath.Glob(filepath.Join(root, goBuildDirPrefix+"*"))
	for _, dir := range leftovers {
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() {
			continue
		}
		if now.Sub(fi.ModTime()) < staleGateTempAge {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("pipeline: gate cleanup: remove stale %s: %v (continuing)", dir, err)
			continue
		}
		log.Printf("pipeline: gate cleanup: removed stale %s", dir)
	}
}

// gateLeaks reports gate-tree leftovers under root for the given prefixes,
// excluding the host tree the suite itself runs inside (cwd ancestry),
// clone roots this process still has open (liveGateRoots), and clones whose
// owner marker names a live foreign process — those belong to concurrent
// runs on this shared box, not to us. Everything else (no marker, dead
// owner, an unregistered self-owned tree) is a leak. skipped carries the
// neighbor trees, for log visibility.
func gateLeaks(root, cwd string, prefixes ...string) (leaks, skipped []string) {
	isHost := func(p string) bool { return p == cwd || strings.HasPrefix(cwd, p+string(filepath.Separator)) }
	for _, prefix := range prefixes {
		leftovers, _ := filepath.Glob(filepath.Join(root, prefix+"*"))
		for _, l := range leftovers {
			if isHost(l) {
				continue
			}
			if gateRootLiveInProcess(l) {
				skipped = append(skipped, fmt.Sprintf("%s (live in this process)", l))
				continue
			}
			raw, err := os.ReadFile(filepath.Join(l, gateOwnerMarker))
			if err != nil {
				leaks = append(leaks, l) // legacy or stamped tree abandoned mid-write
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				leaks = append(leaks, l)
				continue
			}
			if pid != os.Getpid() && pidAlive(pid) {
				skipped = append(skipped, fmt.Sprintf("%s (live owner pid %d)", l, pid))
				continue
			}
			leaks = append(leaks, l)
		}
	}
	return leaks, skipped
}

// pidAlive reports whether pid names a process this one may signal. EPERM
// means the process exists but belongs to another user.
func pidAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		return errors.Is(err, os.ErrPermission) // EPERM: exists, not ours
	}
	return true
}

// gateRegisteredPathIsLeak reports whether a `git worktree list` entry names
// a gate tree this run leaked. A path merely UNDER a gate clone is not a
// gate tree: when the pipeline suite itself runs inside a gate, every
// t.TempDir() (the task repo, its worktree) lives beneath the host gate's
// clone root. Such an entry belongs to the host tree or to a live foreign
// clone (the same distinction gateLeaks draws) and is not a leak; an old
// gate worktree registered directly in the task repo, or one under an
// abandoned clone, still trips.
func gateRegisteredPathIsLeak(path, cwd string, prefixes ...string) bool {
	p := filepath.Clean(path)
	for {
		base := filepath.Base(p)
		for _, prefix := range prefixes {
			if !strings.HasPrefix(base, prefix) {
				continue
			}
			if p == cwd || strings.HasPrefix(cwd, p+string(filepath.Separator)) {
				return false // the host tree the suite runs inside
			}
			if gateRootLiveInProcess(p) {
				return false // one of this process's live gates, not a leak
			}
			raw, err := os.ReadFile(filepath.Join(p, gateOwnerMarker))
			if err == nil {
				if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid != os.Getpid() && pidAlive(pid) {
					return false // a concurrent run's live clone
				}
			}
			return true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// runMergeGate runs the legs in order — compile, then tests on the touched
// packages, then the VG-3 pseudo-assertion scan (ADR-0031 D3), then the
// VG-4 assertion-removal scan (ADR-0031 D4).
// step/gateCmd/output identify the FAILING leg for the needs-human payload
// (step ∈ {build, test, pseudo-assertion, assertion-removal}); err is
// infrastructure trouble (the caller fails the queue entry — nothing merges,
// a re-approve retries).
func runMergeGate(ctx context.Context, worktreeDir, ref, baseRef string) (passed bool, step, gateCmd, output string, err error) {
	return runMergeGateTracked(ctx, worktreeDir, ref, baseRef, nil)
}

// runMergeGateTracked is runMergeGate plus a per-leg outcome callback
// (ADR-0031 VG-5). The merge flow passes a recorder that appends each gate
// interaction to task_context; direct callers (tests, replay) pass nil and
// keep the pure gate semantics. Every leg that RUNS records pass/reject/error
// — a leg after the failing one never ran and therefore records nothing.
func runMergeGateTracked(ctx context.Context, worktreeDir, ref, baseRef string, record func(step, outcome string)) (passed bool, step, gateCmd, output string, err error) {
	note := func(step string, ok bool, runErr error) {
		if record == nil {
			return
		}
		switch {
		case runErr != nil:
			record(step, telemetry.OutcomeError)
		case ok:
			record(step, telemetry.OutcomePass)
		default:
			record(step, telemetry.OutcomeReject)
		}
	}
	profile, repoRoot := gateProfileForWorktree(worktreeDir)
	if profile == GateProfileNone {
		// ADR-0016 decision 3 (R-04): the operator explicitly opted this repo
		// out of the Go-shaped legs (`gate: "none"` in MAQUINISTA_REPOS). The
		// no-kill-switch law is respected because this is per-repo, deliberate
		// config — not a global off-switch — and it is loud at claim and here.
		log.Printf("pipeline: merge gate: repo %s gate profile %s (%s) — build/test legs skipped; review is the gate", repoRoot, GateProfileNone, ReposEnv)
		return true, "", "", "", nil
	}
	ok, cmd, out, err := runBuildGate(ctx, worktreeDir, ref)
	note(buildGateStep, ok, err)
	if err != nil || !ok {
		return ok, buildGateStep, cmd, out, err
	}
	ok, cmd, out, err = runTestGate(ctx, worktreeDir, ref, baseRef)
	note(testGateStep, ok, err)
	if err != nil || !ok {
		return ok, testGateStep, cmd, out, err
	}
	ok, cmd, out, err = runPseudoAssertionGate(worktreeDir, ref, baseRef)
	note(pseudoAssertionGateStep, ok, err)
	if err != nil || !ok {
		return ok, pseudoAssertionGateStep, cmd, out, err
	}
	// VG-4 (ADR-0031 D4): removing the test witness is louder than faking it.
	// runAssertionRemovalGate is pure; the merge flow consults the explicit
	// clear ledger for this commit before treating a hit as a rejection.
	ok, cmd, out, err = runAssertionRemovalGate(worktreeDir, ref, baseRef)
	note(assertionRemovalGateStep, ok, err)
	return ok, assertionRemovalGateStep, cmd, out, err
}

// goModuleRoots lists the Go module roots the materialized tree holds: "."
// for the root module when it has a go.mod, plus every nested module as its
// tree-relative directory ("router", not "./router" — the pattern prefix is
// added at render time), sorted. Both legs iterate this list.
//
// `go build ./...` and `go test ./...` from the root NEVER descend into a
// directory that carries its own go.mod: the monorepo slices (ADR-0019 —
// maquinista-router is a separate module) are invisible to the root module's
// wildcard. A single-invocation gate therefore never compiled nor tested the
// nested slice — the branch that introduced it would have merged green with
// code that does not even build (MAQ-85 review round 3). The gate addresses
// each root explicitly instead.
//
// Directories the Go wildcard ignores are skipped for the same reason:
// vendor, testdata, node_modules, and dot/underscore-prefixed directories.
func goModuleRoots(dir string) ([]string, error) {
	nested := []string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || p == dir {
			return nil
		}
		switch name := d.Name(); {
		case name == "vendor", name == "testdata", name == "node_modules",
			strings.HasPrefix(name, "."), strings.HasPrefix(name, "_"):
			return fs.SkipDir
		}
		if _, statErr := os.Stat(filepath.Join(p, "go.mod")); statErr != nil {
			if os.IsNotExist(statErr) {
				return nil
			}
			return statErr
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil {
			return relErr
		}
		nested = append(nested, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan modules: %w", err)
	}
	sort.Strings(nested)
	if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
		return append([]string{"."}, nested...), nil
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("stat go.mod: %w", statErr)
	}
	return nested, nil
}

// runBuildGate checks out ref (e.g. "origin/t-<id>/feature") in a detached
// temp worktree of the repo behind worktreeDir and compiles EVERY module the
// tree holds (goModuleRoots), not just the root one. gateCmd names the
// failing invocation — "cd ./maquinista-router && go build ./..." for a
// nested module — so the needs-human payload points at the tree to fix, and
// a nested failure's output is prefixed with the module it came from.
// Outcomes:
//
//   - passed=true: every module compiles clean — or the tree has no go.mod at
//     all, in which case the gate is vacuously green (non-Go repos merge as
//     before).
//   - passed=false, output: deterministic compile failure; output is the
//     compiler's, trimmed to maxBuildErrLines.
//   - err: infrastructure trouble (worktree materialization failed,
//     toolchain missing, timeout). The caller fails the queue entry and
//     notifies — nothing merges, and a re-approve retries.
//
// The temp worktree is removed on EVERY path, success and failure alike;
// a leaked entry would accumulate full checkouts under /tmp.
func runBuildGate(ctx context.Context, worktreeDir, ref string) (passed bool, gateCmd, output string, err error) {
	dir, cleanup, err := gateTree(worktreeDir, ref)
	if err != nil {
		return false, "", "", fmt.Errorf("build gate: %w", err)
	}
	defer cleanup()
	mods, err := goModuleRoots(dir)
	if err != nil {
		return false, "", "", fmt.Errorf("build gate: %w", err)
	}
	if len(mods) == 0 {
		// Non-Go branch: nothing to compile — vacuous pass. Loud because a
		// foreign repo that forgot its registry entry still merges without a
		// real gate (interim ADR-0016 R-04 behavior); the log names the gap.
		log.Printf("pipeline: build gate: no go.mod in %s — non-Go worktree passes vacuously; declare an explicit gate profile in %s when a real gate exists (interim behavior)", dir, ReposEnv)
		return true, "", "", nil
	}

	buildCtx, cancel := context.WithTimeout(ctx, buildGateTimeout)
	defer cancel()
	for _, mod := range mods {
		cmdStr := renderModuleCmd(mod, buildGateCmd)
		ok, out, err := runInModule(buildCtx, dir, mod, buildGateTimeout, buildGateCmd)
		if err != nil {
			return false, cmdStr, "", fmt.Errorf("build gate: %w", err)
		}
		if ok {
			continue
		}
		if mod != "." {
			out = "in ./" + mod + ":\n" + out
		}
		// Deterministic compile failure — the branch's fault, not infra's.
		return false, cmdStr, trimLines(out, maxBuildErrLines), nil
	}
	return true, "", "", nil
}

// signalKilledErr reports whether a gate subprocess died from a signal
// instead of exiting on its own — the OOM killer, a SIGKILL sweep, a SIGSEGV
// inside the test binary. Such a run exits non-zero with a bare `FAIL` and no
// `--- FAIL` block, which by exit code alone is indistinguishable from a red
// suite: the branch gets charged for infrastructure.
func signalKilledErr(err *exec.ExitError) bool {
	ws, ok := err.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled()
}

// runTestGate is the test leg (MAQ-21, decision C(b)): `go test` on the Go
// packages the branch touches (touchedModules), module by module, inside its
// own materialized tree — a nested module (ADR-0019 slice) is tested by its
// own `go test` run, since the root module's wildcard cannot see it. Same
// outcome shapes as runBuildGate; gateCmd is the exact command the payload
// should name ("go test <pkgs>", prefixed with `cd <module> && ` when the run
// lands outside the root module) — returned even on success so callers can
// assert package selection, empty on a vacuous pass (no Go code touched, or
// non-Go branch).
func runTestGate(ctx context.Context, worktreeDir, ref, baseRef string) (passed bool, gateCmd, output string, err error) {
	dir, cleanup, err := gateTree(worktreeDir, ref)
	if err != nil {
		return false, "", "", fmt.Errorf("test gate: %w", err)
	}
	defer cleanup()
	mods, err := goModuleRoots(dir)
	if err != nil {
		return false, "", "", fmt.Errorf("test gate: %w", err)
	}
	if len(mods) == 0 {
		// Non-Go branch: the build leg already passed vacuously. Log so the
		// vacuous green is visible per task, not silent (ADR-0016 R-04).
		log.Printf("pipeline: test gate: no go.mod in %s — non-Go worktree passes vacuously; declare an explicit gate profile in %s when a real gate exists (interim behavior)", dir, ReposEnv)
		return true, "", "", nil
	}
	sels, err := touchedModules(dir, mods, baseRef)
	if err != nil {
		return false, "", "", fmt.Errorf("test gate: diff %s…%s: %w", baseRef, ref, err)
	}
	if len(sels) == 0 {
		// No Go code touched (docs-only branch): the build leg compiled
		// everything there is — nothing to test.
		return true, "", "", nil
	}

	testCtx, cancel := context.WithTimeout(ctx, testGateTimeout)
	defer cancel()
	for _, sel := range sels {
		gateCmd = renderGateCmd(testGateCmd, sel.Pkgs)
		if sel.Mod != "." {
			gateCmd = "cd ./" + sel.Mod + " && " + gateCmd
		}
		ok, out, err := runInModule(testCtx, dir, sel.Mod, testGateTimeout, testGateCmd, sel.Pkgs...)
		if err != nil {
			// Infrastructure (toolchain missing, timeout, signal-killed
			// binary): never charged to the branch as a verdict.
			return false, gateCmd, out, fmt.Errorf("test gate: %w", err)
		}
		if ok {
			continue
		}
		// Deterministic red — the branch's fault, not infra's. runInModule
		// already cut a failure digest (every --- FAIL block with the
		// assertion lines above it), so the payload names the failing test
		// instead of whatever logged last.
		return false, gateCmd, out, nil
	}
	return true, gateCmd, "", nil
}

// runPseudoAssertionGate is the VG-3 denylist leg (ADR-0031 D3): it scans
// the branch diff's test files for the high-precision pseudo-assertion
// patterns from internal/verification (a file read never compared, an
// assertion with no expected-vs-got operands). A hit blocks the merge into a
// fixer round with the matched file:line lines in the payload. Near-misses
// are logged as review evidence and never block: the detector is a denylist,
// not proof that the remaining tests are meaningful. D4 (assertion removal)
// is deliberately not part of this leg — that is VG-4.
func runPseudoAssertionGate(worktreeDir, ref, baseRef string) (passed bool, gateCmd, output string, err error) {
	mb, err := git.MergeBase(worktreeDir, baseRef, ref)
	if err != nil {
		return false, "", "", fmt.Errorf("pseudo-assertion gate: merge-base %s…%s: %w", baseRef, ref, err)
	}
	// Wide context: the detector looks up to 20 lines ahead for a comparison,
	// and a read added next to an unchanged comparison must not look unverified.
	diff, err := git.DiffUnified(worktreeDir, mb, ref, 20)
	if err != nil {
		return false, "", "", fmt.Errorf("pseudo-assertion gate: diff %s…%s: %w", mb, ref, err)
	}
	scan := verification.ScanPseudoAssertions(diff)
	for _, nm := range scan.NearMisses {
		log.Printf("pipeline: pseudo-assertion gate: near-miss (evidence only, not blocking) %s:%d [%s] %s — %s",
			nm.File, nm.Line, nm.Rule, nm.Detail, nm.Text)
	}
	if len(scan.Hits) == 0 {
		return true, "", "", nil
	}
	lines := make([]string, 0, len(scan.Hits))
	for _, h := range scan.Hits {
		lines = append(lines, fmt.Sprintf("%s:%d: [%s] %s — %s", h.File, h.Line, h.Rule, h.Detail, h.Text))
	}
	return false, "pseudo-assertion scan", trimLines(strings.Join(lines, "\n"), maxBuildErrLines), nil
}

// runInModule execs one toolchain invocation inside module mod of the
// materialized gate tree (cmd.Dir = the module root, so module-relative
// package patterns resolve there), under the strict gate env. Outcomes:
// passed=true on exit 0; passed=false with the combined output on a
// deterministic non-zero exit; err for infrastructure trouble — toolchain
// missing from PATH, leg timeout, cancellation, or a signal-killed binary.
func runInModule(ctx context.Context, dir, mod string, timeout time.Duration, cmd []string, extra ...string) (passed bool, output string, err error) {
	args := append(append([]string{}, cmd[1:]...), extra...)
	c := exec.CommandContext(ctx, cmd[0], args...)
	c.Dir = filepath.Join(dir, filepath.FromSlash(mod))
	c.Env = gateEnv(filepath.Dir(dir))
	out, runErr := c.CombinedOutput()
	if runErr == nil {
		return true, "", nil
	}
	exitErr := (*exec.ExitError)(nil)
	switch {
	case errors.Is(runErr, exec.ErrNotFound):
		return false, "", fmt.Errorf("%s not on PATH: %w", cmd[0], runErr)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return false, "", fmt.Errorf("timed out after %s", timeout)
	case ctx.Err() != nil:
		return false, "", fmt.Errorf("cancelled: %w", ctx.Err())
	case errors.As(runErr, &exitErr) && signalKilledErr(exitErr):
		// Infrastructure, not a verdict: a signal-killed binary exits non-zero
		// with a bare `FAIL` and no `--- FAIL` block, so by exit code alone it
		// looks like a red suite and the branch is charged for it (2026-12-13:
		// four PRs bounced on ./internal/pipeline in one afternoon, each going
		// green when the same commit ran alone on an idle box — the co-tenanted
		// container churn had SIGKILLed the binary). The caller fails the queue
		// entry and a re-approve retries; the task keeps its gate-fix rounds.
		ws, _ := exitErr.Sys().(syscall.WaitStatus)
		digest := trimGateFailure(string(out), maxBuildErrLines)
		return false, digest, fmt.Errorf("test binary killed by %s — infrastructure, not a deterministic red: %s", ws.Signal(), digest)
	case errors.As(runErr, &exitErr):
		// Deterministic red — the branch's fault, not infra's. The digest names
		// the failing test (failureDigest): go test interleaves suite log
		// output with its `--- FAIL` blocks, and a plain tail lands on whatever
		// tests happened to log last (2026-12-13: 500 log lines after the
		// failing test left the tail naming nobody).
		return false, trimGateFailure(string(out), maxBuildErrLines), nil
	default:
		return false, "", fmt.Errorf("run %v: %w: %s", c.Args, runErr, string(out))
	}
}

// renderModuleCmd renders a leg's base invocation for payloads, prefixed with
// the module directory when the run does not land in the root module (the
// command is only reproducible from that directory).
func renderModuleCmd(mod string, cmd []string) string {
	joined := strings.Join(cmd, " ")
	if mod == "." {
		return joined
	}
	return "cd ./" + mod + " && " + joined
}

// gateModule is one module's share of the test leg: Mod is the repo-relative
// module root ("." for the root module), Pkgs the package patterns to run
// relative to that root.
type gateModule struct {
	Mod  string
	Pkgs []string
}

// touchedModules maps the branch's changed files onto the (module, packages)
// pairs the test leg must run: for every changed file, its OWNING module (the
// deepest module root containing it — ownerModule) and, for .go files, the
// directory's package inside that module. A changed go.mod/go.sum widens
// only ITS module to `./...` — dependency shifts can break any package's
// tests in that module while `go build ./...` stays green (test-only deps),
// and a nested module's dependency shift must not drag the root module's
// suite along. Non-Go changes (docs, CI configs) select nothing. A package
// the branch DELETES drops out — testing a vanished directory would red-flag
// a legitimate removal — and so does a directory the branch emptied of its
// last .go file while a non-Go file keeps the directory alive: `go test`
// there hard-fails with "no Go files", a false deterministic red on a
// legitimate removal. Pure file mapping; the diff runs against the
// merge-base with baseRef so only the branch's own commits count, never base
// drift. Modules come back in goModuleRoots order (root first).
func touchedModules(dir string, mods []string, baseRef string) ([]gateModule, error) {
	mb, err := git.MergeBase(dir, baseRef, "HEAD")
	if err != nil {
		return nil, err
	}
	files, err := git.DiffNameOnly(dir, mb, "HEAD")
	if err != nil {
		return nil, err
	}
	moduleWide := map[string]bool{}
	seen := map[string]map[string]bool{}
	for _, f := range files {
		mod := ownerModule(mods, f)
		if mod == "" {
			// File outside every module (repo docs, CI config): no package
			// to select.
			continue
		}
		switch {
		case f == moduleFile(mod, "go.mod") || f == moduleFile(mod, "go.sum"):
			moduleWide[mod] = true
		case strings.HasSuffix(f, ".go"):
			pkg := modulePkg(mod, f)
			// Only packages that still hold Go source (see above: a fully
			// deleted package drops out, and so does a directory whose last
			// .go file is gone but that a non-Go file keeps alive — the
			// directory surviving is NOT enough).
			if hasGoSource(dir, mod, pkg) {
				if seen[mod] == nil {
					seen[mod] = map[string]bool{}
				}
				seen[mod][pkg] = true
			}
		}
	}
	out := make([]gateModule, 0, len(mods))
	for _, mod := range mods {
		if moduleWide[mod] {
			out = append(out, gateModule{Mod: mod, Pkgs: []string{"./..."}})
			continue
		}
		pkgs := make([]string, 0, len(seen[mod]))
		for p := range seen[mod] {
			pkgs = append(pkgs, p)
		}
		if len(pkgs) == 0 {
			continue
		}
		sort.Strings(pkgs)
		out = append(out, gateModule{Mod: mod, Pkgs: pkgs})
	}
	return out, nil
}

// ownerModule returns the deepest module root in mods that contains file
// (slash-separated, relative to the tree root): "." for the root module,
// "" when the file lives outside every module.
func ownerModule(mods []string, file string) string {
	best := ""
	bestLen := -1
	for _, mod := range mods {
		if mod == "." {
			if best == "" {
				best, bestLen = ".", 0
			}
			continue
		}
		if (file == mod || strings.HasPrefix(file, mod+"/")) && len(mod) > bestLen {
			best, bestLen = mod, len(mod)
		}
	}
	return best
}

// moduleFile is name's path inside module mod ("go.mod" at the root,
// "./x/go.mod" for a nested module).
func moduleFile(mod, name string) string {
	if mod == "." {
		return name
	}
	return mod + "/" + name
}

// modulePkg is the package pattern, relative to module mod, that holds file:
// "./dir" in general, "." for a file at the module root.
func modulePkg(mod, file string) string {
	dirOf := path.Dir(file)
	if mod != "." {
		dirOf = strings.TrimPrefix(strings.TrimPrefix(dirOf, mod), "/")
		if dirOf == "" {
			dirOf = "."
		}
	}
	if dirOf == "." {
		return "."
	}
	return "./" + dirOf
}

// hasGoSource reports whether pkg (as selected inside module mod: "." or
// "./rel") still contains at least one .go file in the checked-out tree —
// the survival test for package selection in touchedModules.
func hasGoSource(dir, mod, pkg string) bool {
	pkgDir := filepath.Join(dir, filepath.FromSlash(mod), filepath.FromSlash(strings.TrimPrefix(pkg, "./")))
	matches, err := filepath.Glob(filepath.Join(pkgDir, "*.go"))
	return err == nil && len(matches) > 0
}

// renderGateCmd renders the failing-step command for human payloads: the
// toolchain invocation with at most maxGatePkgsRendered package paths, the
// rest collapsed into a count.
func renderGateCmd(cmd []string, pkgs []string) string {
	parts := append([]string{}, cmd...)
	if len(pkgs) <= maxGatePkgsRendered {
		parts = append(parts, pkgs...)
	} else {
		parts = append(parts, pkgs[:maxGatePkgsRendered]...)
		parts = append(parts, fmt.Sprintf("… (+%d more)", len(pkgs)-maxGatePkgsRendered))
	}
	return strings.Join(parts, " ")
}

// trimLines keeps at most n lines of s, appending an ellipsis count when
// truncated (the needs-human payload carries the FIRST compiler lines).
func trimLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return fmt.Sprintf("%s\n… (+%d more lines)", strings.Join(lines[:n], "\n"), len(lines)-n)
}

// trimTailLines keeps the LAST n lines of s, prefixing an ellipsis count of
// the dropped head. The test-gate leg uses it: go test runs the suites
// first (log output streams to the head) and only then prints the `--- FAIL`
// blocks and the FAIL summary at the tail — keeping the head, as the build
// leg rightly does for compiler output, showed 20 lines of log noise while
// the actual failure sat under the ellipsis (2026-10-06 merge gates).
func trimTailLines(s string, n int) string {
	s = strings.TrimRight(s, "\n")
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return fmt.Sprintf("… (-%d earlier lines)\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

// failureDigest renders the failure-shaped blocks of a go test run: every
// `--- FAIL: Test…` header together with the indented assertion lines go test
// prints above it, plus any panic/fatal/race marker. The plain tail is NOT
// enough (2026-12-13, maq67): the pipeline suite printed ~500 lines of its own
// log after the test that failed, so the tail-20 landed on tests that ran
// later and named nothing — the queue said only "fails" and the --- FAIL block
// sat above the cut. An empty digest means the output carries no recognisable
// failure block (compile error, missing binary, bare exit); callers then fall
// back to the tail.
func failureDigest(s string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	var blocks []string
	seen := map[int]bool{}
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		header := strings.HasPrefix(t, "--- FAIL:")
		crash := strings.HasPrefix(t, "panic:") || strings.HasPrefix(t, "fatal error:") ||
			strings.HasPrefix(t, "runtime: ") || strings.Contains(t, "DATA RACE")
		if !header && !crash {
			continue
		}
		// The reason sits on BOTH sides of the header: a message streamed
		// while the test ran prints above it, and the failure report's
		// indented lines (`red_test.go:12: test gate rejects this branch`)
		// print below it — taking only one side loses the reason, which is
		// precisely what the tail was doing before.
		start := i
		for start > 0 && start > i-8 {
			prev := lines[start-1]
			if strings.TrimSpace(prev) == "" || prev == strings.TrimLeft(prev, " \t") {
				break
			}
			start--
		}
		if seen[start] {
			continue
		}
		seen[start] = true
		end := i + 1
		for end < len(lines) && end < i+1+8 {
			next := lines[end]
			if strings.TrimSpace(next) == "" || next == strings.TrimLeft(next, " \t") {
				break
			}
			end++
		}
		blocks = append(blocks, strings.Join(lines[start:end], "\n"))
	}
	if len(blocks) == 0 {
		return ""
	}
	return trimLines(strings.Join(blocks, "\n"), maxLines)
}

// trimGateFailure is the test leg's output policy: name the failing test
// first (failureDigest), and only fall back to the tail when the run produced
// no failure block at all.
func trimGateFailure(s string, n int) string {
	if d := failureDigest(s, n); d != "" {
		return d
	}
	return trimTailLines(s, n)
}

// gateEnv allowlists the environment handed to gate subprocesses (both
// legs). The orchestrator process carries runtime config and secrets
// (DATABASE_URL, TELEGRAM_BOT_TOKEN, MAQUINISTA_*/PIPELINE_* knobs, API
// keys): leaking those into `go test` makes the gate run the suite against
// different inputs than every developer shell and CI — e.g. a DB-backed
// test reading DATABASE_URL quietly runs against prod inside the gate while
// passing everywhere else. An env-dependent gate gates nothing. Keep only
// toolchain plumbing (PATH/HOME, GO*/SSH agent, locale); a test that
// legitimately needs a variable sets it itself (t.Setenv), it does not
// inherit the daemon's runtime config.
//
// TMPDIR/GOTMPDIR are NOT inherited (MAQ-298): the daemon's ambient TMPDIR
// may point at the 2.7G /tmp partition, and `go test` spills its build/test
// work there — every gate added pressure until the clone itself died with
// ENOSPC. The gate instead receives tmpDir, the configured workspace
// root's per-gate clone root, so temp lives on the same large partition as
// the tree and disappears with it. This is config-resolved, not ambient.
//
// GOWORK is forced off: the gate addresses each module root explicitly
// (goModuleRoots), and an ambient workspace from the host (or a test
// process) must not capture a throwaway fixture repo under /tmp. The
// branch's own go.work still exists in the materialized tree, but the legs
// do not depend on it.
func gateEnv(tmpDir string) []string {
	keepExact := map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "SHELL": true,
		"LOGNAME": true, "LANG": true,
	}
	keepPrefix := []string{"GO", "SSH_", "LC_"}
	forced := map[string]bool{"GOWORK": true}
	if tmpDir != "" {
		forced["TMPDIR"] = true
		forced["GOTMPDIR"] = true
	}
	env := make([]string, 0, 18)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if forced[k] {
			continue
		}
		if keepExact[k] {
			env = append(env, kv)
			continue
		}
		for _, p := range keepPrefix {
			if strings.HasPrefix(k, p) {
				env = append(env, kv)
				break
			}
		}
	}
	env = append(env, "GOWORK=off")
	if tmpDir != "" {
		env = append(env, "TMPDIR="+tmpDir, "GOTMPDIR="+tmpDir)
	}
	return env
}

// parkGateFailure records a gate rejection (MAQ-20 build / MAQ-21 test):
// the queue entry fails (terminal — the branch must change, so an immediate
// retry cannot succeed and re-approval after a fix enqueues a fresh entry),
// and the task flows back through the STATE MACHINE instead of parking
// needs-human: status → changes_requested spawns a fresh fixer, closing the
// builder → independent review → rebaser/merger loop with no human in the
// middle. Only the maxGateFixRounds-th failure for the same task parks
// pending_approval — the runaway guard for a break the fixer cannot fix.
// Either way the payload names the failing step (AC 2: "the failing step
// named in the observation") and carries its output lines so the
// fixer needs no worktree spelunking — the build leg's first lines (the
// compiler reports the first error first) or the test leg's last lines
// (--- FAIL blocks print at the end).
// MAQ-331: the fixer leg used to never see the re-open — a gate failure
// moved the task to changes_requested but wrote only an observation row,
// while fixerCandidatesSQL LATERAL-joins on the task's newest VERDICT
// being request_changes. The re-open now records the verdict it is,
// transition + verdict + gate-output observation in ONE tx, so the same
// crash shape can no longer leave a changes_requested task that no leg
// will ever claim (the MAQ-275 / MAQ-301 incidents: ~9h unclaimed until a
// human requeued by hand).
func parkGateFailure(ctx context.Context, pool *pgxpool.Pool, fan parkFanout, taskID string, entry *db.MergeQueueEntry, step, gateCmd, output string) error {
	cause, outLabel, stepHead := "does not compile",
		fmt.Sprintf("Compiler output (first %d lines)", maxBuildErrLines), "Build"
	switch step {
	case testGateStep:
		cause, outLabel, stepHead = "fails",
			fmt.Sprintf("Test failure digest (%d lines)", maxBuildErrLines), "Test"
	case pseudoAssertionGateStep:
		cause, outLabel, stepHead = "contains a read-only pseudo-assertion",
			fmt.Sprintf("Matched lines (%d lines)", maxBuildErrLines), "Pseudo-assertion"
	case assertionRemovalGateStep:
		cause, outLabel, stepHead = "deletes assertion/test witnesses without equivalent added coverage",
			fmt.Sprintf("Removed witnesses (%d lines)", maxBuildErrLines), "Assertion removal"
		// D4 attaches a structured reviewer note naming the removed lines and
		// blocks until a reviewer/human clear is recorded for this commit.
		recordAssertionRemovalGateNote(ctx, pool, taskID, entry, output)
	case proofContractGateStep:
		cause, outLabel, stepHead = "does not carry a valid named proof protocol",
			fmt.Sprintf("Proof contract violation (%d lines)", maxBuildErrLines), "Proof contract"
	}
	// The queue row is the first place an operator looks, and the only
	// durable record of WHY this branch was refused: the header alone made
	// every red entry identical (2026-12-13, four PRs failed
	// ./internal/pipeline and merge_queue named no test for any of them).
	failMsg := fmt.Sprintf("%s gate failed on branch %s: `%s` %s", step, entry.Branch, gateCmd, cause)
	if output != "" {
		failMsg += "\n" + output
	}
	if err := db.FailMerge(pool, entry.ID, failMsg); err != nil {
		return fmt.Errorf("pipeline: failing %d: %w", entry.ID, err)
	}
	// One atomic state-machine transition: the failure count is decided
	// inside the UPDATE (fixer loop vs needs-human park), guarded on the
	// task still sitting in ready_to_merge so a human who moved it keeps
	// custody. The count includes the failure just recorded. The transition,
	// the gate-output observation, and — on the fixer-routable landing — the
	// request_changes verdict row commit TOGETHER: the verdict is what the
	// fixer leg keys on, and writing it in a separate statement is exactly
	// the MAQ-331 gap (a re-opened task no leg claims).
	//
	// MAQ-353: the round cap is spent against the SAME commit this entry was
	// pinned to (commit_sha, written at the pin before the gate ran) and only by
	// failures recorded after the human's last approve — same budget rule as
	// db.CountMergeFailuresForCommit, which the enqueue pass uses. Counting the
	// task's whole history parked branches whose failure was fixed two commits
	// ago, and made re-approval a no-op against an already-spent counter.
	var landed string
	var failed int
	// VG-4 is a review gate: the reviewer must see the structured removal
	// note and explicitly approve or reject the deletions. The other legs
	// route straight to the fixer; a D4 hit re-enters review instead (a
	// reviewer approve clears the removal, request_changes re-arms the
	// fixer through the normal verdict path).
	reviewRoute := step == assertionRemovalGateStep
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pipeline: routing %s after %s gate: %w", taskID, step, err)
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, `
		WITH held AS (
			SELECT COALESCE(q.commit_sha, '') AS sha
			FROM   merge_queue q
			WHERE  q.id = $3
		), failures AS (
			SELECT count(*)::int AS n
			FROM   merge_queue f, held h, tasks t
			WHERE  f.task_id = $1
			  AND  t.id      = $1
			  AND  f.status  = 'failed'
			  AND  f.completed_at > COALESCE(t.approved_at, 'epoch'::timestamptz)
			  AND  (f.commit_sha = NULLIF(h.sha, '')
			        OR (NULLIF(h.sha, '') IS NULL AND COALESCE(f.commit_sha, '') = ''))
		)
		UPDATE tasks SET status = CASE
			WHEN $4::bool THEN 'review'
			WHEN failures.n >= $2 THEN 'pending_approval'
			ELSE 'changes_requested' END
		FROM failures
		WHERE tasks.id = $1 AND tasks.status = 'ready_to_merge'
		RETURNING tasks.status, failures.n
	`, taskID, maxGateFixRounds, entry.ID, reviewRoute).Scan(&landed, &failed)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("pipeline: routing %s after %s gate: %w", taskID, step, err)
		}
		// Task no longer in ready_to_merge (human or watchdog moved it):
		// the entry still fails, but custody stays where it was put.
		log.Printf("pipeline: merge %s not in ready_to_merge at %s-gate failure — leaving status untouched", taskID, step)
	}
	obs := fmt.Sprintf("%s gate failed on branch %s — `%s` %s:\n%s", stepHead, entry.Branch, gateCmd, cause, output)
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'merger', 'observation', $2)
	`, taskID, obs); err != nil {
		return fmt.Errorf("pipeline: recording %s gate observation for %s: %w", step, taskID, err)
	}
	gateSHA := ""
	if entry.CommitSHA != nil {
		gateSHA = strings.TrimSpace(*entry.CommitSHA)
	}
	if landed == "changes_requested" {
		// MAQ-532: the gate re-open must ALWAYS be claimable by the fixer
		// leg. fixerCandidatesSQL dedups on the round-scoped `fix` marker;
		// a task whose current review round already carried a consumed fix
		// episode (e.g. force-approved after a fixes round) would otherwise
		// land in changes_requested with no fixer able to start — the
		// silent-limbo shape. Release that round's episode marker in the
		// same tx as the verdict so the next tick mints a fresh fixer.
		var round int
		if err := tx.QueryRow(ctx, `
			SELECT review_rounds FROM tasks WHERE id = $1
		`, taskID).Scan(&round); err != nil {
			return fmt.Errorf("pipeline: loading review round for %s after %s gate: %w", taskID, step, err)
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM task_context
			WHERE task_id = $1 AND kind = 'fix' AND content = $2
		`, taskID, fmt.Sprintf("round %d", round)); err != nil {
			return fmt.Errorf("pipeline: releasing fix episode for %s after %s gate: %w", taskID, step, err)
		}
		// The baseline belongs to the episode being released (same release
		// as the force path in approve.go). Leaving it behind would let the
		// fresh fixer inherit the consumed episode's pre-push tip: a no-op
		// leg would then look "advanced" and bounce straight back to review.
		// The fresh episode records its own baseline at spawn.
		if _, err := tx.Exec(ctx, `
			DELETE FROM task_context
			WHERE task_id = $1 AND kind = $2 AND content LIKE $3
		`, taskID, fixBaseKind, fmt.Sprintf("round %d %%", round)); err != nil {
			return fmt.Errorf("pipeline: releasing fix baseline for %s after %s gate: %w", taskID, step, err)
		}
		// The re-open IS a request_changes verdict — record it as one (the
		// exact selector shape fixerCandidatesSQL / fixerPromptHealSQL /
		// the freeze re-arm key on). Authored by the merger: no reviewer
		// round sits behind a gate failure, and the fix prompt carries the
		// gate output above instead of reviewer findings.
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, 'merger', 'verdict', $2)
		`, taskID, fmt.Sprintf("VERDICT: request_changes (merge gate: %s leg failed on branch %s)", step, entry.Branch)); err != nil {
			return fmt.Errorf("pipeline: recording %s gate verdict for %s: %w", step, taskID, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("pipeline: routing %s after %s gate: %w", taskID, step, err)
	}

	// MAQ-532 post-state guard: a terminal failed merge entry must never
	// leave its task in the ready_to_merge limbo (the MAQ-515 shape: entry
	// failed on the proof gate while the card stayed "Ready to Merge").
	// Normally the guarded UPDATE above already moved the task; this catches
	// any case where it matched no row yet the task is STILL ready_to_merge
	// (e.g. a race between the pre-check and the transition). Custody stays
	// with a human who already moved the task to another state.
	if landed == "" {
		var status string
		if serr := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id = $1`, taskID).Scan(&status); serr == nil && status == "ready_to_merge" {
			tag, perr := pool.Exec(ctx, `
				UPDATE tasks SET status = 'pending_approval'
				WHERE id = $1 AND status = 'ready_to_merge'
			`, taskID)
			if perr != nil {
				return fmt.Errorf("pipeline: parking limbo %s after %s gate: %w", taskID, step, perr)
			}
			if tag.RowsAffected() == 1 {
				landed = "pending_approval"
				if failed < 1 {
					failed = 1
				}
				db.AddObservation(pool, taskID, "merger",
					fmt.Sprintf("%s gate failed on branch %s — task was still ready_to_merge after the merge entry failed; parked needs-human.", stepHead, entry.Branch))
				log.Printf("pipeline: merge %s still ready_to_merge after %s gate failure — parked needs-human (limbo guard)", taskID, step)
			}
		}
	}

	// ADR-0031 VG-5: record the routing outcome. A changes_requested landing
	// is a fixer retry (the cycling signal); a pending_approval landing is the
	// cap park; a D4 hit lands in review so the reviewer, not a fixer, handles
	// the deletion. The event is written after the transition commits: a
	// telemetry insert failure inside the tx would abort it and strand the
	// state machine, and telemetry must never make a transition fail.
	routeOutcome := telemetry.OutcomeReject
	switch landed {
	case "changes_requested":
		routeOutcome = telemetry.OutcomeRetry
	case "pending_approval":
		routeOutcome = telemetry.OutcomePark
	case "review":
		routeOutcome = telemetry.OutcomeReview
	}
	recordGateEvent(ctx, pool, taskID, "merger", telemetry.Event{
		Gate: step, Outcome: routeOutcome, SHA: gateSHA, Attempt: failed,
		Detail: cause,
	})
	next := fmt.Sprintf("Sending it back to the fixer (attempt %d of %d): a fix gets pushed, review re-runs, and the gate tries again. No action needed.",
		failed, maxGateFixRounds)
	if reviewRoute {
		next = "Sending it to a reviewer with the structured removal note: an explicit reviewer approve clears the removal, while a request_changes re-arms the fixer. No action needed."
	}
	if landed == "pending_approval" {
		next = fmt.Sprintf("Parked for you after %d gate failures. Fix and re-push, then approve to retry the merge (reply `approve` here, comment `approve` on the ticket issue, or run `maquinista approve %s`).", failed, shortTaskID(taskID))
	}
	if landed == "" {
		next = "The queue entry is terminal, and the task was no longer in ready_to_merge — its current status was left untouched."
	}
	notifyTaskf(ctx, pool, taskID, "🆘 Gate failed — %s: the %s gate failed on branch %s — `%s` %s. %s:\n%s\n%s",
		taskTitle(ctx, pool, taskID), step, entry.Branch, gateCmd, cause, outLabel, output, next)
	if landed == "pending_approval" {
		// MAQ-34: the runaway park fans out to the PR + ticket issue
		// (failures 1..N-1 route back to the fixer — no fan-out there).
		fan.notify(ctx, pool, taskID, fmt.Sprintf("%s gate failed on branch %s after %d gate failure(s) — parked until a human decides.", step, entry.Branch, failed))
	}
	log.Printf("pipeline: merge %s %s gate failed on branch %s → %s", taskID, step, entry.Branch, landed)
	return nil
}
