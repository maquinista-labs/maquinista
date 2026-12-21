package tasks

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	gitrepo "github.com/maquinista-labs/maquinista/internal/git"
)

func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

// seedDeliveryWorktree gives a task a real host worktree with an origin
// remote: main is pushed, then the task branch is pushed either with one
// commit past main (delivered=true) or at main (delivered=false) for the
// MAQ-350 refusal path. SetPRUrl fetches origin, so the remote must exist.
func seedDeliveryWorktree(t *testing.T, ctx context.Context, pool *pgxpool.Pool, taskID string, delivered bool) string {
	t.Helper()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	work := filepath.Join(root, "work")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v: %s", args, dir, err, out)
		}
	}
	runGit(root, "init", "--bare", "-b", "main", origin)
	runGit(root, "init", "-b", "main", work)
	runGit(work, "config", "user.email", "test@maquinista")
	runGit(work, "config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(work, "add", ".")
	runGit(work, "commit", "-m", "base")
	runGit(work, "remote", "add", "origin", origin)
	runGit(work, "push", "-u", "origin", "main")

	branch := "task/" + taskID
	runGit(work, "checkout", "-b", branch)
	if delivered {
		if err := os.WriteFile(filepath.Join(work, taskID+".txt"), []byte("delivered\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(work, "add", ".")
		runGit(work, "commit", "-m", "deliver "+taskID)
	}
	runGit(work, "push", "-u", "origin", branch)

	if _, err := pool.Exec(ctx, `UPDATE tasks SET worktree_path = $2 WHERE id = $1`, taskID, work); err != nil {
		t.Fatal(err)
	}
	return work
}

func TestCreateTask_RequiresTitleAndID(t *testing.T) {
	pool := setup(t)
	_, err := CreateTask(context.Background(), pool, Task{Title: "x"})
	if err == nil {
		t.Error("should reject missing id")
	}
	_, err = CreateTask(context.Background(), pool, Task{ID: "t1"})
	if err == nil {
		t.Error("should reject missing title")
	}
}

func TestCreateTask_ImplementorRequiresWorktree(t *testing.T) {
	pool := setup(t)
	_, err := CreateTask(context.Background(), pool, Task{
		ID: "t1", Title: "impl", Role: "implementor",
	})
	if err == nil || !strings.Contains(err.Error(), "worktree_path") {
		t.Errorf("expected worktree_path error, got %v", err)
	}

	wt := "/tmp/wt"
	_, err = CreateTask(context.Background(), pool, Task{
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
		if _, err := CreateTask(ctx, pool, Task{ID: id, Title: id}); err != nil {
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

	if _, err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateTask(ctx, pool, Task{ID: "B", Title: "B"}); err != nil {
		t.Fatal(err)
	}
	if err := AddDep(ctx, pool, "B", "A"); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "A", true)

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
	if _, err := CreateTask(ctx, pool, Task{ID: "PR1", Title: "pr opener"}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "PR1", true)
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

// TestSetPRUrl_RefusesNothingDelivered (MAQ-350): a PR URL is not proof of
// delivery. A branch still at origin/main must keep the task out of review,
// record no PR state, and name the refusal on the task surface.
func TestSetPRUrl_RefusesNothingDelivered(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if _, err := CreateTask(ctx, pool, Task{ID: "EMPTY", Title: "empty delivery"}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "EMPTY", false)

	err := SetPRUrl(ctx, pool, "EMPTY", "https://x/pull/empty")
	if !errors.Is(err, gitrepo.ErrNothingDelivered) {
		t.Fatalf("SetPRUrl err = %v, want git.ErrNothingDelivered", err)
	}
	if !strings.Contains(err.Error(), "nothing delivered — 0 commits ahead of origin/main") {
		t.Errorf("refusal %q does not name the delivery fact verbatim", err)
	}

	var status, prURL, prState string
	if qerr := pool.QueryRow(ctx, `
		SELECT status, COALESCE(pr_url, ''), COALESCE(pr_state, '')
		FROM tasks WHERE id = 'EMPTY'`).Scan(&status, &prURL, &prState); qerr != nil {
		t.Fatal(qerr)
	}
	if status != "pending" || prURL != "" || prState != "" {
		t.Fatalf("refused task state = status %q pr_url %q pr_state %q, want untouched pending/NULL/NULL",
			status, prURL, prState)
	}

	var note string
	if qerr := pool.QueryRow(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = 'pipeline' AND content->>'task_id' = 'EMPTY'
		ORDER BY id DESC LIMIT 1`).Scan(&note); qerr != nil {
		t.Fatalf("refusal note: %v", qerr)
	}
	for _, want := range []string{"Set-PR refused", "nothing delivered", "0 commits ahead of origin/main"} {
		if !strings.Contains(note, want) {
			t.Errorf("refusal note %q missing %q", note, want)
		}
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
	if _, err := CreateTask(ctx, pool, Task{ID: "RM", Title: "rm task"}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "RM", true)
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
	if _, err := CreateTask(ctx, pool, Task{ID: "RM2", Title: "approved, pr later"}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "RM2", true)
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
	if _, err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "A", true)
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
	if _, err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
		t.Fatal(err)
	}
	seedDeliveryWorktree(t, ctx, pool, "A", true)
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

// TestTerminalDoors_RetireTaskAgents (MAQ-437): mark-merged and mark-closed
// both resolve the task, so every agent row bound to it must stop reading as
// a live claim. Historical dead rows stay dead; a stale running/stopped row
// is retired with the flip.
func TestTerminalDoors_RetireTaskAgents(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mark     func(context.Context, *pgxpool.Pool, string) error
		wantTask string
	}{
		{"mark-merged", MarkMerged, "done"},
		{"mark-closed", MarkClosed, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := setup(t)
			ctx := context.Background()
			if _, err := CreateTask(ctx, pool, Task{ID: "A", Title: "A"}); err != nil {
				t.Fatal(err)
			}
			seedDeliveryWorktree(t, ctx, pool, "A", true)
			if err := SetPRUrl(ctx, pool, "A", "https://x/1"); err != nil {
				t.Fatal(err)
			}
			// One historical dead row and one stale live row (the unique
			// live-slot index permits exactly one non-dead row per task).
			if _, err := pool.Exec(ctx, `
				INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
				                    runner_type, cwd, window_name, started_at, last_seen, stop_requested)
				VALUES ('fixer-old', 'sess', 'fixer-old', 'fixer', 'A', 'dead',
				        'pi', '/tmp/wt', 'fixer-old', NOW(), NOW(), FALSE),
				       ('fixer-live', 'sess', 'fixer-live', 'fixer', 'A', 'running',
				        'pi', '/tmp/wt', 'fixer-live', NOW(), NOW(), FALSE)
			`); err != nil {
				t.Fatal(err)
			}

			if err := tc.mark(ctx, pool, "A"); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			var status string
			if err := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id='A'`).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantTask {
				t.Errorf("task status = %q, want %q", status, tc.wantTask)
			}
			var live int
			if err := pool.QueryRow(ctx, `
				SELECT COUNT(*) FROM agents WHERE task_id='A' AND status <> 'dead'
			`).Scan(&live); err != nil {
				t.Fatal(err)
			}
			if live != 0 {
				t.Errorf("%d non-dead agent row(s) left for the resolved task, want 0", live)
			}
		})
	}
}

func TestRelease_RetiresImplementorRow(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if _, err := CreateTask(ctx, pool, Task{ID: "R", Title: "R"}); err != nil {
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
	if _, err := CreateTask(ctx, pool, Task{ID: "R2", Title: "R2"}); err != nil {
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
	if _, err := CreateTask(ctx, pool, Task{ID: "H", Title: "H"}); err != nil {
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
	if _, err := CreateTask(ctx, pool, Task{ID: "F1", Title: "foreign deliverable"}); err != nil {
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

// TestCreateTask_OriginAndOwner (MAQ-441): the typed task surface stores the
// ADR-0027 origin fields and the durable owner edge, keeping claimed_by NULL.
func TestCreateTask_OriginAndOwner(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	var inboxID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content)
		VALUES ('coordinator', 'user', 'telegram', '{"type":"text","text":"ask"}')
		RETURNING id::text
	`).Scan(&inboxID); err != nil {
		t.Fatalf("insert inbox: %v", err)
	}

	chatID := int64(-1001)
	if _, err := CreateTask(ctx, pool, Task{
		ID: "coord-task", Title: "ask", Status: "ready",
		OriginChannel: "telegram", OriginChatID: &chatID,
		OriginThreadID: "42", OriginInboxID: &inboxID,
		OwnerAgentID: "coordinator",
	}); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	var channel, thread, owner, status string
	var chat int64
	var inbox string
	if err := pool.QueryRow(ctx, `
		SELECT origin_channel, origin_chat_id, origin_thread_id,
		       origin_inbox_id::text, owner_agent_id, status
		FROM tasks WHERE id='coord-task'
	`).Scan(&channel, &chat, &thread, &inbox, &owner, &status); err != nil {
		t.Fatalf("select origin: %v", err)
	}
	if channel != "telegram" || chat != chatID || thread != "42" || inbox != inboxID {
		t.Errorf("origin = (%q,%d,%q,%q)", channel, chat, thread, inbox)
	}
	if owner != "coordinator" {
		t.Errorf("owner = %q, want coordinator", owner)
	}
	if status != "ready" {
		t.Errorf("status = %q, want ready", status)
	}
	var claimed *string
	if err := pool.QueryRow(ctx, `SELECT claimed_by FROM tasks WHERE id='coord-task'`).Scan(&claimed); err != nil {
		t.Fatalf("select claimed_by: %v", err)
	}
	if claimed != nil {
		t.Errorf("claimed_by = %q, want NULL (owner is not the execution lease)", *claimed)
	}
}

// TestCreateTask_OriginInboxIdempotent (MAQ-441): an inbox row is the intake
// idempotency key. A redelivered ask (the sidecar drove but the ack failed)
// must converge on the already-created task instead of inserting a second one.
func TestCreateTask_OriginInboxIdempotent(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	var inboxID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content)
		VALUES ('coordinator', 'user', 'telegram', '{"type":"text","text":"ask"}')
		RETURNING id::text
	`).Scan(&inboxID); err != nil {
		t.Fatalf("insert inbox: %v", err)
	}

	firstID, err := CreateTask(ctx, pool, Task{
		ID: "ask-first", Title: "ask", Status: "ready", OriginInboxID: &inboxID,
	})
	if err != nil {
		t.Fatalf("first CreateTask: %v", err)
	}
	if firstID != "ask-first" {
		t.Fatalf("first task id = %q, want ask-first", firstID)
	}

	// Same inbox row, a different generated task id (the coordinator retry).
	secondID, err := CreateTask(ctx, pool, Task{
		ID: "ask-retry", Title: "ask retry", Status: "ready", OriginInboxID: &inboxID,
	})
	if err != nil {
		t.Fatalf("retry CreateTask: %v", err)
	}
	if secondID != "ask-first" {
		t.Fatalf("retry task id = %q, want the existing ask-first", secondID)
	}

	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM tasks WHERE origin_inbox_id = $1::uuid`, inboxID).Scan(&n); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if n != 1 {
		t.Fatalf("tasks for inbox = %d, want exactly 1", n)
	}
	var retryExists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM tasks WHERE id = 'ask-retry')`).Scan(&retryExists); err != nil {
		t.Fatalf("retry row lookup: %v", err)
	}
	if retryExists {
		t.Fatal("retry inserted a second task row")
	}
}
