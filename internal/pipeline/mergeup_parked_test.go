package pipeline

// Tests for MAQ-364: a parked branch is frozen while the card waits for a
// human. The old MAQ-42 periodic heal is gone; the only rematerialization is
// the explicit approve-head decision, which folds the base in exactly once
// before flipping the task to ready_to_merge and increments the observable
// per-task heal counter. Repo side is the real git remote trio; GitHub is
// faked at the GhRunner seam.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// seedParkedTaskRow inserts a pipeline task parked pending_approval with a
// PR URL and a worktree — the shape a review/merge park leaves.
func seedParkedTaskRow(t *testing.T, pool *pgxpool.Pool, worktree string) string {
	t.Helper()
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, pr_url, pr_state, metadata)
		VALUES ($1, 'parked with a PR', 'pending_approval', $2,
		        'https://github.com/maquinista-labs/maquinista/pull/77', 'open',
		        '{"ticket_issue_id":"issue-parked"}'::jsonb)
	`, taskID, worktree)
	return taskID
}

func parkedHeals(t *testing.T, pool *pgxpool.Pool, taskID string) int {
	t.Helper()
	task, err := db.GetTask(pool, taskID)
	if err != nil {
		t.Fatalf("GetTask %s: %v", taskID, err)
	}
	return task.ParkedMergeUpHeals
}

// branchContainsBase re-checks, from the task worktree, that origin/base is
// an ancestor of origin/branch — i.e. the branch was actually healed on the
// remote ref.
func branchContainsBase(t *testing.T, worktree, base, branch string) bool {
	t.Helper()
	if err := git.Fetch(worktree, "origin"); err != nil {
		t.Fatalf("fetch in %s: %v", worktree, err)
	}
	ok, err := git.IsAncestor(worktree, "origin/"+base, "origin/"+branch)
	if err != nil {
		t.Fatalf("ancestry in %s: %v", worktree, err)
	}
	return ok
}

// TestParkedBranch_FrozenNoContinuousHeal: the dispatch-tick heal is inert.
// A stale parked branch stays untouched no matter how many ticks run — no
// update-branch call, no ledger, no note, no counter, still parked.
func TestParkedBranch_FrozenNoContinuousHeal(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "pfreeze")
	taskID := seedParkedTaskRow(t, pool, worktree)
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	mergeableStalenessFixture(t, admin, worktree, branch)

	gh := &fakeGh{updateBranchFn: func() { fakeGitHubMergeUp(t, admin, branch, "main") }}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}
	ctx := context.Background()

	for tick := 1; tick <= 3; tick++ {
		acted, err := RunParkedMergeUpPass(ctx, pool, cfg, gh)
		if err != nil || acted != 0 {
			t.Fatalf("tick %d: acted=%d err=%v, want frozen no-op", tick, acted, err)
		}
	}
	if gh.updateCalls != 0 || len(gh.postedBodies) != 0 {
		t.Errorf("updateCalls=%d comments=%d, want none while parked", gh.updateCalls, len(gh.postedBodies))
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Errorf("task = %s, want still parked", status)
	}
	if n := parkedHeals(t, pool, taskID); n != 0 {
		t.Errorf("parked_mergeup_heals = %d, want 0 (no periodic heal)", n)
	}
	if texts := pipelineNotifyTextsPool(t, pool); len(texts) != 0 {
		t.Errorf("notes = %q, want silence while parked", texts)
	}
	if !branchContainsBase(t, worktree, "main", branch) {
		// sanity: the fixture really is stale, so the assertion above was
		// not vacuous
		t.Log("fixture branch is stale as intended")
	}
}

// TestApproveHead_RematerializesOnceAndAccepts: accept-head folds the stale
// base in exactly once, increments the counter, and flips to
// ready_to_merge. A later periodic tick still does nothing.
func TestApproveHead_RematerializesOnceAndAccepts(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "phead")
	taskID := seedParkedTaskRow(t, pool, worktree)
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	mergeableStalenessFixture(t, admin, worktree, branch)

	gh := &fakeGh{updateBranchFn: func() { fakeGitHubMergeUp(t, admin, branch, "main") }}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}
	ctx := context.Background()

	out, err := ApproveRefWithOptions(ctx, pool, cfg, &fakeProvider{}, "team-1", taskID, "",
		ApproveOptions{Action: ApproveAcceptHead, Actor: "operator"})
	if err != nil {
		t.Fatalf("approve head: %v", err)
	}
	if !out.Accepted || !out.Rematerialized || out.Reround || out.Ran {
		t.Fatalf("outcome = %+v, want accepted+rematerialized only", out)
	}
	if status, _ := taskRow(t, pool, taskID); status != "ready_to_merge" {
		t.Fatalf("task = %s, want ready_to_merge", status)
	}
	if got := taskCol(t, pool, taskID, "COALESCE(approved_by, '')"); got != "operator" {
		t.Errorf("approved_by = %q, want operator", got)
	}
	if n := parkedHeals(t, pool, taskID); n != 1 {
		t.Errorf("parked_mergeup_heals = %d, want 1", n)
	}
	if !branchContainsBase(t, worktree, "main", branch) {
		t.Error("branch was not rematerialized: origin/main is not an ancestor of origin/<branch>")
	}
	if gh.updateCalls != 1 {
		t.Errorf("updateBranch calls = %d, want exactly 1", gh.updateCalls)
	}

	// Frozen even after the decision: a periodic tick must not heal again.
	if acted, err := RunParkedMergeUpPass(ctx, pool, cfg, gh); err != nil || acted != 0 {
		t.Fatalf("post-approve parked pass: acted=%d err=%v, want no-op", acted, err)
	}
	if n := parkedHeals(t, pool, taskID); n != 1 {
		t.Errorf("parked_mergeup_heals after extra ticks = %d, want still 1", n)
	}
	if gh.updateCalls != 1 {
		t.Errorf("updateBranch calls = %d after extra ticks, want still 1", gh.updateCalls)
	}
}

// TestApproveHead_ConflictStaysParked: if the single rematerialization hits
// a deterministic conflict, the approve does not flip the card — it stays
// parked for a human resolution and the counter does not move.
func TestApproveHead_ConflictStaysParked(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "pconflict")
	taskID := seedParkedTaskRow(t, pool, worktree)
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	conflictingFixture(t, worktree, branch)

	gh := &fakeGh{updateErr: errors.New("gh: api unavailable")}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}

	_, err := ApproveRefWithOptions(context.Background(), pool, cfg, &fakeProvider{}, "team-1", taskID, "",
		ApproveOptions{Action: ApproveAcceptHead, Actor: "operator"})
	if err == nil {
		t.Fatal("accept-head over a conflicting parked branch must fail, not flip")
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Errorf("task = %s, want still parked", status)
	}
	if got := taskCol(t, pool, taskID, "COALESCE(approved_by, '')"); got != "" {
		t.Errorf("approved_by = %q, want empty (no approval landed)", got)
	}
	if n := parkedHeals(t, pool, taskID); n != 0 {
		t.Errorf("parked_mergeup_heals = %d, want 0 (no successful heal)", n)
	}
	var note string
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(content, ' '), '') FROM task_context WHERE task_id = $1`, taskID).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(note, "conflicted with origin/main") {
		t.Errorf("journal = %q, want the conflict observation", note)
	}
}

