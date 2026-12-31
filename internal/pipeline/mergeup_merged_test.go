package pipeline

// MAQ-531: the merge-up leg must not run against a PR that is already merged,
// and a deleted origin branch must never become an eternal failMerge loop.
// The repo side is the real remote trio; GitHub is faked at the GhRunner seam.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

func countFailedMergeEntries(t *testing.T, pool *pgxpool.Pool, taskID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM merge_queue WHERE task_id = $1 AND status = 'failed'`,
		taskID,
	).Scan(&n); err != nil {
		t.Fatalf("counting failed merge entries for %s: %v", taskID, err)
	}
	return n
}

// TestProcessMergeGH_AlreadyMergedDeletedBranch: the MAQ-496 stratum. The PR
// is merged and normal post-merge hygiene deleted origin/<branch>. The pass
// must skip merge-up/gates entirely, complete the done flip, and leave zero
// failed entries — including on later enqueue passes.
func TestProcessMergeGH_AlreadyMergedDeletedBranch(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "alreadym")
	entry := seedReadyTask(t, pool, worktree)
	taskID := entry.TaskID

	// MAQ-496's exact stratum: the engine already stamped done_at while the
	// task row was still ready_to_merge (card frozen). The short-circuit must
	// finish that transition, not just handle a pristine ready row.
	execOK(t, pool, `UPDATE tasks SET done_at = NOW() WHERE id = $1`, taskID)

	// Simulate post-merge hygiene: the branch is gone from origin, but a
	// plain (non-pruning) fetch leaves the stale remote-tracking ref behind.
	// Delete it in the bare remote directly so no local push updates the
	// tracking ref — that is what production's external deletion looks like.
	origin := gitRun(t, admin, "remote", "get-url", "origin")
	gitRun(t, origin, "update-ref", "-d", "refs/heads/"+entry.Branch)
	gitRun(t, worktree, "fetch", "origin")
	if gitRun(t, worktree, "rev-parse", "--verify", "origin/"+entry.Branch) == "" {
		t.Fatal("fixture lost the stale tracking ref; the regression would not be exercised")
	}

	// The pipeline must read the merge commit off the PR (not guess it from
	// origin/<base>) so an already-merged PR still triggers the deploy.
	admin = gitRepoRoot(t, worktree)
	if err := os.WriteFile(filepath.Join(admin, "Makefile"), []byte("# fixture\n"), 0o644); err != nil {
		t.Fatalf("writing runtime-repo marker: %v", err)
	}
	for _, dir := range []string{filepath.Join("cmd", "maquinista"), filepath.Join("internal", "db", "migrations")} {
		if err := os.MkdirAll(filepath.Join(admin, dir), 0o755); err != nil {
			t.Fatalf("making runtime-repo marker %s: %v", dir, err)
		}
	}
	deployRequests := t.TempDir()
	t.Setenv("MAQUINISTA_DEPLOY_DIR", admin)
	t.Setenv("MAQUINISTA_DEPLOY_REQUEST_DIR", deployRequests)
	mergeSHA := strings.Repeat("a", 40)

	gh := &fakeGh{checks: ChecksGreen, prState: "MERGED", mergeCommitSHA: mergeSHA}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatalf("ProcessMergeGH: %v", err)
	}
	status, prState := taskRow(t, pool, taskID)
	if status != "done" || prState != "merged" {
		t.Fatalf("task = %s/%s, want done/merged", status, prState)
	}
	if got := entryStatus(t, pool, entry.ID); got != "merged" {
		t.Errorf("entry = %q, want merged", got)
	}
	if gh.mergeCalls != 0 || gh.mergeAtCalls != 0 {
		t.Errorf("merge calls = %d/%d, want none on an already-merged PR", gh.mergeCalls, gh.mergeAtCalls)
	}
	if gh.updateCalls != 0 {
		t.Errorf("update-branch calls = %d, want none (merge-up must be skipped)", gh.updateCalls)
	}
	if n := countFailedMergeEntries(t, pool, taskID); n != 0 {
		t.Fatalf("failed merge entries = %d, want 0", n)
	}
	var gotSHA string
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(merge_sha, '') FROM merge_queue WHERE id = $1`, entry.ID,
	).Scan(&gotSHA); err != nil {
		t.Fatalf("reading merge_sha: %v", err)
	}
	if gotSHA != mergeSHA {
		t.Errorf("merge_sha = %q, want the PR merge commit %q", gotSHA, mergeSHA)
	}
	requests, err := os.ReadDir(deployRequests)
	if err != nil {
		t.Fatalf("reading deploy requests: %v", err)
	}
	if len(requests) != 1 {
		t.Errorf("deploy requests = %d, want 1 for the already-merged PR", len(requests))
	}

	// Subsequent drain passes see a done task: no new entry, no new failure.
	for tick := 0; tick < 3; tick++ {
		n, err := RunMergeEnqueuePass(context.Background(), pool, MergeConfig{Mode: MergeModeGH})
		if err != nil {
			t.Fatalf("tick %d enqueue: %v", tick, err)
		}
		if n != 0 {
			t.Fatalf("tick %d enqueued %d entries for a done task, want 0", tick, n)
		}
	}
	if n := countFailedMergeEntries(t, pool, taskID); n != 0 {
		t.Errorf("failed merge entries after later passes = %d, want 0", n)
	}
}

