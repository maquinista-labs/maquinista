package pipeline

// Work-plane outbox drainer tests (MAQ-320). Each scenario drives
// runIntent directly against a disposable Postgres (testPool) with the gh
// side faked at the GhRunner seam (fakeGh, merge_test.go pattern) — no gh
// exec in tests. The worktree is a real temp git repo (house pattern: the
// merge tests run actual git machinery); branch resolution is the
// idempotency key (D1 — no maq/<taskID> convention).

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// seedOutboxWorktree creates a temp git repo with an origin remote, main
// pushed, and a task branch one commit ahead so git.CurrentBranch resolves
// deterministically AND the MAQ-350 delivery gate sees a real artifact.
func seedOutboxWorktree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	dir := filepath.Join(root, "work")
	runIn := func(in string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", in}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v: %s", args, in, err, out)
		}
	}
	runIn(root, "init", "--bare", "-b", "main", origin)
	runIn(root, "init", "-b", "main", dir)
	runIn(dir, "config", "user.email", "test@maquinista")
	runIn(dir, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("outbox\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	runIn(dir, "add", ".")
	runIn(dir, "commit", "-m", "init")
	runIn(dir, "remote", "add", "origin", origin)
	runIn(dir, "push", "-u", "origin", "main")
	runIn(dir, "checkout", "-b", "feat/outbox-task")
	if err := os.WriteFile(filepath.Join(dir, "task.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatalf("write task: %v", err)
	}
	runIn(dir, "add", ".")
	runIn(dir, "commit", "-m", "task work")
	runIn(dir, "push", "-u", "origin", "feat/outbox-task")
	return dir
}

// claimOne claims the single pending intent for taskID and returns it.
func claimOne(t *testing.T, pool *pgxpool.Pool, taskID string) db.OutboxIntent {
	t.Helper()
	intents, err := db.ClaimOutboxIntents(context.Background(), pool, 1)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	for _, it := range intents {
		if it.TaskID == taskID {
			return it
		}
	}
	t.Fatalf("no claimed intent for task %s", taskID)
	return db.OutboxIntent{}
}

func intentStatus(t *testing.T, pool *pgxpool.Pool, id int64) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(context.Background(),
		`SELECT status FROM task_outbox WHERE id=$1`, id).Scan(&s); err != nil {
		t.Fatalf("intent status: %v", err)
	}
	return s
}

// TestOutbox_StaleIntent_NoSideEffects: an intent whose task already moved
// on (status != ready_to_merge, or a PR URL already recorded) is completed
// WITHOUT touching the task or calling gh.
func TestOutbox_StaleIntent_NoSideEffects(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// Case A: task left ready_to_merge (parked by a human).
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-stale-a', 'stale a', 'pending_approval', '')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-stale-a', 'open_pr')`)

	// Case B: task still ready_to_merge but a PR URL is already recorded
	// (a previous attempt got the PR and died before completing).
	execOK(t, pool, `INSERT INTO tasks (id, title, status, pr_url, pr_state)
		VALUES ('ob-stale-b', 'stale b', 'ready_to_merge', 'https://github.com/o/r/pull/1', 'open')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-stale-b', 'open_pr')`)

	gh := &fakeGh{prURL: "https://github.com/o/r/pull/99"}
	cfg := DefaultOutboxConfig()
	for _, taskID := range []string{"ob-stale-a", "ob-stale-b"} {
		it := claimOne(t, pool, taskID)
		if err := runIntent(ctx, pool, gh, cfg, it); err != nil {
			t.Fatalf("runIntent %s: %v", taskID, err)
		}
		if s := intentStatus(t, pool, it.ID); s != "done" {
			t.Fatalf("%s: intent status = %s, want done", taskID, s)
		}
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on stale intents, want 0", gh.prCreateCalls)
	}
	var statusB string
	if err := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='ob-stale-b'`).Scan(&statusB); err != nil {
		t.Fatalf("task b: %v", err)
	}
	if statusB != "ready_to_merge" {
		t.Fatalf("task b status = %s, want untouched ready_to_merge", statusB)
	}
}

// TestOutbox_AdoptPath: the head branch already has an open PR — the
// drainer adopts it (no create), records pr_url KEEPING ready_to_merge
// (the same state-awareness tasks.SetPRUrl has had since MAQ-325, PR #117
// on main; MAQ-326 finding B brings the drainer's inline replica to full
// parity, removing the review-flip divergence), notes "PR linked" on the
// Pipeline topic, and completes the intent.
func TestOutbox_AdoptPath(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-adopt', 'adopt me', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-adopt', 'open_pr')`)

	gh := &fakeGh{prURL: "https://github.com/o/r/pull/7"} // PRExistsForHead finds it
	it := claimOne(t, pool, "ob-adopt")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}

	var prURL, prState, status string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(pr_url,''), COALESCE(pr_state,''), status FROM tasks WHERE id='ob-adopt'`).
		Scan(&prURL, &prState, &status); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != "https://github.com/o/r/pull/7" || prState != "open" || status != "ready_to_merge" {
		t.Fatalf("task after adopt: pr_url=%q pr_state=%q status=%q", prURL, prState, status)
	}
	var text string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'ob-adopt'`, NotifyAgentID).
		Scan(&text); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if !strings.Contains(text, "PR linked") || !strings.Contains(text, "ready_to_merge kept") {
		t.Fatalf("note text = %q, want the PR-linked kept-ready wording", text)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on adopt path, want 0", gh.prCreateCalls)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done", s)
	}
}

