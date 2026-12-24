package taskscheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/agentspawn"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
	return pool
}

func TestDispatchOne_OpenPRRoutesToReviewNoSpawn(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	exec(t, pool, `INSERT INTO tasks (id, title, status, worktree_path, pr_url, pr_state, metadata)
		VALUES ('OPR', 'already open', 'ready', $1, 'https://github.com/o/r/pull/436', 'open',
		        '{"ticket_issue_id":"issue-436"}'::jsonb)`, dir)

	spawned := false
	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		spawned = true
		return "impl-OPR", nil
	}}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if spawned {
		t.Fatal("EnsureAgent called for a task that already has an OPEN PR")
	}
	if got := taskStatus(t, pool, "OPR"); got != "review" {
		t.Fatalf("status = %q, want review (mark-review route)", got)
	}
	if n := maq436Count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = 'OPR' AND kind = 'observation' AND content LIKE '%OPEN PR%'`); n != 1 {
		t.Fatalf("dedup observation rows = %d, want 1", n)
	}
	if n := maq436Count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE origin_channel = 'task' AND external_msg_id = 'task:OPR'`); n != 0 {
		t.Fatalf("implementor prompt rows = %d, want 0", n)
	}
	// Review dispatch budgets failures from done_at; a dedup re-entry is a
	// fresh review episode and must not inherit a previous episode's markers.
	if n := maq436Count(t, pool, `SELECT count(*) FROM tasks
		WHERE id = 'OPR' AND done_at IS NOT NULL`); n != 1 {
		t.Fatalf("done_at rows = %d, want 1 (fresh review episode)", n)
	}
}

func TestDispatchOne_OpenPRNonPipelineSpawns(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// Every review consumer (review dispatch, liveness, doctor stalled sweep)
	// is pipeline-scoped. A non-pipeline task can reach `ready` with an open
	// PR (guest completion stamps the PR without a status flip, then a
	// stale-claim reap requeues it); routing it to `review` would strand it
	// where no pass selects it, so the dedup must leave the legacy spawn path.
	dir := t.TempDir()
	exec(t, pool, `INSERT INTO tasks (id, title, status, worktree_path, pr_url, pr_state)
		VALUES ('NPP', 'non-pipeline open pr', 'ready', $1, 'https://github.com/o/r/pull/437', 'open')`, dir)

	spawned := false
	cfg := Config{EnsureAgent: func(_ context.Context, _, taskID string) (string, error) {
		spawned = true
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', 'implementor')
		`, "impl-"+taskID, taskID)
		return "impl-" + taskID, err
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !spawned {
		t.Fatal("EnsureAgent not called: a non-pipeline open PR has no review consumer")
	}
	if got := taskStatus(t, pool, "NPP"); got != "claimed" {
		t.Fatalf("status = %q, want claimed (legacy spawn path)", got)
	}
	if n := maq436Count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = 'NPP' AND kind = 'observation' AND content LIKE '%resolver dedup%'`); n != 0 {
		t.Fatalf("dedup observation rows = %d, want 0", n)
	}
}

func TestDispatchOne_OpenPRWithoutWorktreeParks(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// A recorded open PR does not make a worktree-less task reviewable: review
	// dispatch and the merge drainer both require a worktree, so the dedup
	// route would strand it. MAQ-13 must park it needs-human instead.
	exec(t, pool, `INSERT INTO tasks (id, title, status, pr_url, pr_state)
		VALUES ('OPNW', 'open pr no worktree', 'ready', 'https://github.com/o/r/pull/436', 'open')`)

	spawned := false
	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		spawned = true
		return "impl-OPNW", nil
	}}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if spawned {
		t.Fatal("EnsureAgent called for a worktree-less task")
	}
	if got := taskStatus(t, pool, "OPNW"); got != "pending_approval" {
		t.Fatalf("status = %q, want pending_approval (MAQ-13 park)", got)
	}
	if n := maq436Count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = 'OPNW' AND kind = 'verdict'`); n != 1 {
		t.Fatalf("park verdict rows = %d, want 1", n)
	}
	if n := maq436Count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = 'OPNW' AND kind = 'observation' AND content LIKE '%resolver dedup%'`); n != 0 {
		t.Fatalf("dedup observation rows = %d, want 0", n)
	}
}

