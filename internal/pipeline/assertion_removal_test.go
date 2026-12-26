package pipeline

// VG-4 (ADR-0031 D4) tests: a diff deleting assertions blocks the merge gate
// and leaves a structured reviewer note; a delete+re-add refactor passes; an
// explicit reviewer/human clear recorded for the commit unblocks the gate.

import (
	"context"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
	"github.com/maquinista-labs/maquinista/internal/verification"
)

const gateWitnessTest = `package main

import "testing"

func TestGateWitness(t *testing.T) {
	got := GateSym
	if got != "main" {
		t.Fatal("unexpected symbol")
	}
}
`

const gateWitnessRemovedTest = `package main

import "testing"

func TestGateWitness(t *testing.T) {
	t.Log("witness removed without replacement")
}
`

// TestRunMergeGate_AssertionRemovalBlocks (VG-4 AC1): deleting the only
// assertion from a test (while keeping the test green) must block the merge
// with the removed line named in the rejection context.
func TestRunMergeGate_AssertionRemovalBlocks(t *testing.T) {
	repo, base := gateRepoAtBase(t,
		map[string]string{
			"go.mod":         gateGoMod,
			"main.go":        gateMain,
			"witness_test.go": gateWitnessTest,
		},
		map[string]string{"witness_test.go": gateWitnessRemovedTest})

	passed, step, gateCmd, out, err := runMergeGate(context.Background(), repo, "HEAD", base)
	if err != nil {
		t.Fatalf("assertion removal must be a deterministic rejection, not infra: %v", err)
	}
	if passed {
		t.Fatal("branch deleting its only assertion passed the merge gate")
	}
	if step != assertionRemovalGateStep {
		t.Fatalf("failing step = %q, want %q", step, assertionRemovalGateStep)
	}
	if gateCmd != "assertion-removal scan" {
		t.Errorf("gate cmd = %q, want the assertion-removal scan", gateCmd)
	}
	for _, want := range []string{"witness_test.go:", "D4", "unexpected symbol"} {
		if !strings.Contains(out, want) {
			t.Errorf("removed-witness output %q missing %q", out, want)
		}
	}
	assertNoGateLeak(t, repo)
}

// TestAssertionRemovalClearUnblocks (VG-4 AC2/AC4): the note starts
// uncleared, an explicit reviewer/human clear for the commit unblocks it, and
// a clear for a different commit does not carry over.
func TestAssertionRemovalClearUnblocks(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "vg4clear"
	const sha = "1111111111111111111111111111111111111111"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ($1, 'vg4 clear', 'ready_to_merge', '', '{"ticket_issue_id":"uuid-vg4"}'::jsonb)
	`, taskID)

	note := assertionRemovalNote{
		Kind: assertionRemovalNoteKind,
		SHA:  sha,
		Removed: []verification.PatternHit{{
			Rule: "D4", File: "foo_test.go", Line: 7,
			Text: "assert.Equal(t, want, got)",
		}},
	}
	if err := insertAssertionRemovalNote(ctx, pool, taskID, note); err != nil {
		t.Fatalf("insert note: %v", err)
	}
	if assertionRemovalCleared(ctx, pool, taskID, sha) {
		t.Fatal("fresh removal note must not be cleared")
	}
	if got := assertionRemovalPromptSection(ctx, pool, taskID, ""); got != "" {
		t.Fatalf("prompt section without a worktree = %q, want empty", got)
	}

	if err := insertAssertionRemovalClear(ctx, pool, taskID, sha, "reviewer-vg4", "explicit clear"); err != nil {
		t.Fatalf("insert clear: %v", err)
	}
	if !assertionRemovalCleared(ctx, pool, taskID, sha) {
		t.Fatal("explicit clear did not unblock the commit")
	}
	if assertionRemovalCleared(ctx, pool, taskID, "2222222222222222222222222222222222222222") {
		t.Fatal("a clear for one commit must not clear another")
	}
}

// TestAssertionRemovalPromptSection (VG-4 AC1 note): the active note names
// the removed assertions in the reviewer prompt; a clear removes the section.
func TestAssertionRemovalPromptSection(t *testing.T) {
	pool := testPool(t)
	repo := initGateRepo(t, map[string]string{"go.mod": gateGoMod, "main.go": gateMain})
	sha := gitRun(t, repo, "rev-parse", "HEAD")
	const taskID = "vg4prompt"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ($1, 'vg4 prompt', 'review', $2, '{"ticket_issue_id":"uuid-vg4p"}'::jsonb)
	`, taskID, repo)

	note := assertionRemovalNote{
		Kind: assertionRemovalNoteKind,
		SHA:  sha,
		Removed: []verification.PatternHit{{
			Rule: "D4", File: "foo_test.go", Line: 7,
			Text: "assert.Equal(t, want, got)",
			Detail: "assertion/test witness removed without equivalent added coverage",
		}},
	}
	if err := insertAssertionRemovalNote(context.Background(), pool, taskID, note); err != nil {
		t.Fatalf("insert note: %v", err)
	}
	section := assertionRemovalPromptSection(context.Background(), pool, taskID, repo)
	for _, want := range []string{"ASSERTION-REMOVAL TRIPWIRE", "foo_test.go:7", "assert.Equal(t, want, got)"} {
		if !strings.Contains(section, want) {
			t.Errorf("reviewer note %q missing %q", section, want)
		}
	}

	if err := insertAssertionRemovalClear(context.Background(), pool, taskID, sha, "human", "approved"); err != nil {
		t.Fatalf("insert clear: %v", err)
	}
	if section := assertionRemovalPromptSection(context.Background(), pool, taskID, repo); section != "" {
		t.Fatalf("cleared removal still renders in prompt: %q", section)
	}
}