// TestOutbox_CreatePath: no PR exists for the head branch — the drainer
// creates one on that branch (the idempotency key) and records it, keeping
// the task in ready_to_merge (MAQ-326 finding B: the inline SetPRUrl
// replica no longer downgrades an already-approved task to review).
func TestOutbox_CreatePath(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-create', 'create me', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-create', 'open_pr')`)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/8"} // PRExistsForHead finds none; PRCreate succeeds
	it := claimOne(t, pool, "ob-create")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}

	if gh.prCreateCalls != 1 {
		t.Fatalf("PRCreate calls = %d, want 1", gh.prCreateCalls)
	}
	if len(gh.createdPRs) != 1 || gh.createdPRs[0] != "feat/outbox-task" {
		t.Fatalf("created heads = %v, want [feat/outbox-task]", gh.createdPRs)
	}
	var prURL, status string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(pr_url,''), status FROM tasks WHERE id='ob-create'`).
		Scan(&prURL, &status); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != "https://github.com/o/r/pull/8" || status != "ready_to_merge" {
		t.Fatalf("task after create: pr_url=%q status=%q", prURL, status)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done", s)
	}
}

// TestOutbox_FailThenCap: each failure re-parks the intent with attempts+1;
// once the attempt cap is spent the task is parked pending_approval with the
// reason recorded in task_context and the intent terminalised (done).
func TestOutbox_FailThenCap(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	// Empty worktree_path → openPRForTask fails as an execution failure
	// (attempts path), no git machinery needed.
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-cap', 'caps out', 'ready_to_merge', '')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, attempts) VALUES ('ob-cap', 'open_pr', 0)`)

	gh := &fakeGh{}
	cfg := DefaultOutboxConfig()
	cfg.MaxAttempts = 1 // cap after one retry: attempts 1 → retry, 2 → park

	// Round 1: fail → attempts=1 ≤ cap → intent re-parked pending.
	it := claimOne(t, pool, "ob-cap")
	if err := runIntent(ctx, pool, gh, cfg, it); err != nil {
		t.Fatalf("runIntent round 1: %v", err)
	}
	if s := intentStatus(t, pool, it.ID); s != "pending" {
		t.Fatalf("round 1: intent status = %s, want pending (re-parked)", s)
	}
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT attempts FROM task_outbox WHERE id=$1`, it.ID).Scan(&attempts); err != nil {
		t.Fatalf("attempts: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}

	// Round 2: fail → attempts=2 > cap → park + terminalise.
	it2 := claimOne(t, pool, "ob-cap")
	if err := runIntent(ctx, pool, gh, cfg, it2); err != nil {
		t.Fatalf("runIntent round 2: %v", err)
	}
	if s := intentStatus(t, pool, it2.ID); s != "done" {
		t.Fatalf("round 2: intent status = %s, want done (terminal)", s)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='ob-cap'`).Scan(&status); err != nil {
		t.Fatalf("task: %v", err)
	}
	if status != "pending_approval" {
		t.Fatalf("task status = %s, want pending_approval (parked on cap)", status)
	}
	var reason string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id='ob-cap' AND kind='verdict' AND content LIKE 'outbox: open_pr failed%'`).
		Scan(&reason); err != nil {
		t.Fatalf("park reason missing from task_context: %v", err)
	}
	if !strings.Contains(reason, "after 2 attempts") {
		t.Fatalf("park reason = %q, want it to name the attempt count", reason)
	}
}


// seedOutboxEmptyWorktree is seedOutboxWorktree with the task branch parked
// exactly on origin/main: zero commits/files delivered. The MAQ-350 gate
// refuses it, which is the MAQ-361 no-artifact shape.
func seedOutboxEmptyWorktree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	dir := filepath.Join(root, "work")
	runIn := func(in string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", in}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v: %s", args, in, err, out)
		}
	}
	runIn(root, "init", "--bare", "-b", "main", origin)
	runIn(root, "init", "-b", "main", dir)
	runIn(dir, "config", "user.email", "test@maquinista")
	runIn(dir, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("outbox\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	runIn(dir, "add", ".")
	runIn(dir, "commit", "-m", "init")
	runIn(dir, "remote", "add", "origin", origin)
	runIn(dir, "push", "-u", "origin", "main")
	// The task branch exists but carries no work past origin/main.
	runIn(dir, "checkout", "-b", "feat/outbox-task")
	return dir
}

// TestOutbox_NothingDelivered_Redispatches pins the MAQ-361 class fix: an
// approved task whose open_pr intent cannot pass the delivery gate is not a
// verdict on a mergeable round — it goes back to 'ready' for a fresh
// implementor (re-dispatch), instead of retrying gh and parking needs-human.
func TestOutbox_NothingDelivered_Redispatches(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxEmptyWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ('ob-nodeliver', '[MAQ-361] no artifact', 'ready_to_merge', $1,
		        '{"ticket_issue_id":"uuid-361"}'::jsonb)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-nodeliver', 'open_pr')`)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/361"}
	it := claimOne(t, pool, "ob-nodeliver")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on an empty branch, want 0", gh.prCreateCalls)
	}

	var status, prURL, claimed string
	if err := pool.QueryRow(ctx, `
		SELECT status, COALESCE(pr_url, ''), COALESCE(claimed_by, '')
		FROM tasks WHERE id='ob-nodeliver'`).Scan(&status, &prURL, &claimed); err != nil {
		t.Fatalf("task: %v", err)
	}
	if status != "ready" || prURL != "" || claimed != "" {
		t.Fatalf("task after re-dispatch = (status %q, pr %q, claimed %q), want (ready, '', '')", status, prURL, claimed)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done", s)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='ob-nodeliver' AND kind='observation'
		  AND content LIKE 'pipeline: no delivered artifact%'`); n != 1 {
		t.Fatalf("re-dispatch observations = %d, want 1", n)
	}
	var note string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'ob-nodeliver'`, NotifyAgentID).Scan(&note); err != nil {
		t.Fatalf("notify: %v", err)
	}
	if !strings.Contains(note, "no delivered artifact") || !strings.Contains(note, "fresh attempt") {
		t.Fatalf("notify = %q, want the re-dispatch wording", note)
	}
}