func TestDispatchOne_ClosedPRSpawns(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	exec(t, pool, `INSERT INTO tasks (id, title, status, worktree_path, pr_url, pr_state)
		VALUES ('CPR', 'closed pr', 'ready', $1, 'https://github.com/o/r/pull/1', 'closed')`, dir)

	spawned := false
	cfg := Config{EnsureAgent: func(_ context.Context, _, taskID string) (string, error) {
		spawned = true
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', 'implementor')
		`, "impl-"+taskID, taskID)
		return "impl-" + taskID, err
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !spawned {
		t.Fatal("EnsureAgent not called: a closed PR is not an open deliverable")
	}
	if got := taskStatus(t, pool, "CPR"); got != "claimed" {
		t.Fatalf("status = %q, want claimed", got)
	}
}

func TestDispatchOne_NullPRStateSpawns(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// The re-dispatch transitions (pre-review gate, no-artifact delivery,
	// undelivered approval) clear pr_state while leaving pr_url in place to
	// request a fresh implementation. That is NOT an open PR.
	dir := t.TempDir()
	exec(t, pool, `INSERT INTO tasks (id, title, status, worktree_path, pr_url)
		VALUES ('NPR', 'invalidated pr', 'ready', $1, 'https://github.com/o/r/pull/9')`, dir)

	spawned := false
	cfg := Config{EnsureAgent: func(_ context.Context, _, taskID string) (string, error) {
		spawned = true
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', 'implementor')
		`, "impl-"+taskID, taskID)
		return "impl-" + taskID, err
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !spawned {
		t.Fatal("EnsureAgent not called: pr_state NULL is not an open PR (fresh implementation requested)")
	}
	if got := taskStatus(t, pool, "NPR"); got != "claimed" {
		t.Fatalf("status = %q, want claimed", got)
	}
}

func TestDispatchOne_LiveMergeQueueBlocksSpawn(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	exec(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('MQR', 'merge queued', 'ready', $1)`, dir)
	exec(t, pool, `INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch)
		VALUES ('MQR', 'merger', 'maq436', $1, 'main')`, dir)

	spawned := false
	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		spawned = true
		return "impl-MQR", nil
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if spawned {
		t.Fatal("EnsureAgent called while a live merge_queue entry exists")
	}
	// A live merge entry is past review; routing it to review would make
	// the drainer release it and spawn an unnecessary reviewer. ready_to_merge
	// is the drainer's precondition, so the queued entry stays live.
	if got := taskStatus(t, pool, "MQR"); got != "ready_to_merge" {
		t.Fatalf("status = %q, want ready_to_merge", got)
	}
	if n := maq436Count(t, pool, `SELECT count(*) FROM merge_queue
		WHERE task_id = 'MQR' AND status IN ('pending','merging')`); n != 1 {
		t.Fatalf("live merge_queue rows = %d, want 1 (entry must not be stranded)", n)
	}
}

func maq436Count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestDispatchOne_ReadyTaskFlow(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)

	ensured := ""
	cfg := Config{
		EnsureAgent: func(ctx context.Context, role, taskID string) (string, error) {
			ensured = taskID
			// Insert a live agents row to simulate the real EnsureAgent's side effect.
			_, err := pool.Exec(ctx, `
				INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
				VALUES ($1, 'maquinista', $1, $2, 'working', $3)
			`, "impl-"+taskID, taskID, role)
			if err != nil {
				return "", err
			}
			return "impl-" + taskID, nil
		},
	}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if ensured != "T" {
		t.Errorf("ensured=%q", ensured)
	}

	// Task flipped to 'claimed', claimed_by set.
	var status, claimedBy string
	pool.QueryRow(ctx, `SELECT status, COALESCE(claimed_by,'') FROM tasks WHERE id='T'`).Scan(&status, &claimedBy)
	if status != "claimed" || claimedBy != "@impl-T" {
		t.Errorf("status=%q claimed_by=%q", status, claimedBy)
	}

	// Inbox row enqueued.
	var count int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE origin_channel='task' AND external_msg_id='task:T'`).Scan(&count)
	if count != 1 {
		t.Errorf("inbox rows=%d, want 1", count)
	}
}

// MAQ-22: a claim announces itself exactly once on the Pipeline topic.
func TestDispatchOne_NotifyClaimed(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('NT', 'notify claim', 'ready', $1)`, dir)
	cfg := Config{EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', $3)
		`, "impl-"+taskID, taskID, role)
		return "impl-" + taskID, err
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	texts := pipelineOutboxTexts(t, pool)
	if len(texts) != 1 {
		t.Fatalf("pipeline outbox = %d rows, want exactly 1", len(texts))
	}
	for _, want := range []string{"📋", "claimed by the implementor", "notify claim"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("claim note %q missing %q", texts[0], want)
		}
	}
	// MAQ-37 AC1: the minted worker id never appears in the note.
	if strings.Contains(texts[0], "impl-NT") {
		t.Errorf("claim note %q leaks the internal agent id", texts[0])
	}
}

