package pipeline

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
)

// ---- MAQ-352: the gate is pinned to an immutable SHA ----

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
	gitRun(t, other, "clone", origin, ".")
	gitRun(t, other, "config", "user.email", "other@test.com")
	gitRun(t, other, "config", "user.name", "Other")
	gitRun(t, other, "checkout", branch)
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

	entry := seedReadyTask(t, pool, worktree)
	tip := gitRun(t, worktree, "rev-parse", "HEAD")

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
	gitRun(t, mover, "clone", origin, ".")
	gitRun(t, mover, "config", "user.email", "mover@test.com")
	gitRun(t, mover, "config", "user.name", "Mover")
	gitRun(t, mover, "checkout", branch)
	gitCommitFile(t, mover, "racer.go", "package main\n\nvar Racer = true\n")

	prevBuild := buildGateCmd
	// Rebase onto whatever the merge flow pushed, then land a new commit and
	// push it: the tip the gate is pinned to is now one commit behind.
	pushLog := mover + "/push.log"
	script := "git -C " + mover + " fetch origin && " +
		"git -C " + mover + " rebase origin/" + branch + " && " +
		"git -C " + mover + " commit --allow-empty -m 'mid-gate push' && " +
		"git -C " + mover + " push origin HEAD:refs/heads/" + branch
	buildGateCmd = []string{"sh", "-c", script + " >" + pushLog + " 2>&1"}
	defer func() { buildGateCmd = prevBuild }()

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