// TestOutbox_NothingDelivered_RepeatedParks: after the re-dispatch budget
// is spent, another empty approval parks needs-human instead of looping.
func TestOutbox_NothingDelivered_RepeatedParks(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxEmptyWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-nodeliver-cap', 'repeat empty', 'ready_to_merge', $1)`, worktree)
	for i := 0; i < noArtifactRedispatchCap; i++ {
		execOK(t, pool, `INSERT INTO task_context (task_id, kind, content)
			VALUES ('ob-nodeliver-cap', 'observation', 'pipeline: no delivered artifact: prior')`)
	}
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-nodeliver-cap', 'open_pr')`)

	it := claimOne(t, pool, "ob-nodeliver-cap")
	if err := runIntent(ctx, pool, &fakeGh{}, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if got := taskCol(t, pool, "ob-nodeliver-cap", "status"); got != "pending_approval" {
		t.Fatalf("status = %q, want pending_approval after the re-dispatch cap", got)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='ob-nodeliver-cap' AND kind='verdict'
		  AND content LIKE 'VERDICT: request_changes%'`); n != 1 {
		t.Fatalf("cap verdict rows = %d, want 1", n)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done", s)
	}
}

// seedGuestTask seeds a task still CLAIMED by its VM implementor — the
// guest_open_pr stale-guard contract's precondition (any status, PR empty).
func seedGuestTask(t *testing.T, pool *pgxpool.Pool, taskID, status string) {
	t.Helper()
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ($1, 'guest '||$1, $2, $3)`, taskID, status, seedOutboxWorktree(t))
}

// TestOutbox_GuestOpenPR_CreatesWithoutStatusFlip (MAQ-303): a claimed
// task's guest_open_pr intent opens the PR host-side, records the url
// WITHOUT flipping status (a claimed task surfacing as 'review' would let
// the dispatch pass mint a reviewer against a working implementor), and
// completes the intent.
func TestOutbox_GuestOpenPR_CreatesWithoutStatusFlip(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedGuestTask(t, pool, "ob-guest-1", "claimed")
	payload, _ := json.Marshal(db.GuestPROptions{Title: "Custom guest title", Body: "Guest body"})
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind, payload)
		VALUES ('ob-guest-1', 'guest_open_pr', $1)`, payload)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/77"}
	it := claimOne(t, pool, "ob-guest-1")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done", s)
	}
	var status, prURL string
	if err := pool.QueryRow(ctx,
		`SELECT status, pr_url FROM tasks WHERE id='ob-guest-1'`).Scan(&status, &prURL); err != nil {
		t.Fatalf("task: %v", err)
	}
	if status != "claimed" {
		t.Fatalf("task status = %s, want claimed (no flip)", status)
	}
	if prURL != "https://github.com/o/r/pull/77" {
		t.Fatalf("pr_url = %q, want created url", prURL)
	}
	if gh.prCreateCalls != 1 || len(gh.createdPRs) != 1 || gh.createdPRs[0] != "feat/outbox-task" {
		t.Fatalf("gh calls = %d %v, want one create on the worktree's branch", gh.prCreateCalls, gh.createdPRs)
	}
}

// TestOutbox_OpenPR_RefusesNothingDelivered (MAQ-350): the outbox is the
// other door that opens a PR. A branch with no commits past origin/main
// must fail BEFORE gh create/adopt, leaving the task's state untouched.
func TestOutbox_OpenPR_RefusesNothingDelivered(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	// Publish a second branch rooted exactly at origin/main: zero delivered
	// commits, the exact MAQ-350 shape. A fresh branch avoids the
	// reset+force-push dance (and its stale remote-tracking-ref edge): the
	// empty tip exists on the remote the moment it is pushed.
	for _, args := range [][]string{
		{"checkout", "-b", "empty/outbox-task", "origin/main"},
		{"push", "-u", "origin", "empty/outbox-task"},
	} {
		cmd := exec.Command("git", append([]string{"-C", worktree}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-empty', 'empty delivery', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-empty', 'open_pr')`)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/404"}
	it := claimOne(t, pool, "ob-empty")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on an empty branch, want 0", gh.prCreateCalls)
	}
	var status, prURL string
	if err := pool.QueryRow(ctx,
		`SELECT status, COALESCE(pr_url, '') FROM tasks WHERE id='ob-empty'`).
		Scan(&status, &prURL); err != nil {
		t.Fatal(err)
	}
	if status != "ready_to_merge" || prURL != "" {
		t.Fatalf("task after refusal: status=%q pr_url=%q, want ready_to_merge/NULL", status, prURL)
	}
	if s := intentStatus(t, pool, it.ID); s != "pending" {
		t.Fatalf("intent status = %s, want pending (retryable, not completed)", s)
	}
}