func TestDispatchOne_NotifyClaimed_ExecutorRole(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ('NR', 'role note', 'ready', $1, '{"role":"executor"}'::jsonb)`, dir)
	cfg := Config{EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
		if role != "executor" {
			t.Errorf("EnsureAgent role=%q, want executor", role)
		}
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', $3)
		`, "impl-"+taskID, taskID, role)
		return "impl-" + taskID, err
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	texts := pipelineOutboxTexts(t, pool)
	if len(texts) != 1 {
		t.Fatalf("pipeline outbox = %d rows, want exactly 1", len(texts))
	}
	if !strings.Contains(texts[0], "the executor") {
		t.Errorf("claim note %q missing role \"the executor\"", texts[0])
	}
	if strings.Contains(texts[0], "the implementor") {
		t.Errorf("claim note %q hard-codes \"the implementor\"", texts[0])
	}
}

func TestDispatchOne_DAGCascade(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	for _, id := range []string{"A", "B", "C"} {
		pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ($1, $1, 'pending', $2)`, id, dir)
	}
	pool.Exec(ctx, `INSERT INTO task_deps (task_id, depends_on) VALUES ('B','A'),('C','B')`)
	// A starts ready.
	pool.Exec(ctx, `UPDATE tasks SET status='ready' WHERE id='A'`)

	ensureAgent := func(_ context.Context, role, taskID string) (string, error) {
		agentID := "impl-" + taskID
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', $3)
		`, agentID, taskID, role)
		return agentID, err
	}
	cfg := Config{EnsureAgent: ensureAgent}

	// Dispatch A.
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("A: ok=%v err=%v", ok, err)
	}
	// Complete A (simulating merge).
	pool.Exec(ctx, `UPDATE agents SET status='dead' WHERE task_id='A'`)
	pool.Exec(ctx, `UPDATE tasks SET status='done', done_at=NOW() WHERE id='A'`)

	// B should have been promoted to 'ready' by the refresh_ready_tasks trigger.
	var bStatus string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='B'`).Scan(&bStatus)
	if bStatus != "ready" {
		t.Fatalf("B status=%q, want ready", bStatus)
	}

	// Dispatch B.
	if ok, _ := DispatchOne(ctx, pool, cfg); !ok {
		t.Fatal("B not dispatched")
	}

	// Complete B.
	pool.Exec(ctx, `UPDATE agents SET status='dead' WHERE task_id='B'`)
	pool.Exec(ctx, `UPDATE tasks SET status='done', done_at=NOW() WHERE id='B'`)

	var cStatus string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='C'`).Scan(&cStatus)
	if cStatus != "ready" {
		t.Errorf("C status=%q, want ready", cStatus)
	}

	// Dispatch C.
	if ok, _ := DispatchOne(ctx, pool, cfg); !ok {
		t.Error("C not dispatched")
	}
}

func TestHealMissingInbox(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	pool.Exec(ctx, `INSERT INTO tasks (id, title, status) VALUES ('T', 'x', 'claimed')`)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
		VALUES ('impl-T', 'maquinista', 'impl-T', 'T', 'working', 'implementor')
	`)
	// No inbox row — simulates crash after ensure_agent, before enqueue.

	healed, err := HealMissingInbox(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if healed != 1 {
		t.Errorf("healed=%d, want 1", healed)
	}

	var count int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE external_msg_id='task:T'`).Scan(&count)
	if count != 1 {
		t.Errorf("inbox rows=%d, want 1", count)
	}
}

func TestDispatchOne_ConcurrentRacersDispatchOnce(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)

	var mu sync.Mutex
	ensured := 0
	cfg := Config{
		EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
			agentID := "impl-" + taskID
			_, err := pool.Exec(ctx, `
				INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
				VALUES ($1, 'maquinista', $1, $2, 'working', $3)
			`, agentID, taskID, role)
			if err == nil {
				mu.Lock()
				ensured++
				mu.Unlock()
			}
			return agentID, err
		},
	}

	var wg sync.WaitGroup
	successCount := 0
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, _ := DispatchOne(ctx, pool, cfg)
			if ok {
				mu.Lock()
				successCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if ensured != 1 {
		t.Errorf("ensured=%d, want 1 (unique-live + SKIP LOCKED)", ensured)
	}
	// Only one of the two callers dispatched successfully; the other
	// hit no-ready-rows after the first won the claim TX.
	if successCount != 1 {
		t.Errorf("successes=%d, want 1", successCount)
	}
}