// TestProcessMergeGH_OpenPRDeletedBranchFailsOnce: an OPEN PR whose branch was
// deleted cannot be healed by retrying. The pass records exactly one terminal
// failure naming the branch and its remediation, parks the task out of
// ready_to_merge, and later enqueue passes create no new failure.
func TestProcessMergeGH_OpenPRDeletedBranchFailsOnce(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "opengone")
	entry := seedReadyTask(t, pool, worktree)
	taskID := entry.TaskID
	admin = gitRepoRoot(t, worktree)
	conflictingFixture(t, worktree, entry.Branch)

	origin := gitRun(t, admin, "remote", "get-url", "origin")
	gitRun(t, origin, "update-ref", "-d", "refs/heads/"+entry.Branch)
	// Deliberately no --prune: the stale tracking ref is exactly what used
	// to defeat the deleted-branch classification in production.
	gitRun(t, worktree, "fetch", "origin")
	if gitRun(t, worktree, "rev-parse", "--verify", "origin/"+entry.Branch) == "" {
		t.Fatal("fixture lost the stale tracking ref; the regression would not be exercised")
	}

	gh := &fakeGh{checks: ChecksGreen, prState: "OPEN"}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatalf("ProcessMergeGH: %v", err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Fatalf("entry = %q, want failed (deleted branch is terminal)", got)
	}
	status, _ := taskRow(t, pool, taskID)
	if status != "pending_approval" {
		t.Fatalf("task = %s, want pending_approval (parked so the enqueue door cannot loop)", status)
	}
	var msg string
	if err := pool.QueryRow(context.Background(),
		`SELECT COALESCE(error_msg, '') FROM merge_queue WHERE id = $1`, entry.ID,
	).Scan(&msg); err != nil {
		t.Fatalf("reading error_msg: %v", err)
	}
	if !strings.Contains(msg, entry.Branch) || !strings.Contains(msg, "deleted") ||
		!strings.Contains(msg, "restore the branch") {
		t.Errorf("error_msg = %q, want the deleted branch name and restore/reopen remediation", msg)
	}
	if n := countFailedMergeEntries(t, pool, taskID); n != 1 {
		t.Fatalf("failed merge entries = %d, want exactly 1", n)
	}
	if gh.updateCalls != 0 {
		t.Errorf("update-branch calls = %d, want 0 (missing ref is classified before the API)", gh.updateCalls)
	}

	for tick := 0; tick < 3; tick++ {
		n, err := RunMergeEnqueuePass(context.Background(), pool, MergeConfig{Mode: MergeModeGH})
		if err != nil {
			t.Fatalf("tick %d enqueue: %v", tick, err)
		}
		if n != 0 {
			t.Fatalf("tick %d enqueued %d entries for a parked task, want 0", tick, n)
		}
	}
	if n := countFailedMergeEntries(t, pool, taskID); n != 1 {
		t.Errorf("failed merge entries after later passes = %d, want still 1", n)
	}
}

// TestProcessMergeGH_LocalOnlyBranchIsPublished: the missing-remote check
// must not treat a branch that was never pushed (local branch, no origin
// tracking ref) as deleted. The rebase/push leg still publishes it.
func TestProcessMergeGH_LocalOnlyBranchIsPublished(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "localonly")
	entry := seedReadyTask(t, pool, worktree)

	// Remove both the remote branch and the tracking ref: the shape of a
	// branch that never reached origin at all.
	origin := gitRun(t, admin, "remote", "get-url", "origin")
	gitRun(t, origin, "update-ref", "-d", "refs/heads/"+entry.Branch)
	gitRun(t, admin, "update-ref", "-d", "refs/remotes/origin/"+entry.Branch)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}

	if err := ProcessMergeGH(context.Background(), pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatalf("ProcessMergeGH: %v", err)
	}
	status, prState := taskRow(t, pool, entry.TaskID)
	if status != "done" || prState != "merged" {
		t.Fatalf("task = %s/%s, want done/merged (local-only branch must be published)", status, prState)
	}
	if gh.mergeCalls != 1 {
		t.Errorf("merge calls = %d, want 1", gh.mergeCalls)
	}
	if n := countFailedMergeEntries(t, pool, entry.TaskID); n != 0 {
		t.Errorf("failed merge entries = %d, want 0", n)
	}
}