// TestOutbox_GuestOpenPR_AdoptFirst — a retried guest intent (or one racing
// the agent's own delivery) must adopt the existing PR by head branch
// before creating a second one.
func TestOutbox_GuestOpenPR_AdoptFirst(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedGuestTask(t, pool, "ob-guest-2", "claimed")
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-guest-2', 'guest_open_pr')`)

	gh := &fakeGh{prURL: "https://github.com/o/r/pull/7"} // PRExistsForHead finds it
	it := claimOne(t, pool, "ob-guest-2")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	var prURL string
	if err := pool.QueryRow(ctx,
		`SELECT pr_url FROM tasks WHERE id='ob-guest-2'`).Scan(&prURL); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != "https://github.com/o/r/pull/7" {
		t.Fatalf("pr_url = %q, want adopted url", prURL)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on adopt path, want 0", gh.prCreateCalls)
	}
}

// TestOutbox_GuestOpenPR_StaleGuards — task gone or PR already recorded:
// complete the intent untouched (any task status is legitimate for the
// guest kind — the requesting agent still holds the claim).
func TestOutbox_GuestOpenPR_StaleGuards(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// Gone: FK prevents orphan task_outbox rows surviving a delete, so the
	// gone-case guard protects the read error path only — exercise the
	// already-recorded case (review status, pr set).
	seedGuestTask(t, pool, "ob-guest-3", "review")
	execOK(t, pool, `UPDATE tasks SET pr_url='https://github.com/o/r/pull/3' WHERE id='ob-guest-3'`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-guest-3', 'guest_open_pr')`)

	gh := &fakeGh{}
	it := claimOne(t, pool, "ob-guest-3")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done (stale)", s)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on stale intent, want 0", gh.prCreateCalls)
	}
	var prURL string
	if err := pool.QueryRow(ctx,
		`SELECT pr_url FROM tasks WHERE id='ob-guest-3'`).Scan(&prURL); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != "https://github.com/o/r/pull/3" {
		t.Fatalf("pr_url = %q, want untouched", prURL)
	}
}