// Regression (MAQ-18): a ready task whose only agent row is 'stopped'
// (frozen SpawnFresh pre-registration, sidecar vanished-window mark, or
// `maquinista stop` park) must be claimed, and the stale row must be
// flipped to 'dead' so uq_agents_task_live frees the slot for the fresh
// implementor. Before the fix the task was silently skipped forever.
func TestDispatchOne_ClaimsTaskWithStoppedAgentRow(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, stop_requested, role)
		VALUES ('impl-old', 'maquinista', 'impl-old', 'T', 'stopped', TRUE, 'implementor')
	`)

	ensured := false
	cfg := Config{
		EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
			ensured = true
			_, err := pool.Exec(ctx, `
				INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
				VALUES ($1, 'maquinista', $1, $2, 'working', $3)
			`, "impl-"+taskID, taskID, role)
			return "impl-" + taskID, err
		},
	}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !ensured {
		t.Error("EnsureAgent never called — stopped agent row still blocks the claim")
	}

	// The stale stopped row must be released (dead), not left holding the
	// unique-live slot.
	var oldStatus string
	pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='impl-old'`).Scan(&oldStatus)
	if oldStatus != "dead" {
		t.Errorf("stale agent status=%q, want dead", oldStatus)
	}
}

// MAQ-18 acceptance 2: the dashboard's "stopped + empty tmux_window =
// needs provisioning" state (role='user', task_id NULL) is out of the
// scheduler's reach — claiming a task must never flip such a row.
func TestDispatchOne_DoesNotTouchStoppedUserAgents(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, stop_requested)
		VALUES ('dash-user', 'maquinista', '', 'user', NULL, 'stopped', FALSE)
	`)

	cfg := Config{EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', $3)
		`, "impl-"+taskID, taskID, role)
		return "impl-" + taskID, err
	}}
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}

	var status, window string
	pool.QueryRow(ctx, `SELECT status, tmux_window FROM agents WHERE id='dash-user'`).Scan(&status, &window)
	if status != "stopped" || window != "" {
		t.Errorf("dashboard agent mutated: status=%q window=%q, want stopped/empty (reconcile would lose it)", status, window)
	}
}