// TestParkGateFailure_AssertionRemovalRoutesToReview (VG-4 AC1/AC2): the D4
// hit fails the queue entry, records the structured note, and re-enters
// review (not the fixer) so a reviewer explicitly clears or rejects the
// deletion. No merger-authored request_changes verdict is written.
func TestParkGateFailure_AssertionRemovalRoutesToReview(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "vg4route"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata, review_rounds)
		VALUES ($1, 'vg4 route', 'ready_to_merge', '', '{"ticket_issue_id":"uuid-vg4r"}'::jsonb, 1)
	`, taskID)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, commit_sha)
		VALUES ($1, 'merger', 'vg4-branch', '', 'main', '3333333333333333333333333333333333333333')
	`, taskID)
	entry, err := db.GetPendingMergeEntryByTask(pool, taskID)
	if err != nil || entry == nil {
		t.Fatalf("seeding pending entry: %v (entry %v)", err, entry)
	}
	const out = "foo_test.go:7: [D4] assertion/test witness removed without equivalent added coverage — assert.Equal(t, want, got)"
	if err := parkGateFailure(ctx, pool, parkFanout{}, taskID, entry, assertionRemovalGateStep,
		"assertion-removal scan", out); err != nil {
		t.Fatalf("parkGateFailure: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "review" {
		t.Fatalf("status = %q, want review (D4 must attach its note to a reviewer)", got)
	}
	if got := entryStatus(t, pool, entry.ID); got != "failed" {
		t.Fatalf("entry = %q, want failed", got)
	}
	var noteCount int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_context WHERE task_id = $1 AND kind = $2`,
		taskID, assertionRemovalNoteKind).Scan(&noteCount); err != nil {
		t.Fatalf("note count: %v", err)
	}
	if noteCount != 1 {
		t.Fatalf("assertion-removal note rows = %d, want 1", noteCount)
	}
	var verdict int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_context WHERE task_id = $1 AND kind = 'verdict'`,
		taskID).Scan(&verdict); err != nil {
		t.Fatalf("verdict count: %v", err)
	}
	if verdict != 0 {
		t.Fatalf("D4 review route wrote %d merger verdict(s), want 0 (the reviewer decides)", verdict)
	}
}

// TestHumanApprovalForGatedSHA_StaleApprovalDoesNotClearLaterRemoval is the
// regression for a stale tasks.approved_by: an approval of an earlier head
// must not pre-clear a later commit that deletes an assertion. The gate must
// still block until the new removal earns its own reviewer/human clear.
func TestHumanApprovalForGatedSHA_StaleApprovalDoesNotClearLaterRemoval(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := initGateRepo(t, map[string]string{
		"go.mod":         gateGoMod,
		"main.go":        gateMain,
		"witness_test.go": gateWitnessTest,
	})
	base := gitRun(t, repo, "rev-parse", "HEAD")
	const taskID = "vg4stale"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, approved_by, approved_at, metadata)
		VALUES ($1, 'vg4 stale', 'ready_to_merge', $2, 'old-operator', NOW(), '{"ticket_issue_id":"uuid-vg4s"}'::jsonb)
	`, taskID, repo)
	if err := insertAssertionRemovalApproval(ctx, pool, taskID, base, "old-operator"); err != nil {
		t.Fatalf("insert approval: %v", err)
	}

	gitCommitFile(t, repo, "witness_test.go", gateWitnessRemovedTest)
	gatedSHA := gitRun(t, repo, "rev-parse", "HEAD")

	recordHumanApprovalForGatedSHA(ctx, pool, taskID, repo, base, gatedSHA)
	if assertionRemovalCleared(ctx, pool, taskID, gatedSHA) {
		t.Fatal("stale human approval cleared a later commit that deletes an assertion")
	}
}

// TestHumanApprovalForGatedSHA_CarriesAcrossHeadMoveWithoutNewRemoval: a
// rebase/merge-up between approval and gate may change the SHA, but it does
// not create a new removal. The approved removal stays cleared for the gated
// tree.
func TestHumanApprovalForGatedSHA_CarriesAcrossHeadMoveWithoutNewRemoval(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := initGateRepo(t, map[string]string{
		"go.mod":         gateGoMod,
		"main.go":        gateMain,
		"witness_test.go": gateWitnessTest,
	})
	base := gitRun(t, repo, "rev-parse", "HEAD")

	// The approval covers a head that already removed the witness.
	gitCommitFile(t, repo, "witness_test.go", gateWitnessRemovedTest)
	approvedSHA := gitRun(t, repo, "rev-parse", "HEAD")
	const taskID = "vg4carry"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ($1, 'vg4 carry', 'ready_to_merge', $2, '{"ticket_issue_id":"uuid-vg4c"}'::jsonb)
	`, taskID, repo)
	if err := insertAssertionRemovalApproval(ctx, pool, taskID, approvedSHA, "operator"); err != nil {
		t.Fatalf("insert approval: %v", err)
	}

	// A later non-witness commit moves the head without adding a removal.
	gitCommitFile(t, repo, "notes.txt", "unrelated\n")
	gatedSHA := gitRun(t, repo, "rev-parse", "HEAD")

	recordHumanApprovalForGatedSHA(ctx, pool, taskID, repo, base, gatedSHA)
	if !assertionRemovalCleared(ctx, pool, taskID, gatedSHA) {
		t.Fatal("approval did not carry across a head move that added no new witness removal")
	}
}

