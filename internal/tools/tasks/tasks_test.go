package tasks

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

func TestCreateTask_RequiresTitleAndID(t *testing.T) {
	pool := setup(t)
	err := CreateTask(context.Background(), pool, Task{Title: "x"})
	if err == nil {
		t.Error("should reject missing id")
	}
	err = CreateTask(context.Background(), pool, Task{ID: "t1"})
	if err == nil {
		t.Error("should reject missing title")
	}
}

func TestCreateTask_ImplementorRequiresWorktree(t *testing.T) {
	pool := setup(t)
	err := CreateTask(context.Background(), pool, Task{
		ID: "t1", Title: "impl", Role: "implementor",
	})
	if err == nil || !strings.Contains(err.Error(), "worktree_path") {
		t.Errorf("expected worktree_path error, got %v", err)
	}

	wt := "/tmp/wt"
	err = CreateTask(context.Background(), pool, Task{
		ID: "t2", Title: "impl", Role: "implementor", WorktreePath: &wt,
	})
	if err != nil {
		t.Errorf("valid implementor rejected: %v", err)
	}
}

func TestValidateDAG_DetectsCycle(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	for _, id := range []string{"A", "B", "C"} {
		if err := CreateTask(ctx, pool, Task{ID: id, Title: id}); err != nil {
			t.Fatal(err)
		}
	}

	// Valid DAG: A → B → C.
	if err := AddDep(ctx, pool, "B", "A"); err != nil {
		t.Fatal(err)
	}
	if err := AddDep(ctx, pool, "C", "B"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDAG(ctx, pool); err != nil {
		t.Errorf("expected clean DAG, got %v", err)
	}

	// Introduce cycle C → A.
	if err := AddDep(ctx, pool, "A", "C"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDAG(ctx, pool); err == nil {
		t.Error("expected cycle error")
	}
}

func TestMarkMerged_UnblocksDependents(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	if err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := CreateTask(ctx, pool, Task{ID: "B", Title: "B"}); err != nil {
		t.Fatal(err)
	}
	if err := AddDep(ctx, pool, "B", "A"); err != nil {
		t.Fatal(err)
	}

	// B starts 'pending' (blocked on A). Merge A.
	if err := SetPRUrl(ctx, pool, "A", "https://x/1"); err != nil {
		t.Fatal(err)
	}
	if err := MarkMerged(ctx, pool, "A"); err != nil {
		t.Fatal(err)
	}

	var bStatus, aStatus, aPR string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='A'`).Scan(&aStatus)
	pool.QueryRow(ctx, `SELECT pr_state FROM tasks WHERE id='A'`).Scan(&aPR)
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='B'`).Scan(&bStatus)

	if aStatus != "done" || aPR != "merged" {
		t.Errorf("A status=%q pr_state=%q", aStatus, aPR)
	}
	if bStatus != "ready" {
		t.Errorf("B status=%q, want ready (trigger should cascade)", bStatus)
	}
}

// MAQ-22: the PR-opened flip announces exactly once per transition —
// idempotent re-set with the same URL is silent, a new URL re-announces.
func TestSetPRUrl_NotifyOncePerTransition(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "PR1", Title: "pr opener"}); err != nil {
		t.Fatal(err)
	}
	notifyTexts := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT content->>'text' FROM agent_outbox
			WHERE agent_id = 'pipeline'
			ORDER BY created_at, id
		`)
		if err != nil {
			t.Fatalf("query outbox: %v", err)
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
		return texts
	}

	// First set: the transition fires and announces once, with the URL.
	if err := SetPRUrl(ctx, pool, "PR1", "https://x/pull/1"); err != nil {
		t.Fatalf("first SetPRUrl: %v", err)
	}
	texts := notifyTexts()
	if len(texts) != 1 {
		t.Fatalf("after first set: %d notes, want 1", len(texts))
	}
	for _, want := range []string{"📤", "PR opened", "pr opener", "https://x/pull/1"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("note %q missing %q", texts[0], want)
		}
	}

	// Idempotent re-set (same URL, same state): no new note.
	if err := SetPRUrl(ctx, pool, "PR1", "https://x/pull/1"); err != nil {
		t.Fatalf("idempotent SetPRUrl: %v", err)
	}
	if texts := notifyTexts(); len(texts) != 1 {
		t.Fatalf("after re-set: %d notes, want still 1", len(texts))
	}

	// A NEW url is a new PR-opened transition: announces again.
	if err := SetPRUrl(ctx, pool, "PR1", "https://x/pull/2"); err != nil {
		t.Fatalf("new-url SetPRUrl: %v", err)
	}
	texts = notifyTexts()
	if len(texts) != 2 || !strings.Contains(texts[1], "https://x/pull/2") {
		t.Fatalf("after new url: %d notes %q, want second note with new url", len(texts), texts)
	}

	// Unknown task still errors.
	if err := SetPRUrl(ctx, pool, "nope", "https://x/pull/3"); err == nil || !strings.Contains(err.Error(), "no task") {
		t.Errorf("unknown task err = %v, want 'no task'", err)
	}
	if texts := notifyTexts(); len(texts) != 2 {
		t.Fatalf("failed set produced a note: %d notes, want 2", len(texts))
	}
}

// TestSetPRUrl_ReadyToMergeStaysPut (MAQ-325): set-pr on a task already in
// ready_to_merge must NOT downgrade it back to review (that cost a full
// reviewer round re-deriving an approval the task already had — G-5, PR
// #108 → MAQ-319). The URL stamps in, the status stays, the note says
// "PR linked" (not "PR opened"), and a re-set stays idempotent-silent.
func TestSetPRUrl_ReadyToMergeStaysPut(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "RM", Title: "rm task"}); err != nil {
		t.Fatal(err)
	}
	notifyTexts := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT content->>'text' FROM agent_outbox
			WHERE agent_id = 'pipeline'
			ORDER BY created_at, id
		`)
		if err != nil {
			t.Fatalf("query outbox: %v", err)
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
		return texts
	}
	taskState := func() (status, prURL, prState string) {
		t.Helper()
		err := pool.QueryRow(ctx,
			`SELECT status, COALESCE(pr_url, ''), COALESCE(pr_state, '') FROM tasks WHERE id='RM'`).
			Scan(&status, &prURL, &prState)
		if err != nil {
			t.Fatalf("query task: %v", err)
		}
		return status, prURL, prState
	}

	// AC2: fresh task still flips to review and announces the PR-opened
	// transition (covered end-to-end by TestSetPRUrl_NotifyOncePerTransition;
	// asserted here as the setup for the ready_to_merge arm).
	if err := SetPRUrl(ctx, pool, "RM", "https://x/pull/7"); err != nil {
		t.Fatalf("first set: %v", err)
	}
	if status, _, _ := taskState(); status != "review" {
		t.Fatalf("fresh task status = %q, want review", status)
	}

	// The reviewer approves: review → ready_to_merge.
	if _, err := pool.Exec(ctx, `UPDATE tasks SET status='ready_to_merge' WHERE id='RM'`); err != nil {
		t.Fatal(err)
	}

	// AC1 + AC3, the exact G-5 regression: set-pr re-run on the approved
	// task with the same already-stamped URL is an idempotent no-op — the
	// status STAYS ready_to_merge and nothing is announced.
	if err := SetPRUrl(ctx, pool, "RM", "https://x/pull/7"); err != nil {
		t.Fatalf("ready_to_merge re-set: %v", err)
	}
	if status, _, _ := taskState(); status != "ready_to_merge" {
		t.Fatalf("re-set downgraded status to %q, want ready_to_merge kept", status)
	}
	if texts := notifyTexts(); len(texts) != 1 {
		t.Fatalf("after re-set: %d notes, want still 1 (silent no-op)", len(texts))
	}

	// AC1, stamp path: a NEW URL while ready_to_merge (PR re-opened)
	// stamps in, keeps the status, and announces "PR linked" — not a
	// review flip.
	if err := SetPRUrl(ctx, pool, "RM", "https://x/pull/8"); err != nil {
		t.Fatalf("new-url ready_to_merge set: %v", err)
	}
	status, prURL, prState := taskState()
	if status != "ready_to_merge" || prURL != "https://x/pull/8" || prState != "open" {
		t.Fatalf("after new url: status=%q pr_url=%q pr_state=%q, want ready_to_merge stamped", status, prURL, prState)
	}
	texts := notifyTexts()
	if len(texts) != 2 {
		t.Fatalf("after new url: %d notes, want 2", len(texts))
	}
	if strings.Contains(texts[1], "PR opened") || !strings.Contains(texts[1], "PR linked") {
		t.Errorf("note %q should announce PR linked, not PR opened", texts[1])
	}
	if !strings.Contains(texts[1], "https://x/pull/8") {
		t.Errorf("note %q missing the new url", texts[1])
	}

	// And the never-stamped arm: an approved task with NO pr_url linked
	// for the first time keeps ready_to_merge and announces the link.
	if err := CreateTask(ctx, pool, Task{ID: "RM2", Title: "approved, pr later"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET status='ready_to_merge' WHERE id='RM2'`); err != nil {
		t.Fatal(err)
	}
	if err := SetPRUrl(ctx, pool, "RM2", "https://x/pull/9"); err != nil {
		t.Fatalf("first link on approved task: %v", err)
	}
	var rm2Status string
	if err := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='RM2'`).Scan(&rm2Status); err != nil {
		t.Fatal(err)
	}
	if rm2Status != "ready_to_merge" {
		t.Errorf("RM2 status = %q, want ready_to_merge (enqueue-eligible immediately)", rm2Status)
	}
	texts = notifyTexts()
	if len(texts) != 3 || strings.Contains(texts[2], "PR opened") || !strings.Contains(texts[2], "PR linked") {
		t.Fatalf("after first link: %d notes %q, want third note announcing PR linked", len(texts), texts)
	}
}