// MAQ-18 acceptance 3: a ready task held by a LIVE agent must be skipped
// (correct behavior) but reported — one journal line naming the blocking
// agent + status, instead of the old silence.
func TestLogBlockedReadyTasks(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
		VALUES ('impl-live', 'maquinista', 'impl-live', 'T', 'working', 'implementor')
	`)

	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		t.Error("EnsureAgent must not run for a task held by a live agent")
		return "", nil
	}}
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || ok {
		t.Fatalf("live agent must block the claim: ok=%v err=%v", ok, err)
	}

	var logBuf syncBuffer
	log.SetOutput(&logBuf)
	n, err := LogBlockedReadyTasks(ctx, pool)
	log.SetOutput(os.Stderr) // nil would leave the default logger panicking on the next log call
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("blocked tasks=%d, want 1", n)
	}
	out := logBuf.String()
	for _, want := range []string{"T", "impl-live", "working"} {
		if !strings.Contains(out, want) {
			t.Errorf("journal line missing %q: %q", want, out)
		}
	}
}

// MAQ-18 reaper: a 'claimed' task whose agent row went 'stopped'
// mid-flight (pane vanished → sidecar mark) is released back to 'ready'
// once the claim is stale. Fresh claims and claims with live agents are
// left alone — the bound protects the SpawnFresh stopped→running window.
func TestReapStaleClaims(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	// Stale claim with a dead-paned (stopped) agent → reaped.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path, claimed_at, claimed_by)
		VALUES ('STALE', 'x', 'claimed', $1, NOW() - INTERVAL '10 minutes', '@impl-old')`, dir)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, stop_requested, role)
		VALUES ('impl-old', 'maquinista', 'impl-old', 'STALE', 'stopped', TRUE, 'implementor')
	`)
	// Fresh claim (agent row still in SpawnFresh's stopped phase) → kept.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path, claimed_at)
		VALUES ('FRESH', 'x', 'claimed', $1, NOW())`, dir)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
		VALUES ('impl-new', 'maquinista', 'impl-new', 'FRESH', 'stopped', 'implementor')
	`)
	// Stale claim whose agent is genuinely live → kept.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path, claimed_at)
		VALUES ('LIVE', 'x', 'claimed', $1, NOW() - INTERVAL '10 minutes')`, dir)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
		VALUES ('impl-live', 'maquinista', 'impl-live', 'LIVE', 'working', 'implementor')
	`)

	reaped, err := ReapStaleClaims(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if reaped != 1 {
		t.Fatalf("reaped=%d, want 1", reaped)
	}

	var status string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='STALE'`).Scan(&status)
	if status != "ready" {
		t.Errorf("STALE status=%q, want ready", status)
	}
	// MAQ-22: the requeue-after-heal announces exactly once, only for the
	// released task (FRESH and LIVE stay untouched, announce nothing).
	texts := pipelineOutboxTexts(t, pool)
	if len(texts) != 1 {
		t.Fatalf("pipeline outbox = %d rows, want exactly 1 requeue note", len(texts))
	}
	for _, want := range []string{"🔄", "requeued to ready", "stale claim healed", "No action needed"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("requeue note %q missing %q", texts[0], want)
		}
	}
	var claimedBy *string
	pool.QueryRow(ctx, `SELECT claimed_by FROM tasks WHERE id='STALE'`).Scan(&claimedBy)
	if claimedBy != nil {
		t.Errorf("STALE claimed_by=%v, want NULL", *claimedBy)
	}
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='FRESH'`).Scan(&status)
	if status != "claimed" {
		t.Errorf("FRESH status=%q, want claimed (fresh spawn window)", status)
	}
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='LIVE'`).Scan(&status)
	if status != "claimed" {
		t.Errorf("LIVE status=%q, want claimed (agent still working)", status)
	}

	// End-to-end: the reaped task is immediately re-claimable despite the
	// stopped row, and that claim releases the row (acceptance 1).
	cfg := Config{EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'working', $3)
		`, "impl-"+taskID, taskID, role)
		return "impl-" + taskID, err
	}}
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("re-dispatch after reap: ok=%v err=%v", ok, err)
	}
}

// syncBuffer is a thread-safe-ish log sink for tests.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// pipelineOutboxTexts reads the synthetic pipeline agent's outbox texts
// (oldest first) — the MAQ-22 lifecycle one-liners land there.
func pipelineOutboxTexts(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = 'pipeline'
		ORDER BY created_at, id
	`)
	if err != nil {
		t.Fatalf("query pipeline outbox: %v", err)
	}
	defer rows.Close()
	var texts []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		texts = append(texts, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return texts
}

