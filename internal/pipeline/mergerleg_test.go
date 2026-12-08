package pipeline

// Tests for the merger leg (MAQ-320): a task can reach ready_to_merge with
// NO PR on record — the implementor left the diff uncommitted, or committed
// but never pushed/opened a PR. The merge processor materializes the
// missing artifact (commit → push → gh pr create → record URL) inside the
// claimed queue entry, so the three recurring manual rescues (MAQ-319,
// MAQ-293, MAQ-300) become a state transition. Only an EMPTY approval
// (nothing dirty, nothing ahead of base) parks needs-human, with a doctor
// card. DB-backed tests pair the disposable Postgres (testPool) with the
// real git remote trio; GitHub is faked at the PRCreator seam.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// seedReadyTaskNoPR is seedReadyTask's bare branch: ready_to_merge with a
// worktree and a ticket mapping, but NO pr_url — the artifact-less state
// this leg exists to heal.
func seedReadyTaskNoPR(t *testing.T, pool *pgxpool.Pool, worktree string) string {
	t.Helper()
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ($1, 'merge me bare', 'ready_to_merge', $2,
		        '{"ticket_issue_id":"issue-1"}'::jsonb)
	`, taskID, worktree)
	return taskID
}

// dropRemoteBranch simulates a branch that exists only locally (the
// implementor never pushed): origin's copy is deleted.
func dropRemoteBranch(t *testing.T, worktree, branch string) {
	t.Helper()
	gitRun(t, worktree, "push", "origin", "--delete", branch)
}

// taskPRURL reads the recorded pr_url (empty when NULL).
func taskPRURL(t *testing.T, pool *pgxpool.Pool, taskID string) string {
	t.Helper()
	var prURL *string
	if err := pool.QueryRow(context.Background(),
		`SELECT pr_url FROM tasks WHERE id = $1`, taskID).Scan(&prURL); err != nil {
		t.Fatalf("loading pr_url for %s: %v", taskID, err)
	}
	if prURL == nil {
		return ""
	}
	return *prURL
}

// mergerLegObservation returns the newest merger observation row, or "".
func mergerLegObservation(t *testing.T, pool *pgxpool.Pool, taskID string) string {
	t.Helper()
	var content string
	err := pool.QueryRow(context.Background(), `
		SELECT content FROM task_context
		WHERE task_id = $1 AND agent_id = 'merger'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&content)
	if err != nil {
		return ""
	}
	return content
}

// ---- AC 1+2 / "done with dirty worktree": approved-but-uncommitted ends merged ----