// TestProcessMergeGH_AssertionRemovalNoteUsesGatedSHAAfterRebase: the gate
// rebases the branch before scanning, so the in-memory enqueue pin is stale.
// The D4 note must be keyed to the pinned gated SHA, because that is the HEAD
// the reviewer prompt (and the clear lookup) reads.
func TestProcessMergeGH_AssertionRemovalNoteUsesGatedSHAAfterRebase(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	stubGateCmds(t)
	admin, worktree := initRemoteTrio(t, "d4rebase")

	// Main gains the witness the branch will later delete.
	gitCommitFile(t, admin, "go.mod", gateGoMod)
	gitCommitFile(t, admin, "main.go", gateMain)
	gitCommitFile(t, admin, "witness_test.go", gateWitnessTest)
	gitRun(t, admin, "push", "origin", "main")

	// Bring it onto the branch, then delete it there.
	gitRun(t, worktree, "fetch", "origin")
	gitRun(t, worktree, "merge", "--no-edit", "origin/main")
	gitCommitFile(t, worktree, "witness_test.go", gateWitnessRemovedTest)
	gitRun(t, worktree, "push", "origin", "HEAD")
	preRebase := gitRun(t, worktree, "rev-parse", "HEAD")

	// Move main again so the merge pass rebases the branch before the gate.
	gitCommitFile(t, admin, "later.txt", "base moved\n")
	gitRun(t, admin, "push", "origin", "main")

	entry := seedReadyTask(t, pool, worktree)
	// The enqueue-time pin predates the merge pass's rebase. Simulate that
	// stale in-memory/queue pin so the note must move to the gated SHA itself.
	execOK(t, pool, `UPDATE merge_queue SET commit_sha = $2 WHERE id = $1`, entry.ID, preRebase)
	entry.CommitSHA = &preRebase
	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}
	if err := ProcessMergeGH(ctx, pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if got := taskCol(t, pool, entry.TaskID, "status"); got != "review" {
		t.Fatalf("status = %q, want review (D4 must attach its note to a reviewer)", got)
	}
	if gh.mergeCalls != 0 {
		t.Errorf("gh merge calls = %d, want 0", gh.mergeCalls)
	}
	var gated string
	if err := pool.QueryRow(ctx,
		`SELECT coalesce(commit_sha, '') FROM merge_queue WHERE id = $1`, entry.ID).Scan(&gated); err != nil {
		t.Fatalf("reading gated sha: %v", err)
	}
	if gated == "" {
		t.Fatal("merge queue has no gated sha after the D4 block")
	}
	if gated == preRebase {
		t.Fatal("fixture did not rebase the branch before the gate")
	}
	note, err := latestAssertionRemovalNote(ctx, pool, entry.TaskID, gated)
	if err != nil {
		t.Fatalf("no D4 note keyed to gated SHA %s: %v", gated, err)
	}
	if note.SHA != gated {
		t.Errorf("note SHA = %q, want gated %q", note.SHA, gated)
	}
}