// Regression (EX-07 round 2): a claimed task whose inbox prompt is owned by
// a DEAD previous agent (stale processed row from attempt 1) must heal —
// enqueueWorkOnTask upserts the same-key row and repoints it at the live
// agent. Without this the fresh worker sits at an idle prompt forever.
func TestHealMissingInbox_RepointsStaleRow(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	pool.Exec(ctx, `INSERT INTO tasks (id, title, status) VALUES ('T', 'x', 'claimed')`)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
		VALUES ('impl-old', 'maquinista', 'impl-old', 'T', 'dead', 'implementor')
	`)
	pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
		VALUES ('impl-T', 'maquinista', 'impl-T', 'T', 'working', 'implementor')
	`)
	// Stale prompt row owned by the dead attempt-1 agent.
	pool.Exec(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, from_id, origin_channel, external_msg_id, content, status, attempts)
		VALUES ('impl-old', 'system', 'task-scheduler', 'task', 'task:T', '{"type":"task"}', 'processed', 1)
	`)

	healed, err := HealMissingInbox(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if healed != 1 {
		t.Errorf("healed=%d, want 1", healed)
	}

	var agentID, status string
	pool.QueryRow(ctx, `SELECT agent_id, status FROM agent_inbox WHERE origin_channel='task' AND external_msg_id='task:T'`).Scan(&agentID, &status)
	if agentID != "impl-T" || status != "pending" {
		t.Errorf("agent=%q status=%q, want impl-T/pending", agentID, status)
	}
}

// --- MAQ-13: unspawnable (worktree-less) tasks park needs-human exactly once.

func TestDispatchOne_ParksWithoutWorktree(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// Ready task with NO worktree_path — structurally unspawnable.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status) VALUES ('T', 'x', 'ready')`)

	ensureCalled := false
	cfg := Config{
		EnsureAgent: func(ctx context.Context, role, taskID string) (string, error) {
			ensureCalled = true
			return "impl-" + taskID, nil
		},
	}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if ensureCalled {
		t.Error("EnsureAgent must not be called for a worktree-less task")
	}

	var status string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='T'`).Scan(&status)
	if status != "pending_approval" {
		t.Errorf("status = %q, want pending_approval (parked needs-human)", status)
	}
	var notes int
	pool.QueryRow(ctx, `SELECT count(*) FROM task_context WHERE task_id='T' AND kind='verdict'`).Scan(&notes)
	if notes != 1 {
		t.Errorf("task_context notes = %d, want exactly 1", notes)
	}
	var agents, inbox int
	pool.QueryRow(ctx, `SELECT count(*) FROM agents WHERE task_id='T'`).Scan(&agents)
	pool.QueryRow(ctx, `SELECT count(*) FROM agent_inbox WHERE external_msg_id='task:T'`).Scan(&inbox)
	if agents != 0 || inbox != 0 {
		t.Errorf("agents=%d inbox=%d, want 0/0 (no half-spawned pane)", agents, inbox)
	}
	// Pipeline topic ping: exactly one outbox row on the synthetic notifier
	// (MAQ-37: the headline names the task by title, so match the prose).
	var pings int
	pool.QueryRow(ctx, `SELECT count(*) FROM agent_outbox WHERE agent_id='pipeline' AND content->>'text' LIKE '%worktree_path%'`).Scan(&pings)
	if pings != 1 {
		t.Errorf("pipeline pings = %d, want 1", pings)
	}
}

func TestDispatchOne_WorktreelessTaskNotReclaimed(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	pool.Exec(ctx, `INSERT INTO tasks (id, title, status) VALUES ('T', 'x', 'ready')`)
	cfg := Config{EnsureAgent: func(ctx context.Context, role, taskID string) (string, error) {
		return "impl-" + taskID, nil
	}}

	// First dispatch parks it; a second tick must find nothing (no loop).
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("first: ok=%v err=%v", ok, err)
	}
	if ok, _ := DispatchOne(ctx, pool, cfg); ok {
		t.Error("parked task must not be re-claimed")
	}
}

func TestParkUnspawnable_GraceAndOnce(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// Old claimed task, no worktree, no live agent → parked.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, claimed_at) VALUES ('OLD', 'x', 'claimed', NOW() - interval '20 minutes')`)
	// Young claimed task → still inside grace, left alone.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, claimed_at) VALUES ('NEW', 'x', 'claimed', NOW())`)
	// Old claimed task WITH worktree → has nothing to do with this pass.
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, claimed_at, worktree_path) VALUES ('WT', 'x', 'claimed', NOW() - interval '20 minutes', $1)`, t.TempDir())

	parked, err := ParkUnspawnable(ctx, pool, 10*time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	if parked != 1 {
		t.Fatalf("parked=%d, want 1", parked)
	}
	var status string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='OLD'`).Scan(&status)
	if status != "pending_approval" {
		t.Errorf("OLD status=%q, want pending_approval", status)
	}
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='NEW'`).Scan(&status)
	if status != "claimed" {
		t.Errorf("NEW status=%q, want claimed (inside grace)", status)
	}
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='WT'`).Scan(&status)
	if status != "claimed" {
		t.Errorf("WT status=%q, want claimed (has worktree)", status)
	}

	// Exactly once: second pass finds nothing to park.
	if parked, _ := ParkUnspawnable(ctx, pool, 10*time.Minute, nil); parked != 0 {
		t.Errorf("second pass parked=%d, want 0", parked)
	}
}

// MAQ-299: a genuinely dead runner spawn (ErrRunnerNotReady — two full
// ready-waits after one in-place retry) must PARK needs-human, not take
// the revert-to-ready path: requeueing is what minted the -r4/-r5/-r7/-r8
// fake-death rounds.
func TestDispatchOne_RunnerNotReadyParks(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('NR', 'not ready', 'ready', $1)`, dir)

	cfg := Config{EnsureAgent: func(_ context.Context, role, taskID string) (string, error) {
		// Mirror SpawnFresh's give-up: the just-minted row flips to dead
		// (frees the unique-live slot) and the typed error crosses over.
		_, _ = pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, task_id, status, role)
			VALUES ($1, 'maquinista', $1, $2, 'dead', $3)
		`, "impl-"+taskID, taskID, role)
		return "", fmt.Errorf("agentspawn: %s: %w", "impl-"+taskID, agentspawn.ErrRunnerNotReady)
	}}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}

	var status string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='NR'`).Scan(&status)
	if status != "pending_approval" {
		t.Fatalf("status = %q, want pending_approval (a dead runner must never requeue into the -rN loop)", status)
	}
	var notes int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM task_context WHERE task_id='NR' AND kind='verdict'`).Scan(&notes)
	if notes != 1 {
		t.Errorf("verdict notes = %d, want 1 (park reason recorded)", notes)
	}
}

