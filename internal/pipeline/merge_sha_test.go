package pipeline

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
)

// ---- MAQ-352: the gate is pinned to an immutable SHA ----

// stubGateCmds replaces both gate legs with no-op commands for tests that
// exercise SHA pinning rather than the gate itself. The real gate (build +
// tests, including the nested go-test worktree) is covered by
// mergegate_test.go; running it here only adds nondeterministic toolchain and
// container work to a test whose subject is the pinned SHA. The globals are
// restored via t.Cleanup so a failure inside ProcessMergeGH cannot leak the
// stub into a later test.
func stubGateCmds(t *testing.T) {
	t.Helper()
	prevBuild, prevTest := buildGateCmd, testGateCmd
	buildGateCmd = []string{"/bin/sh", "-c", "exit 0"}
	testGateCmd = []string{"/bin/sh", "-c", "exit 0"}
	t.Cleanup(func() { buildGateCmd, testGateCmd = prevBuild, prevTest })
}

// resolveRemoteTip must report the SHA the REMOTE has, not whatever the local
// branch copy (which may be hours behind) still points at: the gate has to
// build the tree a squash-merge would actually take.
func TestResolveRemoteTip_ReturnsRemoteTipNotStaleLocalRef(t *testing.T) {
	_, worktree := initRemoteTrio(t, "pin1")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	origin := gitRun(t, worktree, "remote", "get-url", "origin")
	staleTip := gitRun(t, worktree, "rev-parse", "HEAD")

	// A second clone stands in for any other writer (fixer, human, the
	// implementor) that pushes while this box is not looking.
	other := t.TempDir()
	gitRun(t, other, "clone", "-b", branch, origin, ".")
	gitRun(t, other, "config", "user.email", "other@test.com")
	gitRun(t, other, "config", "user.name", "Other")
	gitCommitFile(t, other, "late.txt", "pushed mid-gate\n")
	gitRun(t, other, "push", "origin", branch)
	freshTip := gitRun(t, other, "rev-parse", "HEAD")

	if freshTip == staleTip {
		t.Fatal("fixture did not move the tip")
	}

	got, err := resolveRemoteTip(worktree, branch)
	if err != nil {
		t.Fatalf("resolveRemoteTip: %v", err)
	}
	if got != freshTip {
		t.Errorf("pinned %q, want the remote tip %q (local copy is %q)", got, freshTip, staleTip)
	}
}

// publishBranch makes the fixture's tip a fixed fact of the remote before the
// merge pass runs. The pass then takes its up-to-date fast path, so the SHA it
// pins is the one the test predicted — not a commit the pass itself creates.
func publishBranch(t *testing.T, worktree string) (branch, tip string) {
	t.Helper()
	branch = gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	gitRun(t, worktree, "push", "origin", branch)
	return branch, gitRun(t, worktree, "rev-parse", "HEAD")
}

