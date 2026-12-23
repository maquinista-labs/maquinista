package pipeline

// MAQ-362: the host compile gate that runs before a reviewer leg is spawned.
// These tests use the REAL Go toolchain (the tiny stdlib-only gate fixtures
// from mergegate_test.go) because the acceptance is about a branch that does
// not compile never reaching the reviewer.

import (
	"context"
	"strings"
	"testing"
)

func TestPreReviewGate_RedBranchReturnsToImplementorWithoutReviewRound(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	admin, worktree := initRemoteTrio(t, "prered")
	branch := "t-prered/feature"

	gitCommitFile(t, worktree, "go.mod", gateGoMod)
	gitCommitFile(t, worktree, "main.go", gateMain)
	gitCommitFile(t, worktree, "dup.go", gateDup)
	gitRun(t, worktree, "push", "origin", branch)

	const taskID = "t-prered"
	seedReviewTask(t, pool, taskID, "uuid-prered", worktree)
	execOK(t, pool, `INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('delegated-owner', 's', 'w')`)
	execOK(t, pool, `UPDATE tasks SET review_rounds = 2, owner_agent_id = 'delegated-owner' WHERE id = $1`, taskID)

	if err := preReviewGatePass(ctx, pool); err != nil {
		t.Fatalf("preReviewGatePass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "ready" {
		t.Fatalf("status = %q, want ready (back to implementation, never the reviewer)", got)
	}
	// MAQ-449: DispatchOne skips ready rows with a live owner, so the
	// requeue must end the delegated owner round with the execution lease.
	if got := taskCol(t, pool, taskID, "COALESCE(owner_agent_id, '')"); got != "" {
		t.Errorf("owner_agent_id = %q after requeue, want cleared", got)
	}
	if got := taskCol(t, pool, taskID, "review_rounds"); got != "2" {
		t.Errorf("review_rounds = %s, want 2 (a compile failure must not consume a review round)", got)
	}
	if n := count(t, pool, `SELECT count(*) FROM agents WHERE task_id = $1 AND role = 'reviewer'`, taskID); n != 0 {
		t.Errorf("spawned %d reviewer(s) for a red tree, want 0", n)
	}
	obs := taskContextTexts(t, pool, taskID, preReviewGateActor)
	found := false
	for _, o := range obs {
		if strings.Contains(o, "build failed") && strings.Contains(o, "go build ./...") && strings.Contains(o, "redeclared") {
			found = true
		}
	}
	if !found {
		t.Errorf("no pre-review observation carrying the compiler output, got %q", obs)
	}
	texts := pipelineNotifyTextsPool(t, pool)
	found = false
	for _, text := range texts {
		if strings.Contains(text, "Sent back to the implementor") &&
			strings.Contains(text, "no review round was consumed") &&
			strings.Contains(text, "redeclared") {
			found = true
		}
	}
	if !found {
		t.Errorf("no notification carrying the build output, got %q", texts)
	}
	assertNoGateLeak(t, admin)
}

func TestPreReviewGate_VetFailureReturnsToImplementor(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	_, worktree := initRemoteTrio(t, "prevet")
	branch := "t-prevet/feature"

	gitCommitFile(t, worktree, "go.mod", gateGoMod)
	gitCommitFile(t, worktree, "main.go", "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Printf(\"%d\\n\", \"not an int\") }\n")
	gitRun(t, worktree, "push", "origin", branch)

	const taskID = "t-prevet"
	seedReviewTask(t, pool, taskID, "uuid-prevet", worktree)

	if err := preReviewGatePass(ctx, pool); err != nil {
		t.Fatalf("preReviewGatePass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "ready" {
		t.Fatalf("status = %q, want ready after a vet failure", got)
	}
	obs := strings.Join(taskContextTexts(t, pool, taskID, preReviewGateActor), "\n")
	if !strings.Contains(obs, "vet failed") || !strings.Contains(obs, "go vet ./...") || !strings.Contains(obs, "Printf") {
		t.Errorf("vet observation missing command/output: %q", obs)
	}
}

func TestPreReviewGate_GreenBranchStaysInReviewAndIsNotRebuilt(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	_, worktree := initRemoteTrio(t, "pregreen")
	branch := "t-pregreen/feature"

	gitCommitFile(t, worktree, "go.mod", gateGoMod)
	gitCommitFile(t, worktree, "main.go", gateMain)
	gitCommitFile(t, worktree, "clean.go", gateClean)
	gitRun(t, worktree, "push", "origin", branch)

	const taskID = "t-pregreen"
	seedReviewTask(t, pool, taskID, "uuid-pregreen", worktree)

	if err := preReviewGatePass(ctx, pool); err != nil {
		t.Fatalf("preReviewGatePass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "review" {
		t.Fatalf("status = %q, want review (dispatch spawns the reviewer)", got)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context WHERE task_id = $1 AND kind = 'observation' AND content LIKE $2`, taskID, preReviewGatePassPrefix+"%"); n != 1 {
		t.Fatalf("pass markers = %d, want 1", n)
	}

	// A dispatch retry on the next tick must reuse the pass for this SHA,
	// not recompile it. Break the toolchain to prove the second pass skips.
	old := buildGateCmd
	buildGateCmd = []string{"definitely-not-go-anywhere"}
	defer func() { buildGateCmd = old }()
	if err := preReviewGatePass(ctx, pool); err != nil {
		t.Fatalf("second preReviewGatePass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "review" {
		t.Errorf("status = %q, want review (already-passed SHA must not re-run the gate)", got)
	}
}

func TestPreReviewGate_InfraFailureParksWithoutCodeVerdict(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	_, worktree := initRemoteTrio(t, "preinfra")
	branch := "t-preinfra/feature"

	gitCommitFile(t, worktree, "go.mod", gateGoMod)
	gitCommitFile(t, worktree, "main.go", gateMain)
	gitRun(t, worktree, "push", "origin", branch)

	const taskID = "t-preinfra"
	seedReviewTask(t, pool, taskID, "uuid-preinfra", worktree)

	old := buildGateCmd
	buildGateCmd = []string{"definitely-not-go-anywhere"}
	defer func() { buildGateCmd = old }()

	if err := preReviewGatePass(ctx, pool); err != nil {
		t.Fatalf("preReviewGatePass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "status"); got == "ready" || got == "changes_requested" {
		t.Fatalf("status = %q, want an infra park (never a code rejection)", got)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
		t.Errorf("status = %q, want pending_approval", got)
	}
	obs := strings.Join(taskContextTexts(t, pool, taskID, preReviewGateActor), "\n")
	if !strings.Contains(obs, preReviewGateInfraPrefix) || !strings.Contains(obs, "not a code rejection") {
		t.Errorf("infra observation missing: %q", obs)
	}
	if strings.Contains(obs, "does not compile") {
		t.Errorf("infra failure was recorded as a compile rejection: %q", obs)
	}
}