func TestTaskByPR_LookupAndMiss(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := SetPRUrl(ctx, pool, "A", "https://github.com/x/y/pull/42"); err != nil {
		t.Fatal(err)
	}
	id, err := TaskByPR(ctx, pool, "https://github.com/x/y/pull/42")
	if err != nil || id != "A" {
		t.Errorf("got id=%q err=%v", id, err)
	}
	if _, err := TaskByPR(ctx, pool, "https://example/nope"); err == nil {
		t.Error("expected miss")
	}
}

func TestMarkClosed_FailsTask(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
		t.Fatal(err)
	}
	if err := SetPRUrl(ctx, pool, "A", "https://x/1"); err != nil {
		t.Fatal(err)
	}
	if err := MarkClosed(ctx, pool, "A"); err != nil {
		t.Fatal(err)
	}
	var status, pr string
	pool.QueryRow(ctx, `SELECT status, pr_state FROM tasks WHERE id='A'`).Scan(&status, &pr)
	if status != "failed" || pr != "closed" {
		t.Errorf("status=%q pr_state=%q", status, pr)
	}
}

func TestRelease_RetiresImplementorRow(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "R", Title: "R"}); err != nil {
		t.Fatal(err)
	}
	seedAgent := func(id, role, status, taskID string) {
		t.Helper()
		_, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
			                    runner_type, cwd, window_name, started_at, last_seen, stop_requested)
			VALUES ($1, 'sess', $1, $2, $4, $3, 'pi', '/tmp/wt', $1, NOW(), NOW(), FALSE)
		`, id, role, status, taskID)
		if err != nil {
			t.Fatal(err)
		}
	}
	// uq_agents_task_live is per-task: the decoy reviewer lives on its own task.
	if err := CreateTask(ctx, pool, Task{ID: "R2", Title: "R2"}); err != nil {
		t.Fatal(err)
	}
	seedAgent("implementor-R", "implementor", "running", "R")
	seedAgent("reviewer-R", "reviewer", "running", "R2")

	n, err := Release(ctx, pool, "R")
	if err != nil || n != 1 {
		t.Fatalf("Release = (%d,%v), want (1,nil)", n, err)
	}
	var implStatus, revStatus string
	pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='implementor-R'`).Scan(&implStatus)
	pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='reviewer-R'`).Scan(&revStatus)
	if implStatus != "dead" {
		t.Errorf("implementor status = %q, want dead", implStatus)
	}
	if revStatus != "running" {
		t.Errorf("reviewer status = %q, want running (untouched)", revStatus)
	}
	var taskStatus string
	pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='R'`).Scan(&taskStatus)
	if taskStatus != "pending" {
		t.Errorf("task status = %q, want pending (untouched)", taskStatus)
	}

	// Idempotent: second release retires nothing.
	if n, err := Release(ctx, pool, "R"); err != nil || n != 0 {
		t.Fatalf("second Release = (%d,%v), want (0,nil)", n, err)
	}
}