// The happy path must record the SHA the gate validated on the queue entry —
// not the branch tip at enqueue time, not the post-squash merge SHA.
//
// The fixture deliberately carries no go.mod: the gate machinery still
// materializes the pinned SHA and runs both legs (vacuously green), but the
// test's subject is the PIN, not the Go toolchain. A nested real build/test
// here only adds toolchain and container pressure to the outer gate run; the
// gate itself is covered by mergegate_test.go.
func TestProcessMergeGH_RecordsGatedSHA(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "gatedsha")
	gitCommitFile(t, worktree, "extra.txt", "branch-only\n")
	_, tip := publishBranch(t, worktree)

	entry := seedReadyTask(t, pool, worktree)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}
	if gh.mergeCalls != 1 {
		t.Fatalf("gh merge calls = %d, want 1", gh.mergeCalls)
	}
	if gh.mergeAtCalls != 1 || gh.mergeHeadSHA != tip {
		t.Errorf("merge pinned to %q via %d match-head-commit calls, want the gated tip %q once",
			gh.mergeHeadSHA, gh.mergeAtCalls, tip)
	}

	var gated string
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(commit_sha, '') FROM merge_queue WHERE id = $1`,
		entry.ID,
	).Scan(&gated); err != nil {
		t.Fatalf("reading queue entry: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(gated) {
		t.Fatalf("commit_sha = %q, want the pinned 40-hex SHA", gated)
	}
	if gated != tip {
		t.Errorf("commit_sha = %q, want the gated branch tip %q", gated, tip)
	}
}

// A push that lands while the gate is running makes the verdict stale: the
// merge must NOT happen. The entry is released so the next pass gates the new
// tip — the fail-forward shape, never a merge of an ungated commit.
//
// The tip moves between the gate's two head-SHA reads, exactly the production
// race (the first read is before the gate, the second after it). The fixture
// is non-Go for the same reason as RecordsGatedSHA: the verdict pin is the
// subject, so the gate itself is a cheap vacuous pass.
func TestProcessMergeGH_TipMovedDuringGate_DiscardsVerdict(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "moved")
	gitCommitFile(t, worktree, "extra.txt", "branch-only\n")
	branch, pinned := publishBranch(t, worktree)

	origin := gitRun(t, worktree, "remote", "get-url", "origin")
	mover := t.TempDir()
	gitRun(t, mover, "clone", "-b", branch, origin, ".")
	gitRun(t, mover, "config", "user.email", "mover@test.com")
	gitRun(t, mover, "config", "user.name", "Mover")
	gitCommitFile(t, mover, "racer.txt", "pushed mid-gate\n")

	var reads int
	gh := &fakeGh{checks: ChecksGreen}
	gh.headSHAFn = func() (string, error) {
		reads++
		if reads == 1 {
			// Before the gate: the pin the merge pass is about to validate.
			return pinned, nil
		}
		// After the gate: a writer lands another commit on the branch.
		gitRun(t, mover, "push", "origin", "HEAD:refs/heads/"+branch)
		return gitRun(t, mover, "rev-parse", "HEAD"), nil
	}
	entry := seedReadyTask(t, pool, worktree)
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if reads != 2 || gh.headSHACalls != 2 {
		t.Errorf("head-SHA reads = %d (callbacks %d), want 2 (pin + pre-squash re-read)", gh.headSHACalls, reads)
	}
	if gh.mergeCalls != 0 {
		t.Errorf("gh merge calls = %d, want 0 — a stale verdict must not merge", gh.mergeCalls)
	}
	if status, _ := taskRow(t, pool, entry.TaskID); status != "ready_to_merge" {
		t.Errorf("task status = %q, want ready_to_merge (re-queued, not merged)", status)
	}
	if got := entryStatus(t, pool, entry.ID); got != "pending" {
		t.Errorf("entry status = %q, want pending", got)
	}

	var observations []string
	rows, err := pool.Query(context.Background(),
		`SELECT content FROM task_context WHERE task_id = $1 AND agent_id = 'merger'`, entry.TaskID)
	if err != nil {
		t.Fatalf("reading observations: %v", err)
	}
	defer rows.Close()
	moved := false
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		observations = append(observations, body)
		if strings.Contains(body, "moved during the gate") {
			moved = true
		}
	}
	if !moved {
		t.Errorf("expected an observation about the mid-gate tip move, got %v", observations)
	}
}

// resolveGatedTip must prefer the PR's immutable head SHA over the moving
// origin/<branch> ref when the runner exposes it: the PR is what gets
// squash-merged, while the branch ref can advance during the gate. The
// fallback (runner without a head SHA, or an empty answer) still resolves
// the remote tip, so older runners keep working.
func TestResolveGatedTip_PrefersPRHeadSHA(t *testing.T) {
	_, worktree := initRemoteTrio(t, "gatedhead")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	remoteTip := gitRun(t, worktree, "rev-parse", "HEAD")

	// A head SHA that is deliberately NOT the remote tip proves the runner's
	// answer wins over origin/<branch>.
	other := t.TempDir()
	gitRun(t, other, "clone", "-b", branch,
		gitRun(t, worktree, "remote", "get-url", "origin"), ".")
	gitRun(t, other, "config", "user.email", "other@test.com")
	gitRun(t, other, "config", "user.name", "Other")
	gitCommitFile(t, other, "head.go", "package main\n\nvar Head = true\n")
	gitRun(t, other, "push", "origin", branch)
	prHead := gitRun(t, other, "rev-parse", "HEAD")
	if prHead == remoteTip {
		t.Fatal("fixture did not move the PR head")
	}

	gh := &fakeGh{headSHA: prHead}
	got, err := resolveGatedTip(context.Background(), gh, worktree, branch, 99)
	if err != nil {
		t.Fatalf("resolveGatedTip: %v", err)
	}
	if got != prHead {
		t.Errorf("pinned %q, want the PR head %q (remote tip is %q)", got, prHead, remoteTip)
	}
	if gh.headSHACalls != 1 {
		t.Errorf("head-SHA reads = %d, want 1", gh.headSHACalls)
	}

	// An empty head answer falls back to origin/<branch>, which is now prHead.
	fallback, err := resolveGatedTip(context.Background(), &fakeGh{}, worktree, branch, 99)
	if err != nil {
		t.Fatalf("resolveGatedTip fallback: %v", err)
	}
	if fallback != prHead {
		t.Errorf("fallback pinned %q, want origin/%s %q", fallback, branch, prHead)
	}
}

// A push in the tiny window between the post-gate re-read and GitHub applying
// the squash is the last race MAQ-352 must close: the merge is pinned with
// --match-head-commit, so GitHub refuses that merge. The refusal must release
// the entry for a fresh gate (not park the task): no commit is merged and the
// new tip gets its own verdict.
func TestProcessMergeGH_MatchHeadRejectedMovedTip_Requeues(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "matchmoved")
	gitCommitFile(t, worktree, "extra.txt", "branch-only\n")
	branch, pinned := publishBranch(t, worktree)

	origin := gitRun(t, worktree, "remote", "get-url", "origin")
	mover := t.TempDir()
	gitRun(t, mover, "clone", "-b", branch, origin, ".")
	gitRun(t, mover, "config", "user.email", "mover@test.com")
	gitRun(t, mover, "config", "user.name", "Mover")
	gitCommitFile(t, mover, "racer.txt", "pushed after the re-read\n")

	var reads int
	gh := &fakeGh{checks: ChecksGreen}
	gh.headSHAFn = func() (string, error) {
		reads++
		if reads <= 2 {
			// Pin and post-gate re-read both see the validated tip.
			return pinned, nil
		}
		// The merge was refused because a writer moved the head: the
		// follow-up re-read must see (and re-gate) the new tip.
		gitRun(t, mover, "push", "origin", "HEAD:refs/heads/"+branch)
		return gitRun(t, mover, "rev-parse", "HEAD"), nil
	}
	gh.mergeAtFn = func() error { return errors.New("head commit changed") }
	entry := seedReadyTask(t, pool, worktree)
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if gh.mergeAtCalls != 1 {
		t.Errorf("match-head merge calls = %d, want 1", gh.mergeAtCalls)
	}
	if gh.mergeHeadSHA != pinned {
		t.Errorf("merge pinned to %q, want the gated tip %q", gh.mergeHeadSHA, pinned)
	}
	if status, _ := taskRow(t, pool, entry.TaskID); status != "ready_to_merge" {
		t.Errorf("task status = %q, want ready_to_merge (re-queued, not parked)", status)
	}
	if got := entryStatus(t, pool, entry.ID); got != "pending" {
		t.Errorf("entry status = %q, want pending", got)
	}

	var observations []string
	rows, err := pool.Query(context.Background(),
		`SELECT content FROM task_context WHERE task_id = $1 AND agent_id = 'merger'`, entry.TaskID)
	if err != nil {
		t.Fatalf("reading observations: %v", err)
	}
	defer rows.Close()
	moved := false
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		observations = append(observations, body)
		if strings.Contains(body, "before the squash could land") {
			moved = true
		}
	}
	if !moved {
		t.Errorf("expected an observation about the post-re-read tip move, got %v", observations)
	}
}