func TestDispatchOne_MintExhaustedParks(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('MX', 'mint exhausted', 'ready', $1)`, dir)

	cfg := Config{EnsureAgent: func(_ context.Context, _, taskID string) (string, error) {
		return "", fmt.Errorf("mintAgentID: exhausted retries for impl-%s", taskID)
	}}

	ok, err := DispatchOne(ctx, pool, cfg)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}

	var status string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='MX'`).Scan(&status)
	if status != "pending_approval" {
		t.Fatalf("status = %q, want pending_approval (an immutable mint error must never requeue)", status)
	}
	var note string
	if err := pool.QueryRow(ctx, `SELECT content FROM task_context WHERE task_id='MX' AND kind='verdict'`).Scan(&note); err != nil {
		t.Fatalf("verdict note: %v", err)
	}
	if !strings.Contains(note, "mint exhausted") {
		t.Errorf("verdict note = %q, want mint-exhausted cause", note)
	}
	var agents, inbox int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agents WHERE task_id='MX'`).Scan(&agents)
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE external_msg_id='task:MX'`).Scan(&inbox)
	if agents != 0 || inbox != 0 {
		t.Errorf("agents=%d inbox=%d, want 0/0 (no half-spawned pane)", agents, inbox)
	}

	// Park returns (true,nil), so the next tick moves on instead of
	// re-claiming this task and starving the queue.
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || ok {
		t.Fatalf("second tick: ok=%v err=%v, want false/nil (parked task not re-claimed)", ok, err)
	}
}

// MAQ-339 regression: a spawn that fails must not come straight back on the
// next wake. The old path reverted the task to 'ready', and that revert fires
// task_events — so the scheduler woke on its own write and re-claimed the same
// task at database round-trip speed (~33.5k attempts in 7 minutes). The task
// now sits behind a backoff window the claim pass respects.
func TestDispatchOne_BacksOffAfterSpawnFailure(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)

	calls := 0
	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		calls++
		// A generic (non-mint) failure exercises the MAQ-339 backoff path; an
		// exhausted mint is immutable and parks immediately
		// (TestDispatchOne_MintExhaustedParks, MAQ-346).
		return "", errors.New("spawn crashed before the pane came up")
	}}

	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("first dispatch ok=%v err=%v", ok, err)
	}

	var status string
	var failures int
	var attempt int
	var backoff *time.Time
	pool.QueryRow(ctx, `SELECT status, spawn_failures, attempt, spawn_backoff_until FROM tasks WHERE id='T'`).
		Scan(&status, &failures, &attempt, &backoff)
	if status != "ready" {
		t.Errorf("status = %q, want ready (reverted for a later attempt)", status)
	}
	if failures != 1 {
		t.Errorf("spawn_failures = %d, want 1", failures)
	}
	// MAQ-294: the failure is charged to the attempt budget, otherwise a dead
	// spawn loops forever with attempt pinned at 0/max.
	if attempt != 1 {
		t.Errorf("attempt = %d, want 1 (a failed spawn must consume the budget)", attempt)
	}
	if backoff == nil || !backoff.After(time.Now()) {
		t.Fatalf("spawn_backoff_until = %v, want a future instant", backoff)
	}

	// The next wake must skip the task: that is the whole point.
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || ok {
		t.Fatalf("task re-dispatched inside its backoff window: ok=%v err=%v", ok, err)
	}
	if calls != 1 {
		t.Fatalf("EnsureAgent called %d times, want 1", calls)
	}
}