// The MAQ-319 incident shape: the implementor signaled done with a dirty
// worktree (5 files uncommitted), the reviewer approved the uncommitted
// diff, and the task sat ready_to_merge with pr_url NULL forever. With the
// merger leg the same shape ends MERGED with zero operator intervention:
// the enqueue pass enqueues the no-PR task, the drain claims it, the leg
// sweeps the working tree into a commit, pushes the never-pushed branch and
// opens the PR the merge machinery drives.
func TestMergerLeg_DirtyWorktreeEndsMerged(t *testing.T) {
	pool := testPool(t)
	admin, worktree := initRemoteTrio(t, "dirty")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	dropRemoteBranch(t, worktree, branch) // branch exists only locally

	// The uncommitted diff the reviewer approved.
	full := filepath.Join(worktree, "notes.md")
	if err := os.WriteFile(full, []byte("approved work"), 0644); err != nil {
		t.Fatal(err)
	}

	taskID := seedReadyTaskNoPR(t, pool, worktree)

	// Enqueue pass: no pr_url is no longer a disqualifier.
	n, err := RunMergeEnqueuePass(context.Background(), pool, MergeConfig{Mode: MergeModeGH})
	if err != nil || n != 1 {
		t.Fatalf("enqueue pass: n=%d err=%v, want 1 entry", n, err)
	}

	// The daemon drain (auto-merge) takes it from there. First pass: the
	// fake CI is pending — the flow materializes the PR and stops at the
	// gate, leaving the pushed branch intact for mid-flight assertions.
	gh := &fakeGh{checks: ChecksPending}
	processed, err := RunMergeDrainPass(context.Background(), pool,
		MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}, &fakeProvider{}, "team-1")
	if err != nil || !processed {
		t.Fatalf("drain pass 1: processed=%v err=%v", processed, err)
	}

	entry, err := db.LatestMergeEntryForTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("entry for %s: %v (%v)", taskID, entry, err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "pending" {
		t.Errorf("entry = %q after the CI-pending pass, want released to pending", got)
	}
	if url := taskPRURL(t, pool, taskID); url == "" {
		t.Error("pr_url not recorded — the materialized PR is unlinked")
	}
	if gh.createCalls != 1 || gh.probeCalls != 1 {
		t.Errorf("gh create/probe calls = %d/%d, want 1/1", gh.createCalls, gh.probeCalls)
	}
	if status, _ := taskRow(t, pool, taskID); status != "ready_to_merge" {
		t.Errorf("task = %s mid-flight, want still ready_to_merge (waiting on CI)", status)
	}
	// The swept file must be on the pushed branch — the uncommitted diff did
	// not vanish for being uncommitted. (The pushes are real git; only the
	// squash is faked.)
	gitRun(t, admin, "fetch", "origin")
	if got := gitRun(t, admin, "show", "origin/"+branch+":notes.md"); got != "approved work" {
		t.Errorf("origin/%s:notes.md = %q, want the swept content", branch, got)
	}
	// The sweep left the worktree clean and its commit message names the task.
	if dirty := gitRun(t, worktree, "status", "--porcelain"); dirty != "" {
		t.Errorf("worktree still dirty after the sweep: %q", dirty)
	}
	if msg := gitRun(t, worktree, "log", "-1", "--format=%s"); !strings.HasPrefix(msg, "maquinista: "+taskID) {
		t.Errorf("sweep commit subject = %q, want \"maquinista: %s …\"", msg, taskID)
	}

	// Second pass: CI green — the queued entry merges over the materialized PR.
	gh.checks = ChecksGreen
	if processed, err := RunMergeDrainPass(context.Background(), pool,
		MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}, &fakeProvider{}, "team-1"); err != nil || !processed {
		t.Fatalf("drain pass 2: processed=%v err=%v", processed, err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "merged" {
		t.Errorf("entry = %q, want merged (last observation: %s)", got, mergerLegObservation(t, pool, taskID))
	}
	status, prState := taskRow(t, pool, taskID)
	if status != "done" || prState != "merged" {
		t.Errorf("task = %s/%s, want done/merged", status, prState)
	}
}

// ---- "approve with zero commits": nothing to materialize parks with a doctor card ----

// A reviewer approved a diff that materialized nothing: clean worktree,
// zero commits ahead of base. No branch can be pushed, no PR opened — the
// leg parks needs-human instead of letting the task sit silently.
func TestMergerLeg_ApproveZeroCommitsParks(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "empty") // clean, zero commits ahead of main
	taskID := seedReadyTaskNoPR(t, pool, worktree)

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh} // approve-verb shape (auto-merge off)

	if err := RunMergeOnApprove(context.Background(), pool, cfg, &fakeProvider{}, "team-1", taskID); err != nil {
		t.Fatalf("RunMergeOnApprove: %v", err)
	}

	entry, err := db.LatestMergeEntryForTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("entry for %s: %v (%v)", taskID, entry, err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Errorf("entry = %q, want failed", got)
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Errorf("task = %s, want pending_approval (needs-human park, not a silent sit)", status)
	}
	if obs := mergerLegObservation(t, pool, taskID); !strings.Contains(obs, "doctor card") {
		t.Errorf("observation missing doctor card: %q", obs)
	}
	if gh.createCalls != 0 || gh.mergeCalls != 0 {
		t.Errorf("empty approval created %d PRs / merged %d times — must do neither", gh.createCalls, gh.mergeCalls)
	}
	if url := taskPRURL(t, pool, taskID); url != "" {
		t.Errorf("pr_url = %q, want still empty", url)
	}
}

// ---- "approve with local commits unpushed": pushed + PR'd, then merged ----

