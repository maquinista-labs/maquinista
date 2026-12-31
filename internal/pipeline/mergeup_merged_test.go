package pipeline

// MAQ-531: the merge-up leg must not run against a PR that is already merged,
// and a deleted origin branch must never become an eternal failMerge loop.
// The repo side is the real remote trio; GitHub is faked at the GhRunner seam.

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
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

	// Simulate post-merge hygiene: the branch is gone from origin and the
	// stale remote-tracking ref is pruned.
	gitRun(t, admin, "push", "origin", "--delete", entry.Branch)
	gitRun(t, worktree, "fetch", "--prune", "origin")

	gh := &fakeGh{checks: ChecksGreen, prState: "MERGED"}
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

	gitRun(t, admin, "push", "origin", "--delete", entry.Branch)
	gitRun(t, worktree, "fetch", "--prune", "origin")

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
