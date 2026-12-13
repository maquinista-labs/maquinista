package pipeline

import (
	"context"
	"os"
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

// The happy path must record the SHA the gate validated on the queue entry —
// not the branch tip at enqueue time, not the post-squash merge SHA.
func TestProcessMergeGH_RecordsGatedSHA(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "gatedsha")
	// Branch already contains main, so the flow's rebase is a no-op and the
	// tip the gate pins is the tip the test can predict.
	pushGoBase(t, admin)
	gitRun(t, worktree, "fetch", "origin")
	gitRun(t, worktree, "rebase", "origin/main")
	gitCommitFile(t, worktree, "extra.go", gateClean)
	stubGateCmds(t)

	// Publish the branch first, then seed: the merge pass takes the
	// up-to-date path and the pinned tip is exactly the commit the fixture
	// pushed, not one the pass itself produces.
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	gitRun(t, worktree, "push", "origin", branch)
	tip := gitRun(t, worktree, "rev-parse", "HEAD")

	entry := seedReadyTask(t, pool, worktree)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}
	if gh.mergeCalls != 1 {
		t.Fatalf("gh merge calls = %d, want 1", gh.mergeCalls)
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
func TestProcessMergeGH_TipMovedDuringGate_DiscardsVerdict(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "moved")
	pushGoBase(t, admin)
	gitRun(t, worktree, "fetch", "origin")
	gitRun(t, worktree, "rebase", "origin/main")
	gitCommitFile(t, worktree, "extra.go", gateClean)

	entry := seedReadyTask(t, pool, worktree)
	branch := entry.Branch
	origin := gitRun(t, worktree, "remote", "get-url", "origin")

	// A second writer moves the tip from inside the build gate, i.e. after
	// the verdict was pinned to the old SHA — the exact race MAQ-352 closes.
	mover := t.TempDir()
	gitRun(t, mover, "clone", "-b", branch, origin, ".")
	gitRun(t, mover, "config", "user.email", "mover@test.com")
	gitRun(t, mover, "config", "user.name", "Mover")

	stubGateCmds(t)
	// Fast-forward onto whatever the merge flow pushed, then land a new commit
	// and push it: the tip the gate is pinned to is now one commit behind.
	// /bin/sh is absolute so the stub does not depend on the gate's PATH.
	pushLog := mover + "/push.log"
	script := "git -C " + mover + " fetch origin && " +
		"git -C " + mover + " reset --hard origin/" + branch + " && " +
		"git -C " + mover + " commit --allow-empty -m 'mid-gate push' && " +
		"git -C " + mover + " push origin HEAD:refs/heads/" + branch
	buildGateCmd = []string{"/bin/sh", "-c", script + " >" + pushLog + " 2>&1"}

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if out, err := os.ReadFile(pushLog); err == nil {
		t.Logf("mover push said: %s", out)
	} else {
		t.Logf("mover push log missing: %v", err)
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

// The production runner pins the PR's headRefOid, not merely origin/<branch>:
// the two name the same commit for a same-repo PR, but only the SHA is
// immutable while the squash is pending. An optional head-SHA method on the
// runner must be preferred over the ref fallback, and its value must be both
// recorded and re-read before the merge.
func TestProcessMergeGH_PinsPRHeadSHA(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "headsha")
	pushGoBase(t, admin)
	gitRun(t, worktree, "fetch", "origin")
	gitRun(t, worktree, "rebase", "origin/main")
	gitCommitFile(t, worktree, "extra.go", gateClean)
	stubGateCmds(t)

	// Publish the branch before the merge pass: the pinned SHA is then a
	// fixed fact of the fixture, not something the pass itself produces.
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	gitRun(t, worktree, "push", "origin", branch)
	pinned := gitRun(t, worktree, "rev-parse", "HEAD")

	entry := seedReadyTask(t, pool, worktree)
	gh := &fakeGh{checks: ChecksGreen, headSHA: pinned}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}
	if gh.headSHACalls != 2 {
		t.Fatalf("head-SHA reads = %d, want 2 (pin + pre-squash re-read)", gh.headSHACalls)
	}
	if gh.mergeCalls != 1 {
		t.Fatalf("gh merge calls = %d, want 1", gh.mergeCalls)
	}
	var gated string
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(commit_sha, '') FROM merge_queue WHERE id = $1`,
		entry.ID,
	).Scan(&gated); err != nil {
		t.Fatalf("reading queue entry: %v", err)
	}
	if gated != pinned {
		t.Errorf("commit_sha = %q, want the PR head %q", gated, pinned)
	}
}