// The MAQ-46 NOPR poison shape: the worktree holds a local commit, the
// push/PR legs died, the merge queue insta-failed with "cannot resolve
// PR". The approve verb now rides the same leg: push, open the PR, merge.
func TestMergerLeg_UnpushedCommitsEndsMerged(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "unpushed")
	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	dropRemoteBranch(t, worktree, branch)
	gitCommitFile(t, worktree, "feature.txt", "local only")

	taskID := seedReadyTaskNoPR(t, pool, worktree)

	gh := &fakeGh{checks: ChecksGreen}
	if err := RunMergeOnApprove(context.Background(), pool,
		MergeConfig{Mode: MergeModeGH, Gh: gh}, &fakeProvider{}, "team-1", taskID); err != nil {
		t.Fatalf("RunMergeOnApprove: %v", err)
	}

	entry, err := db.LatestMergeEntryForTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("entry for %s: %v (%v)", taskID, entry, err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "merged" {
		t.Errorf("entry = %q, want merged (observation: %s)", got, mergerLegObservation(t, pool, taskID))
	}
	if status, prState := taskRow(t, pool, taskID); status != "done" || prState != "merged" {
		t.Errorf("task = %s/%s, want done/merged", status, prState)
	}
	if url := taskPRURL(t, pool, taskID); url == "" {
		t.Error("pr_url not recorded for the pushed branch's PR")
	}
	if gh.createCalls != 1 {
		t.Errorf("gh create calls = %d, want 1", gh.createCalls)
	}
}

// ---- idempotence: an already-open PR is adopted, not duplicated ----

func TestMergerLeg_AdoptsOpenPR(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "adopt")
	gitCommitFile(t, worktree, "handwork.txt", "PR opened by hand, never set-pr'd")
	taskID := seedReadyTaskNoPR(t, pool, worktree)

	gh := &fakeGh{checks: ChecksGreen, openPRURL: "https://github.com/maquinista-labs/maquinista/pull/77"}
	if err := RunMergeOnApprove(context.Background(), pool,
		MergeConfig{Mode: MergeModeGH, Gh: gh}, &fakeProvider{}, "team-1", taskID); err != nil {
		t.Fatalf("RunMergeOnApprove: %v", err)
	}

	if gh.createCalls != 0 {
		t.Errorf("gh create calls = %d, want 0 (existing PR must be adopted)", gh.createCalls)
	}
	if url := taskPRURL(t, pool, taskID); url != gh.openPRURL {
		t.Errorf("pr_url = %q, want adopted %q", url, gh.openPRURL)
	}
	entry, err := db.LatestMergeEntryForTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("entry for %s: %v (%v)", taskID, entry, err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "merged" {
		t.Errorf("entry = %q, want merged", got)
	}
}

// ---- safety net: an unreadable worktree parks instead of sitting ----

// With pr_url no longer required for enqueue, a vanished worktree can
// neither enqueue nor materialize — the enqueue pass parks it needs-human
// (guarded: the park fires once) instead of skipping it into the exact
// silent-sit MAQ-320 closes.
func TestMergerLeg_UnreadableWorktreeParks(t *testing.T) {
	pool := testPool(t)
	taskID := seedReadyTaskNoPR(t, pool, filepath.Join(t.TempDir(), "gone"))

	cfg := MergeConfig{Mode: MergeModeGH, Gh: &fakeGh{checks: ChecksGreen}}
	n, err := RunMergeEnqueuePass(context.Background(), pool, cfg)
	if err != nil {
		t.Fatalf("enqueue pass: %v", err)
	}
	if n != 0 {
		t.Errorf("enqueued %d entries for an unreadable worktree, want 0", n)
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Errorf("task = %s, want pending_approval", status)
	}
	if obs := mergerLegObservation(t, pool, taskID); !strings.Contains(obs, "unreadable") {
		t.Errorf("observation missing the unreadable-worktree reason: %q", obs)
	}

	// Second pass: the parked task is out of ready_to_merge — nothing re-fires.
	if n, err := RunMergeEnqueuePass(context.Background(), pool, cfg); err != nil || n != 0 {
		t.Fatalf("second pass: n=%d err=%v, want 0/nil", n, err)
	}
	if status, _ := taskRow(t, pool, taskID); status != "pending_approval" {
		t.Errorf("task = %s after second pass, want still pending_approval", status)
	}
}

// ---- infra failure: gh pr create failing fails the entry the standard way ----