// MAQ-449: a spawn failure requeues a claimed task to ready. A task claimed
// outside DispatchOne (the shell claim/pick paths) can still carry a
// delegated owner; leaving it set would make the next scheduler pass skip
// the row forever.
func TestRecordSpawnFailure_ClearsDelegatedOwner(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	exec(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('specialist-owner', 's', 'w')
	`)
	exec(t, pool, `
		INSERT INTO tasks (id, title, status, claimed_by, claimed_at, owner_agent_id)
		VALUES ('SF', 'spawn failure', 'claimed', '@impl', NOW(), 'specialist-owner')
	`)

	if err := recordSpawnFailure(ctx, pool, Config{}, "SF", errors.New("spawn exploded")); err != nil {
		t.Fatalf("recordSpawnFailure: %v", err)
	}

	if got := taskStatus(t, pool, "SF"); got != "ready" {
		t.Errorf("status = %q, want ready", got)
	}
	var owner, claimedBy string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(owner_agent_id, ''), COALESCE(claimed_by, '') FROM tasks WHERE id = 'SF'
	`).Scan(&owner, &claimedBy); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		t.Errorf("owner_agent_id = %q after spawn-failure requeue, want cleared", owner)
	}
	if claimedBy != "" {
		t.Errorf("claimed_by = %q after spawn-failure requeue, want cleared", claimedBy)
	}
}

// MAQ-339: once a spawn has failed spawnFailureParkThreshold times in a row,
// the task parks needs-human with a verdict note instead of looping forever.
// An id space or worktree that stays broken is a human problem.
func TestDispatchOne_ParksAfterRepeatedSpawnFailures(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('T', 'x', 'ready', $1)`, dir)

	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		return "", errors.New("spawn exploded")
	}}

	for i := 1; i <= spawnFailureParkThreshold; i++ {
		if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
			t.Fatalf("attempt %d: ok=%v err=%v", i, ok, err)
		}
		if i < spawnFailureParkThreshold {
			// Compress the ladder: the test asserts the threshold, not the clock.
			if _, err := pool.Exec(ctx, `UPDATE tasks SET spawn_backoff_until=NULL WHERE id='T'`); err != nil {
				t.Fatalf("clear backoff: %v", err)
			}
		}
	}

	var status string
	var failures int
	var backoff *time.Time
	pool.QueryRow(ctx, `SELECT status, spawn_failures, spawn_backoff_until FROM tasks WHERE id='T'`).
		Scan(&status, &failures, &backoff)
	if status != "pending_approval" {
		t.Errorf("status = %q, want pending_approval (parked)", status)
	}
	if failures != spawnFailureParkThreshold {
		t.Errorf("spawn_failures = %d, want %d", failures, spawnFailureParkThreshold)
	}
	if backoff != nil {
		t.Errorf("spawn_backoff_until = %v, want NULL after parking (requeue must be claimable)", backoff)
	}

	var note string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id='T' AND kind='verdict'
		ORDER BY id DESC LIMIT 1
	`).Scan(&note); err != nil {
		t.Fatalf("verdict note: %v", err)
	}
	if !strings.Contains(note, "consecutive spawn failures") {
		t.Errorf("verdict note = %q, want the spawn-failure explanation", note)
	}

	// And it stays parked.
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || ok {
		t.Fatalf("parked task claimed again: ok=%v err=%v", ok, err)
	}
}

// MAQ-291: the host-capacity refusal is transient. It must take the retryable
// spawn-backoff path (ready + future backoff), never park or wedge the task.
func TestDispatchOne_CapacityFailureBacksOff(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	dir := t.TempDir()
	pool.Exec(ctx, `INSERT INTO tasks (id, title, status, worktree_path) VALUES ('CAP', 'x', 'ready', $1)`, dir)

	cfg := Config{EnsureAgent: func(_ context.Context, _, _ string) (string, error) {
		return "", fmt.Errorf("ensure_agent: spawner: %w", &sandbox.CapacityError{
			Resource: "disk", AvailableBytes: 1, RequiredBytes: 2,
		})
	}}
	if ok, err := DispatchOne(ctx, pool, cfg); err != nil || !ok {
		t.Fatalf("first dispatch ok=%v err=%v", ok, err)
	}

	var status string
	var failures int
	var backoff *time.Time
	pool.QueryRow(ctx, `SELECT status, spawn_failures, spawn_backoff_until FROM tasks WHERE id='CAP'`).
		Scan(&status, &failures, &backoff)
	if status != "ready" {
		t.Errorf("status = %q, want ready (capacity is retryable)", status)
	}
	if failures != 1 {
		t.Errorf("spawn_failures = %d, want 1", failures)
	}
	if backoff == nil || !backoff.After(time.Now()) {
		t.Fatalf("spawn_backoff_until = %v, want a future instant", backoff)
	}
}