// TestRelease_RetiresHealerRow (MAQ-286): heal cards dispatch role=healer
// rows through the same /work-on-task flow; the role-keyed release retired
// nothing for them, so the healer row stayed live and uq_agents_task_live
// blocked the reviewer spawn forever. Release is role-agnostic now — the
// turn is over, the slot must free regardless of role.
func TestRelease_RetiresHealerRow(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "H", Title: "H"}); err != nil {
		t.Fatal(err)
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		                    runner_type, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ('healer-H', 'sess', 'healer-H', 'healer', 'H', 'running',
		        'pi', '/tmp/wt', 'healer-H', NOW(), NOW(), FALSE)
	`)
	if err != nil {
		t.Fatal(err)
	}

	n, err := Release(ctx, pool, "H")
	if err != nil || n != 1 {
		t.Fatalf("Release = (%d,%v), want (1,nil)", n, err)
	}
	var healerStatus string
	pool.QueryRow(ctx, `SELECT status FROM agents WHERE id='healer-H'`).Scan(&healerStatus)
	if healerStatus != "dead" {
		t.Errorf("healer status = %q, want dead", healerStatus)
	}

	// Idempotent: second release retires nothing.
	if n, err := Release(ctx, pool, "H"); err != nil || n != 0 {
		t.Fatalf("second Release = (%d,%v), want (0,nil)", n, err)
	}
}

// TestMarkMerged_CapturesRunLogExactlyOnce (ADR-0016 R-08, AC1+AC2): the
// manual/foreign door captures the run-log row — links only, ZERO
// maquinista PRs implied (the deliverable PR lives in the target repo) —
// and a second mark-merged is a no-op on the row.
func TestMarkMerged_CapturesRunLogExactlyOnce(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := CreateTask(ctx, pool, Task{ID: "F1", Title: "foreign deliverable"}); err != nil {
		t.Fatal(err)
	}
	// Foreign shape: the PR URL points at the target repo; no maquinista
	// worktree artifacts.
	if _, err := pool.Exec(ctx, `
		UPDATE tasks SET pr_url = 'https://github.com/otaviocarvalho/arapuka/pull/1',
		                 pr_state = 'open'
		WHERE id = 'F1'
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('F1', 'reviewer-f', 'verdict', 'VERDICT: approve')`); err != nil {
		t.Fatal(err)
	}

	if err := MarkMerged(ctx, pool, "F1"); err != nil {
		t.Fatalf("MarkMerged: %v", err)
	}
	// The pr-closer webhook path can fire for the same merged PR — the row
	// must survive it untouched.
	if err := MarkMerged(ctx, pool, "F1"); err != nil {
		t.Fatalf("MarkMerged again: %v", err)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM task_run_logs WHERE task_id = 'F1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("run-log rows = %d, want 1 (exactly-once)", n)
	}

	var prURL, verdict, body string
	if err := pool.QueryRow(ctx, `SELECT pr_url, verdict, body FROM task_run_logs WHERE task_id = 'F1'`).
		Scan(&prURL, &verdict, &body); err != nil {
		t.Fatal(err)
	}
	if prURL != "https://github.com/otaviocarvalho/arapuka/pull/1" {
		t.Errorf("pr_url = %q, want the foreign deliverable PR", prURL)
	}
	if verdict != "1 review round: approve" {
		t.Errorf("verdict = %q", verdict)
	}
	if !strings.Contains(body, "otaviocarvalho/arapuka/pull/1") {
		t.Errorf("body missing the foreign PR link:\n%s", body)
	}

	// Unknown task still errors.
	if err := MarkMerged(ctx, pool, "nope"); err == nil {
		t.Error("MarkMerged on unknown task should fail")
	}
}