func TestMergerLeg_CreateFailureFailsEntry(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "createfail")
	gitCommitFile(t, worktree, "thing.txt", "content")
	taskID := seedReadyTaskNoPR(t, pool, worktree)

	gh := &fakeGh{checks: ChecksGreen, createErr: fmt.Errorf("gh: HTTP 422 (must be a valid PR title)")}
	cfg := MergeConfig{Mode: MergeModeGH, Gh: gh}
	if err := RunMergeOnApprove(context.Background(), pool, cfg, &fakeProvider{}, "team-1", taskID); err != nil {
		t.Fatalf("RunMergeOnApprove: %v", err)
	}

	entry, err := db.LatestMergeEntryForTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("entry for %s: %v (%v)", taskID, entry, err)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Errorf("entry = %q, want failed", got)
	}
	// The task stays ready_to_merge — the work is done, only the machinery
	// failed; re-approve retries (failMerge contract).
	if status, _ := taskRow(t, pool, taskID); status != "ready_to_merge" {
		t.Errorf("task = %s, want ready_to_merge (re-approve retries)", status)
	}
	if url := taskPRURL(t, pool, taskID); url != "" {
		t.Errorf("pr_url = %q, want empty after the failed create", url)
	}
}

// ---- the minted PR obeys the repo's own PR contract ----

// AGENTS.md binds every PR opened in this repo — pipeline or human — to a
// title carrying the ticket issue key and a `## What?` / `## Why?` body.
// The merger leg mints the pipeline's first PRs, so its output is asserted
// against that contract directly (the fake's recorded title/body).
func TestMergerLeg_MintedPRFulfillsPRContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		title  string
		mapKey string
	}{
		// Key from the title's [MAQ-n] prefix fallback (no bridge row).
		{"title already carries the key", "[MAQ-320] Merger leg materializes the missing PR", ""},
		// Key from ticket_issue_map (keyless title, bridge wrote the row).
		{"title lacks the key", "Merger leg materializes the missing PR", "MAQ-320"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := testPool(t)
			_, worktree := initRemoteTrio(t, "contract")
			taskID := fmt.Sprintf("t-%d", nextTaskNum())
			execOK(t, pool, `
				INSERT INTO tasks (id, title, status, worktree_path, metadata)
				VALUES ($1, $2, 'ready_to_merge', $3, '{"ticket_issue_id":"issue-1"}'::jsonb)
			`, taskID, tc.title, worktree)
			if tc.mapKey != "" { // canonical source: the bridge's claim-time row
				execOK(t, pool, `
					INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
					VALUES ('issue-1', $1, 'team-1', $2)
				`, tc.mapKey, taskID)
			}
			gitCommitFile(t, worktree, "contract.txt", "work with no PR")

			gh := &fakeGh{checks: ChecksGreen}
			if err := RunMergeOnApprove(context.Background(), pool,
				MergeConfig{Mode: MergeModeGH, Gh: gh}, &fakeProvider{}, "team-1", taskID); err != nil {
				t.Fatalf("RunMergeOnApprove: %v", err)
			}
			if gh.createCalls != 1 {
				t.Fatalf("gh create calls = %d, want 1", gh.createCalls)
			}
			if !strings.Contains(gh.createdTitles[0], "MAQ-320") {
				t.Errorf("minted title %q carries no ticket issue key", gh.createdTitles[0])
			}
			body := gh.createdBodies[0]
			if !strings.Contains(body, "## What?") || !strings.Contains(body, "## Why?") {
				t.Errorf("minted body lacks the two contract sections:\n%s", body)
			}
			if !strings.Contains(body, "MAQ-320") {
				t.Errorf("minted body's Why cites no ticket issue:\n%s", body)
			}
		})
	}
}

// ---- the leg stays inert outside gh mode ----

func TestMergerLeg_InertInLocalMode(t *testing.T) {
	pool := testPool(t)
	_, worktree := initRemoteTrio(t, "localinert")
	taskID := seedReadyTaskNoPR(t, pool, worktree)

	n, err := RunMergeEnqueuePass(context.Background(), pool, MergeConfig{Mode: MergeModeLocal, Gh: &fakeGh{}})
	if err != nil || n != 0 {
		t.Fatalf("local-mode enqueue: n=%d err=%v, want 0/nil", n, err)
	}
	if status, _ := taskRow(t, pool, taskID); status != "ready_to_merge" {
		t.Errorf("local mode must not touch the task, got %s", status)
	}
	if _, err := git.CurrentBranch(worktree); err != nil { // worktree stays readable — only the pass is inert
		t.Errorf("worktree became unreadable: %v", err)
	}
}