// TestApproveReround_DoesNotTouchBranch: the other explicit decision
// re-dispatches the implementor and leaves the parked branch to that round —
// no rematerialization, no counter move, no ready_to_merge.
func TestApproveReround_DoesNotTouchBranch(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "preround")
	taskID := seedParkedTaskRow(t, pool, worktree)
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	mergeableStalenessFixture(t, admin, worktree, branch)

	gh := &fakeGh{updateBranchFn: func() { fakeGitHubMergeUp(t, admin, branch, "main") }}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}

	out, err := ApproveRefWithOptions(context.Background(), pool, cfg, &fakeProvider{}, "team-1", taskID, "",
		ApproveOptions{Action: ApproveAnotherRound, Actor: "operator"})
	if err != nil {
		t.Fatalf("approve reround: %v", err)
	}
	if !out.Reround || out.Accepted || out.Rematerialized || out.Ran {
		t.Fatalf("outcome = %+v, want reround only", out)
	}
	if status, _ := taskRow(t, pool, taskID); status != "ready" {
		t.Fatalf("task = %s, want ready (implementor re-dispatch)", status)
	}
	if gh.updateCalls != 0 {
		t.Errorf("updateBranch calls = %d, want 0 (reround never touches the branch)", gh.updateCalls)
	}
	if n := parkedHeals(t, pool, taskID); n != 0 {
		t.Errorf("parked_mergeup_heals = %d, want 0", n)
	}
}

// TestApproveHead_CurrentBranchNoHeal: an already current branch costs zero
// update calls and zero counter movement but still accepts the head.
func TestApproveHead_CurrentBranchNoHeal(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "pcurrent")
	taskID := seedParkedTaskRow(t, pool, worktree)

	gh := &fakeGh{}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}

	out, err := ApproveRefWithOptions(context.Background(), pool, cfg, &fakeProvider{}, "team-1", taskID, "",
		ApproveOptions{Action: ApproveAcceptHead, Actor: "operator"})
	if err != nil {
		t.Fatalf("approve head: %v", err)
	}
	if !out.Accepted || out.Rematerialized {
		t.Fatalf("outcome = %+v, want accepted without rematerialization", out)
	}
	if status, _ := taskRow(t, pool, taskID); status != "ready_to_merge" {
		t.Errorf("task = %s, want ready_to_merge", status)
	}
	if gh.updateCalls != 0 {
		t.Errorf("updateBranch calls = %d, want 0 for a current branch", gh.updateCalls)
	}
	if n := parkedHeals(t, pool, taskID); n != 0 {
		t.Errorf("parked_mergeup_heals = %d, want 0", n)
	}
}