// TestMergeBranchState_RemoteAuthority pins the classification itself: the
// remote decides presence (a stale tracking ref must not mask a deletion),
// and a local branch with no tracking ref is the never-pushed path.
func TestMergeBranchState_RemoteAuthority(t *testing.T) {
	admin, worktree := initRemoteTrio(t, "state")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")

	if exists, neverPushed, err := mergeBranchState(worktree, branch); err != nil || !exists || neverPushed {
		t.Fatalf("present branch: state = (%v,%v,%v), want (true,false,nil)", exists, neverPushed, err)
	}

	origin := gitRun(t, admin, "remote", "get-url", "origin")
	gitRun(t, origin, "update-ref", "-d", "refs/heads/"+branch)
	gitRun(t, worktree, "fetch", "origin")
	if gitRun(t, worktree, "rev-parse", "--verify", "origin/"+branch) == "" {
		t.Fatal("fixture lost the stale tracking ref")
	}
	if exists, neverPushed, err := mergeBranchState(worktree, branch); err != nil || exists || neverPushed {
		t.Fatalf("deleted branch with stale ref: state = (%v,%v,%v), want (false,false,nil)", exists, neverPushed, err)
	}

	gitRun(t, admin, "update-ref", "-d", "refs/remotes/origin/"+branch)
	if exists, neverPushed, err := mergeBranchState(worktree, branch); err != nil || exists || !neverPushed {
		t.Fatalf("local-only branch: state = (%v,%v,%v), want (false,true,nil)", exists, neverPushed, err)
	}
}

func TestRunMergeUp_NoNewCommitsIsUpToDate(t *testing.T) {
	_, worktree := initRemoteTrio(t, "uptodate533")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	entry := &db.MergeQueueEntry{TaskID: "t-uptodate", Branch: branch, WorktreeDir: worktree, BaseBranch: "main"}
	gh := &fakeGh{updateErr: ErrMergeUpUpToDate}

	method, err := runMergeUp(context.Background(), MergeConfig{Mode: MergeModeGH, Gh: gh}, worktree, entry, 99, "main")
	if err != nil {
		t.Fatalf("runMergeUp: %v", err)
	}
	if !strings.Contains(method, "already up to date") {
		t.Errorf("method = %q, want the benign up-to-date result", method)
	}
}

func TestRunMergeUp_AlreadyMergedPRNeverCallsUpdate(t *testing.T) {
	_, worktree := initRemoteTrio(t, "merged533")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	entry := &db.MergeQueueEntry{TaskID: "t-merged", Branch: branch, WorktreeDir: worktree, BaseBranch: "main"}
	gh := &fakeGh{prState: "MERGED", updateErr: ErrMergeUpConflict}

	_, err := runMergeUp(context.Background(), MergeConfig{Mode: MergeModeGH, Gh: gh}, worktree, entry, 99, "main")
	if !errors.Is(err, ErrMergeUpAlreadyMerged) {
		t.Fatalf("err = %v, want ErrMergeUpAlreadyMerged", err)
	}
	if gh.updateCalls != 0 {
		t.Errorf("update-branch calls = %d, want 0 (state is classified before the API)", gh.updateCalls)
	}
}

// TestResolveTask_AlreadyMergedParkedCompletes is the MAQ-533 acceptance
// path: the task is parked pending_approval, its PR is already squash-merged,
// and the old approve-head rematerialization called update-branch and read
// the resulting 422 as a content conflict. `resolve` must accept the head and
// let the merge path's already-merged short-circuit reach done — with zero
// update-branch calls and no hand SQL.
func TestResolveTask_AlreadyMergedParkedCompletes(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "resolve533")
	entry := seedReadyTask(t, pool, worktree)
	taskID := entry.TaskID
	execOK(t, pool, `UPDATE tasks SET status = 'pending_approval' WHERE id = $1`, taskID)
	execOK(t, pool, `UPDATE merge_queue SET status = 'pending', started_at = NULL WHERE id = $1`, entry.ID)

	gh := &fakeGh{checks: ChecksGreen, prState: "MERGED", mergeCommitSHA: strings.Repeat("b", 40)}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}

	out, err := ResolveTask(context.Background(), pool, cfg, &fakeProvider{}, "team-1", taskID, "cli")
	if err != nil {
		t.Fatalf("ResolveTask: %v", err)
	}
	if !out.Merged || out.Status != "done" {
		t.Fatalf("outcome = %+v, want merged/done", out)
	}
	status, prState := taskRow(t, pool, taskID)
	if status != "done" || prState != "merged" {
		t.Fatalf("task = %s/%s, want done/merged", status, prState)
	}
	if gh.updateCalls != 0 {
		t.Errorf("update-branch calls = %d, want 0 on a merged PR", gh.updateCalls)
	}
	if got := entryStatus(t, pool, entry.ID); got != "merged" {
		t.Errorf("entry = %q, want merged", got)
	}
}