// TestHumanClear_OnlyRecordsActiveRemovalFinding (VG-5): a routine human
// approve of a head with no assertion-removal note must not manufacture a
// VG-4 clear row or bypass event. Once a note exists for that head, the same
// approval records the clear and its telemetry.
func TestHumanClear_OnlyRecordsActiveRemovalFinding(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	repo := initGateRepo(t, map[string]string{"go.mod": gateGoMod, "main.go": gateMain})
	sha := gitRun(t, repo, "rev-parse", "HEAD")
	const taskID = "vg4routine"
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ($1, 'vg4 routine', 'ready_to_merge', $2, '{"ticket_issue_id":"uuid-vg4n"}'::jsonb)
	`, taskID, repo)

	recordHumanAssertionRemovalClear(ctx, pool, taskID, "operator", "human approved the removed witnesses")
	if assertionRemovalCleared(ctx, pool, taskID, sha) {
		t.Fatal("routine approval with no removal note created a clear")
	}
	var events int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context WHERE task_id = $1 AND kind = 'gate_event'
	`, taskID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("gate_event rows = %d, want 0 for a routine approval", events)
	}

	note := assertionRemovalNote{
		Kind: assertionRemovalNoteKind,
		SHA:  sha,
		Removed: []verification.PatternHit{{
			Rule: "D4", File: "foo_test.go", Line: 7,
			Text: "assert.Equal(t, want, got)",
		}},
	}
	if err := insertAssertionRemovalNote(ctx, pool, taskID, note); err != nil {
		t.Fatalf("insert note: %v", err)
	}
	recordHumanAssertionRemovalClear(ctx, pool, taskID, "operator", "human approved the removed witnesses")
	if !assertionRemovalCleared(ctx, pool, taskID, sha) {
		t.Fatal("approval did not clear the active removal finding")
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context WHERE task_id = $1 AND kind = 'gate_event'
	`, taskID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("gate_event rows = %d, want 1 clear event for the active finding", events)
	}
}

// TestProcessMergeGH_PreApprovalClearRecordsBypass (VG-5): a human can approve
// ready_to_merge before any D4 block exists. The approval is carried to the
// gated SHA and lets the merge proceed, but there is no removal note for the
// clear-time recorder to key on. The clear must still be recorded when the
// merge actually bypasses the gate, or the report undercounts VG-4 bypasses.
func TestProcessMergeGH_PreApprovalClearRecordsBypass(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	stubGateCmds(t)
	admin, worktree := initRemoteTrio(t, "d4preapprove")

	gitCommitFile(t, admin, "go.mod", gateGoMod)
	gitCommitFile(t, admin, "main.go", gateMain)
	gitCommitFile(t, admin, "witness_test.go", gateWitnessTest)
	gitRun(t, admin, "push", "origin", "main")

	gitRun(t, worktree, "fetch", "origin")
	gitRun(t, worktree, "merge", "--no-edit", "origin/main")
	gitCommitFile(t, worktree, "witness_test.go", gateWitnessRemovedTest)
	gitRun(t, worktree, "push", "origin", "HEAD")
	approvedSHA := gitRun(t, worktree, "rev-parse", "HEAD")

	entry := seedReadyTask(t, pool, worktree)
	if err := insertAssertionRemovalApproval(ctx, pool, entry.TaskID, approvedSHA, "operator"); err != nil {
		t.Fatalf("insert approval: %v", err)
	}
	// No D4 note exists yet: the human approved before the gate blocked.
	if _, err := latestAssertionRemovalNote(ctx, pool, entry.TaskID, approvedSHA); err == nil {
		t.Fatal("fixture unexpectedly has a D4 note before the gate")
	}

	gh := &fakeGh{checks: ChecksGreen}
	cfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}
	if err := ProcessMergeGH(ctx, pool, cfg, &fakeProvider{}, "team-1", entry); err != nil {
		t.Fatal(err)
	}

	if got := taskCol(t, pool, entry.TaskID, "status"); got != "done" {
		t.Fatalf("status = %q, want done (the carried approval must unblock the merge)", got)
	}
	if gh.mergeCalls != 1 {
		t.Fatalf("gh merge calls = %d, want 1", gh.mergeCalls)
	}
	var content string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'gate_event'
		  AND content LIKE '%"gate":"' || $2 || '"%'
		  AND content LIKE '%"outcome":"' || $3 || '"%'
		  AND content LIKE '%"sha":"' || $4 || '"%'
		ORDER BY id DESC LIMIT 1
	`, entry.TaskID, assertionRemovalGateStep, telemetry.OutcomeClear, approvedSHA).Scan(&content); err != nil {
		t.Fatalf("no VG-4 clear event for the bypassed gated SHA: %v", err)
	}
	for _, want := range []string{
		`"gate":"` + assertionRemovalGateStep + `"`,
		`"outcome":"` + telemetry.OutcomeClear + `"`,
		`"sha":"` + approvedSHA + `"`,
	} {
		if !strings.Contains(content, want) {
			t.Errorf("clear gate_event = %q, missing %q", content, want)
		}
	}
}