// TestOutbox_AdoptByKey: the task's head branch has NO PR, but an open PR
// carrying the task's ticket key does — a role opened it from its own
// branch name (the MAQ-318 incident: the healer's maq293-orphan-sweep
// against task branch maq293). The drainer adopts it instead of creating a
// duplicate, records pr_url keeping ready_to_merge (MAQ-326: state-aware
// record), and completes the intent.
func TestOutbox_AdoptByKey(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t) // branch feat/outbox-task — no PR on it
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-key', 'create me', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-key', 'open_pr')`)
	// The canonical key source: the bridge's ticket_issue_map row.
	execOK(t, pool, `INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('issue-1', 'MAQ-293', 'team-1', 'ob-key')`)

	gh := &fakeGh{openPRs: []fakeOpenPR{
		{URL: "https://github.com/o/r/pull/105", Title: "[MAQ-293] Doctor orphan sweep: collect firecracker runDirs", Body: "healer-opened, foreign head"},
		{URL: "https://github.com/o/r/pull/106", Title: "unrelated", Body: "mentions nothing"},
	}} // prURL empty: PRExistsForHead finds none on the task branch
	it := claimOne(t, pool, "ob-key")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}

	var prURL, status string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(pr_url,''), status FROM tasks WHERE id='ob-key'`).
		Scan(&prURL, &status); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != "https://github.com/o/r/pull/105" || status != "ready_to_merge" {
		t.Fatalf("task after key adopt: pr_url=%q status=%q, want the key-matched PR + kept ready_to_merge", prURL, status)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called %d times on key-adopt path, want 0 (no duplicate PR)", gh.prCreateCalls)
	}
	if s := intentStatus(t, pool, it.ID); s != "done" {
		t.Fatalf("intent status = %s, want done", s)
	}
}

// TestOutbox_AdoptByKey_TitleFallback: no ticket_issue_map row — the key
// still resolves from the task title's [MAQ-n] prefix (taskIssueKey's
// fallback), and a body-only carrier matches too.
func TestOutbox_AdoptByKey_TitleFallback(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-key2', '[MAQ-318] PR link writeback', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-key2', 'open_pr')`)

	gh := &fakeGh{openPRs: []fakeOpenPR{
		{URL: "https://github.com/o/r/pull/110", Title: "some other branch work", Body: "closes the loop for [MAQ-318] per the ticket"},
	}}
	it := claimOne(t, pool, "ob-key2")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	var prURL string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(pr_url,'') FROM tasks WHERE id='ob-key2'`).Scan(&prURL); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != "https://github.com/o/r/pull/110" {
		t.Fatalf("pr_url = %q, want the body-carrier PR adopted", prURL)
	}
	if gh.prCreateCalls != 0 {
		t.Fatalf("PRCreate called on key-adopt path, want 0")
	}
}

