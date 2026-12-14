package pipeline

// ADR-0016 decision 5 / R-05: the merge queue must never enqueue a merge whose
// task worktree belongs to a different repo than the task's PR. These tests
// exercise both enqueue doors (the periodic pass and the approve verb) with a
// real worktree plus a fake GhRunner; the actual rebase/merge is out of scope.

import (
	"context"
	"strings"
	"testing"
)

// setOriginURL points a fixture worktree's origin at a GitHub-style URL. The
// mismatch tests stop at the guard, so they never need that URL to be
// fetchable.
func setOriginURL(t *testing.T, worktree, githubURL string) {
	t.Helper()
	gitRun(t, worktree, "remote", "set-url", "origin", githubURL)
}

func TestMergeRepoMismatch_IdentityComparison(t *testing.T) {
	cases := []struct {
		name     string
		origin   string
		prURL    string
		mismatch bool
	}{
		{"same https", "https://github.com/acme/same.git", "https://github.com/acme/same/pull/7", false},
		{"same ssh vs https", "git@github.com:acme/same.git", "https://github.com/acme/same/pull/7", false},
		{"case insensitive", "https://github.com/Acme/Same.git", "https://github.com/acme/same/pull/7", false},
		{"different repo", "https://github.com/acme/wrong.git", "https://github.com/acme/same/pull/7", true},
		{"different owner", "https://github.com/other/same.git", "https://github.com/acme/same/pull/7", true},
		{"local origin has no repo identity", "/tmp/acme/same", "https://github.com/acme/same/pull/7", false},
		{"local file origin", "file:///tmp/acme/same", "https://github.com/acme/same/pull/7", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			worktree := t.TempDir()
			gitRun(t, worktree, "init")
			gitRun(t, worktree, "remote", "add", "origin", tc.origin)
			_, _, _, got := mergeRepoMismatch(worktree, tc.prURL)
			if got != tc.mismatch {
				t.Errorf("mergeRepoMismatch(%q, %q) mismatch = %v, want %v", tc.origin, tc.prURL, got, tc.mismatch)
			}
		})
	}
}

// The periodic enqueue pass is the primary door: a mismatch parks
// pending_approval with an observation naming BOTH URLs and creates no queue
// entry.
func TestMergeEnqueuePass_RepoMismatchParks(t *testing.T) {
	t.Setenv("MAQUINISTA_MERGE_RETRY_COOLDOWN", "")
	t.Setenv("MAQUINISTA_MERGE_FAILS_MAX", "")
	pool := testPool(t)
	ctx := context.Background()

	_, worktree := initRemoteTrio(t, "repomismatch")
	const githubURL = "https://github.com/acme/wrong.git"
	const prURL = "https://github.com/acme/right/pull/97"
	setOriginURL(t, worktree, githubURL)
	taskID := seedQueuedTask(t, pool, worktree, prURL)

	n, err := RunMergeEnqueuePass(ctx, pool, MergeConfig{Mode: MergeModeGH})
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("enqueued %d entries for a repo-mismatched merge, want 0", n)
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Fatalf("task status = %q, want pending_approval", status)
	}
	var live int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM merge_queue WHERE task_id = $1`, taskID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("merge_queue rows = %d, want 0 (nothing may be enqueued)", live)
	}

	var obs string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND agent_id = 'merger' AND kind = 'observation'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&obs); err != nil {
		t.Fatalf("reading mismatch observation: %v", err)
	}
	for _, want := range []string{githubURL, prURL, "acme/wrong", "acme/right", "different repos"} {
		if !strings.Contains(obs, want) {
			t.Errorf("observation %q missing %q (must name both URLs)", obs, want)
		}
	}
}

// The approve verb's demand-enqueue is the other door and obeys the same
// guard: no entry exists yet, so the mismatch must park before enqueue.
func TestRunMergeOnApprove_RepoMismatchParks(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	_, worktree := initRemoteTrio(t, "repomismatchapprove")
	const githubURL = "https://github.com/acme/wrong.git"
	const prURL = "https://github.com/acme/right/pull/96"
	setOriginURL(t, worktree, githubURL)
	taskID := seedQueuedTask(t, pool, worktree, prURL)

	gh := &fakeGh{checks: ChecksGreen}
	err := RunMergeOnApprove(ctx, pool, MergeConfig{Mode: MergeModeGH, Gh: gh}, &fakeProvider{}, "team-1", taskID)
	if err != nil {
		t.Fatal(err)
	}
	if gh.mergeCalls != 0 {
		t.Errorf("merge fired %d times for a repo-mismatched task, want 0", gh.mergeCalls)
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Fatalf("task status = %q, want pending_approval", status)
	}
	var live int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM merge_queue WHERE task_id = $1`, taskID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("merge_queue rows = %d, want 0 (approve must not enqueue)", live)
	}
	var obs string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND agent_id = 'merger' AND kind = 'observation'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&obs); err != nil {
		t.Fatalf("reading mismatch observation: %v", err)
	}
	if !strings.Contains(obs, githubURL) || !strings.Contains(obs, prURL) {
		t.Errorf("observation %q must name both %q and %q", obs, githubURL, prURL)
	}
}