// TestOutbox_AdoptByKey_NoCarrier_Creates: no key anywhere (no map row, no
// [MAQ-n] title) → the key leg is skipped entirely and the create fallback
// runs as before; the created PR title stays un-prefixed (nothing to
// prefix with).
func TestOutbox_AdoptByKey_NoCarrier_Creates(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-nokey', 'plain task', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-nokey', 'open_pr')`)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/9"}
	it := claimOne(t, pool, "ob-nokey")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if gh.prCreateCalls != 1 {
		t.Fatalf("PRCreate calls = %d, want 1", gh.prCreateCalls)
	}
	if len(gh.createdTitles) != 1 || gh.createdTitles[0] != "plain task" {
		t.Fatalf("created title = %v, want the un-prefixed task title", gh.createdTitles)
	}
}

// TestOutbox_Create_TitleKeyPrefix: the created PR must itself be
// key-matchable (the next adopt pass keys off the same carrier) — a task
// whose title lacks the [MAQ-n] prefix gets it added on the created PR.
func TestOutbox_Create_TitleKeyPrefix(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-prefix', 'untitled heal work', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-prefix', 'open_pr')`)
	execOK(t, pool, `INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('issue-2', 'MAQ-318', 'team-1', 'ob-prefix')`)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/10"}
	it := claimOne(t, pool, "ob-prefix")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if len(gh.createdTitles) != 1 || gh.createdTitles[0] != "[MAQ-318] untitled heal work" {
		t.Fatalf("created title = %v, want the [MAQ-318] prefix", gh.createdTitles)
	}
}

// TestReadyIntentBackfill (MAQ-326 finding B): a ready_to_merge task with
// NO open_pr intent row — a ghost from a pre-MAQ-320 landing — is minted an
// intent by the dispatch-loop arm, so the standard drain discharges the
// obligation. Healthy tasks (live intent), tasks in other statuses, and a
// second pass are all no-ops.
func TestReadyIntentBackfill(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// The ghost: approved, no intent row — invisible to the drainer, the
	// MAQ-325 incident shape.
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('ob-ghost', 'ghost task', 'ready_to_merge')`)
	// Healthy: approved with a live intent — must stay untouched.
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('ob-live', 'live task', 'ready_to_merge')`)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-live', 'open_pr')`)
	// Not ready_to_merge: not the invariant's subject.
	execOK(t, pool, `INSERT INTO tasks (id, title, status)
		VALUES ('ob-rev', 'review task', 'review')`)

	if err := readyIntentBackfillPass(ctx, pool); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	var ghostIntents, liveIntents, revIntents int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_outbox WHERE task_id='ob-ghost' AND kind='open_pr' AND status='pending'`).
		Scan(&ghostIntents); err != nil {
		t.Fatalf("ghost intents: %v", err)
	}
	if ghostIntents != 1 {
		t.Fatalf("ghost open_pr intents = %d, want exactly 1 pending", ghostIntents)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_outbox WHERE task_id='ob-live'`).Scan(&liveIntents); err != nil {
		t.Fatalf("live intents: %v", err)
	}
	if liveIntents != 1 {
		t.Fatalf("live task intent rows = %d, want 1 (untouched)", liveIntents)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_outbox WHERE task_id='ob-rev'`).Scan(&revIntents); err != nil {
		t.Fatalf("review-task intents: %v", err)
	}
	if revIntents != 0 {
		t.Fatalf("review task got an intent minted, want 0")
	}

	// Idempotent: the second pass mints nothing (ON CONFLICT DO NOTHING
	// against uq_task_outbox_live).
	if err := readyIntentBackfillPass(ctx, pool); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM task_outbox WHERE task_id='ob-ghost'`).Scan(&ghostIntents); err != nil {
		t.Fatalf("ghost intents re-count: %v", err)
	}
	if ghostIntents != 1 {
		t.Fatalf("ghost intent rows after second pass = %d, want still 1", ghostIntents)
	}
}
