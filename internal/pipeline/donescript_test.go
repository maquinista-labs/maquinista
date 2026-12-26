package pipeline

// MAQ-437: the pane completion route (scripts/maquinista-done) is a terminal
// resolve door too. These tests execute the real script against the test
// Postgres so its success branch cannot drift from db.MarkDone: the guarded
// flip lands, then the caller is released and every remaining live row bound
// to the task is retired. The max-attempt-failure branch is the pane's own
// terminal door and must leave zero non-dead rows as well. (db.RecordFailure
// has no callers; the pane script owns this route, so it is not in lockstep
// with it.)

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func scriptEnv(dsn, agentID, testCmd string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"DATABASE_URL=" + dsn,
		"AGENT_ID=" + agentID,
		"MINUANO_TEST_CMD=" + testCmd,
	}
}

func runDoneScript(t *testing.T, script, dsn, taskID, agentID, testCmd string) error {
	t.Helper()
	cmd := exec.Command("bash", script, taskID, "script regression")
	cmd.Env = scriptEnv(dsn, agentID, testCmd)
	return cmd.Run()
}

func TestDoneScript_RetiresTerminalAgents(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	ctx := context.Background()
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}

	// The caller's own row is NOT bound to the task; a stale non-dead row from
	// another round is. Success must detach the caller and retire the stale row.
	t.Run("success retires stale rows", func(t *testing.T) {
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status, claimed_by, metadata, attempt, max_attempts)
			VALUES ('ds-ok', 'done script success', 'claimed', 'caller-ok',
			        '{"ticket_issue_id":"uuid-ds-ok"}'::jsonb, 1, 3)
		`)
		execOK(t, pool, `
			INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
			                    runner_type, started_at, last_seen, stop_requested)
			VALUES ('caller-ok', 'sess', 'caller-ok', 'implementor', NULL, 'working',
			        'pi', NOW(), NOW(), FALSE),
			       ('stale-ok', 'sess', 'stale-ok', 'fixer', 'ds-ok', 'running',
			        'pi', NOW(), NOW(), FALSE)
		`)

		if err := runDoneScript(t, script, dsn, "ds-ok", "caller-ok", "true"); err != nil {
			t.Fatalf("script success branch: %v", err)
		}
		if got := taskCol(t, pool, "ds-ok", "status"); got != "review" {
			t.Errorf("task status = %q, want review", got)
		}
		var live int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM agents WHERE task_id='ds-ok' AND status <> 'dead'
		`).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if live != 0 {
			t.Errorf("%d non-dead row(s) left bound to resolved task, want 0", live)
		}
		var callerStatus, staleStatus string
		if err := pool.QueryRow(ctx, `
			SELECT status FROM agents WHERE id='caller-ok'
		`).Scan(&callerStatus); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT status FROM agents WHERE id='stale-ok'
		`).Scan(&staleStatus); err != nil {
			t.Fatal(err)
		}
		if callerStatus != "idle" {
			t.Errorf("caller status = %q, want idle", callerStatus)
		}
		if staleStatus != "dead" {
			t.Errorf("stale status = %q, want dead", staleStatus)
		}
	})

	// A replay after a retry (the first run flipped the task to review, then a
	// later step under set -e failed) must not retire the reviewer the next leg
	// bound to the task. The claim guard no-ops the whole transition, including
	// release and retire.
	t.Run("replay leaves next-leg reviewer live", func(t *testing.T) {
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status, claimed_by, metadata, attempt, max_attempts)
			VALUES ('ds-replay', 'done script replay', 'claimed', 'caller-replay',
			        '{"ticket_issue_id":"uuid-ds-replay"}'::jsonb, 1, 3)
		`)
		execOK(t, pool, `
			INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
			                    runner_type, started_at, last_seen, stop_requested)
			VALUES ('caller-replay', 'sess', 'caller-replay', 'implementor', NULL, 'working',
			        'pi', NOW(), NOW(), FALSE)
		`)

		if err := runDoneScript(t, script, dsn, "ds-replay", "caller-replay", "true"); err != nil {
			t.Fatalf("script first run: %v", err)
		}
		// The next leg spawned a reviewer against the task before the retry.
		execOK(t, pool, `
			INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
			                    runner_type, started_at, last_seen, stop_requested)
			VALUES ('reviewer-replay', 'sess', 'reviewer-replay', 'reviewer', 'ds-replay',
			        'running', 'pi', NOW(), NOW(), FALSE)
		`)

		if err := runDoneScript(t, script, dsn, "ds-replay", "caller-replay", "true"); err != nil {
			t.Fatalf("script replay: %v", err)
		}
		if got := taskCol(t, pool, "ds-replay", "status"); got != "review" {
			t.Errorf("task status = %q, want review", got)
		}
		var reviewerStatus string
		if err := pool.QueryRow(ctx, `
			SELECT status FROM agents WHERE id='reviewer-replay'
		`).Scan(&reviewerStatus); err != nil {
			t.Fatal(err)
		}
		if reviewerStatus != "running" {
			t.Errorf("next-leg reviewer status = %q, want running (replay must not retire it)", reviewerStatus)
		}
		var resultRows int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM task_context WHERE task_id='ds-replay' AND kind='result'
		`).Scan(&resultRows); err != nil {
			t.Fatal(err)
		}
		if resultRows != 1 {
			t.Errorf("result context rows = %d, want 1 (replay must not duplicate)", resultRows)
		}
	})

	// Max-attempt failure is terminal too: the caller's live bound row must be
	// detached and every remaining row retired before the script exits.
	t.Run("max-attempt failure retires caller", func(t *testing.T) {
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status, claimed_by, metadata, attempt, max_attempts)
			VALUES ('ds-fail', 'done script failure', 'claimed', 'caller-fail',
			        '{"ticket_issue_id":"uuid-ds-fail"}'::jsonb, 2, 2)
		`)
		execOK(t, pool, `
			INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
			                    runner_type, started_at, last_seen, stop_requested)
			VALUES ('caller-fail', 'sess', 'caller-fail', 'implementor', 'ds-fail', 'running',
			        'pi', NOW(), NOW(), FALSE)
		`)

		err := runDoneScript(t, script, dsn, "ds-fail", "caller-fail", "false")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("script failure branch = %v, want exit 1", err)
		}
		if got := taskCol(t, pool, "ds-fail", "status"); got != "failed" {
			t.Errorf("task status = %q, want failed", got)
		}
		var live int
		if err := pool.QueryRow(ctx, `
			SELECT COUNT(*) FROM agents WHERE task_id='ds-fail' AND status <> 'dead'
		`).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if live != 0 {
			t.Errorf("%d non-dead row(s) left bound to failed task, want 0", live)
		}
		var callerStatus string
		if err := pool.QueryRow(ctx, `
			SELECT status FROM agents WHERE id='caller-fail'
		`).Scan(&callerStatus); err != nil {
			t.Fatal(err)
		}
		if callerStatus != "idle" {
			t.Errorf("caller status = %q, want idle", callerStatus)
		}
	})

	// A non-terminal test failure requeues to ready. The pane's execution
	// lease AND the delegated owner round end together: DispatchOne skips
	// every ready row with owner_agent_id set, so leaving it behind would
	// strand a delegated task forever (MAQ-449).
	t.Run("retry failure clears delegated owner", func(t *testing.T) {
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status, claimed_by, metadata, attempt, max_attempts)
			VALUES ('ds-retry', 'done script retry', 'claimed', 'caller-retry',
			        '{"ticket_issue_id":"uuid-ds-retry"}'::jsonb, 1, 3)
		`)
		execOK(t, pool, `
			INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
			                    runner_type, started_at, last_seen, stop_requested)
			VALUES ('caller-retry', 'sess', 'caller-retry', 'implementor', 'ds-retry', 'running',
			        'pi', NOW(), NOW(), FALSE),
			       ('specialist-retry', 'sess', 'specialist-retry', 'user', NULL, 'idle',
			        'pi', NOW(), NOW(), FALSE)
		`)
		execOK(t, pool, `
			UPDATE tasks SET owner_agent_id='specialist-retry' WHERE id='ds-retry'
		`)

		err := runDoneScript(t, script, dsn, "ds-retry", "caller-retry", "false")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			t.Fatalf("script retry branch = %v, want exit 1", err)
		}
		if got := taskCol(t, pool, "ds-retry", "status"); got != "ready" {
			t.Errorf("task status = %q, want ready", got)
		}
		if got := taskCol(t, pool, "ds-retry", "COALESCE(owner_agent_id, '')"); got != "" {
			t.Errorf("owner_agent_id = %q after retry reset, want cleared", got)
		}
		if got := taskCol(t, pool, "ds-retry", "COALESCE(claimed_by, '')"); got != "" {
			t.Errorf("claimed_by = %q after retry reset, want cleared", got)
		}
	})

}

// vg1SeedDoneScriptTask creates a claimed pipeline task bound to a fresh repo
// worktree. The caller can dirty/commit the tree before running the script.
func vg1SeedDoneScriptTask(t *testing.T, pool *pgxpool.Pool, taskID, agentID string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	wt := t.TempDir()
	gitRun(t, wt, "init", "-q")
	gitRun(t, wt, "config", "user.email", "test@example.com")
	gitRun(t, wt, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "tracked.txt")
	gitRun(t, wt, "commit", "-q", "-m", "base")

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, claimed_by, metadata, worktree_path, attempt, max_attempts)
		VALUES ($1, $2, 'claimed', $3, '{"ticket_issue_id":"uuid-ds"}'::jsonb, $4, 1, 3)
	`, taskID, "done script "+taskID, agentID, wt)
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		                    runner_type, started_at, last_seen, stop_requested)
		VALUES ($1, 'sess', $1, 'implementor', NULL, 'working',
		        'pi', NOW(), NOW(), FALSE)
	`, agentID)
	return wt
}

// TestDoneScript_DirtyTreeRefused — ADR-0031 VG-1 D1 for the pane route: the
// script skips the guarded UPDATE, exits 1, records the dirty file list, and
// enqueues the one-shot refusal nudge. The task stays claimed.
func TestVG1_DoneScript_DirtyTreeRefused(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}
	wt := vg1SeedDoneScriptTask(t, pool, "ds-dirty", "caller-dirty")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err = runDoneScript(t, script, dsn, "ds-dirty", "caller-dirty", "true")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("dirty done = %v, want exit 1 refusal", err)
	}
	if got := taskCol(t, pool, "ds-dirty", "status"); got != "claimed" {
		t.Errorf("task status = %q, want claimed (no transition on refusal)", got)
	}
	var refused int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-dirty' AND kind='done_refused'
	`).Scan(&refused); err != nil {
		t.Fatal(err)
	}
	if refused != 1 {
		t.Errorf("done_refused rows = %d, want 1", refused)
	}
	var prompt string
	if err := pool.QueryRow(context.Background(), `
		SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id='caller-dirty' AND external_msg_id='nudge:ds-dirty:caller-dirty'
	`).Scan(&prompt); err != nil {
		t.Fatalf("refusal nudge: %v", err)
	}
	if !strings.Contains(prompt, "tracked.txt") {
		t.Errorf("nudge prompt = %q, want dirty file list", prompt)
	}
}

// TestDoneScript_CommitAfterEpisodeBypasses — the pane route mirrors D2: a
// commit at/after the episode start with a still-dirty tree goes to review,
// with the silent-success verdict and no refusal.
func TestVG1_DoneScript_CommitAfterEpisodeBypasses(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}
	wt := vg1SeedDoneScriptTask(t, pool, "ds-bypass", "caller-bypass")
	execOK(t, pool, `UPDATE tasks SET claimed_at=NOW() - interval '1 hour' WHERE id='ds-bypass'`)
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("episode work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "tracked.txt")
	gitRun(t, wt, "commit", "-q", "-m", "episode work")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("dirty after commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runDoneScript(t, script, dsn, "ds-bypass", "caller-bypass", "true"); err != nil {
		t.Fatalf("bypass done = %v, want success", err)
	}
	if got := taskCol(t, pool, "ds-bypass", "status"); got != "review" {
		t.Errorf("task status = %q, want review", got)
	}
	var refused int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-bypass' AND kind='done_refused'
	`).Scan(&refused); err != nil {
		t.Fatal(err)
	}
	if refused != 0 {
		t.Errorf("done_refused rows = %d, want 0 on bypass", refused)
	}
	var content string
	if err := pool.QueryRow(context.Background(), `
		SELECT content FROM task_context WHERE task_id='ds-bypass' AND kind='verdict'
		ORDER BY id DESC LIMIT 1
	`).Scan(&content); err != nil {
		t.Fatalf("silent-success verdict: %v", err)
	}
	if !strings.Contains(content, "silent_success") {
		t.Errorf("verdict = %q, want silent_success", content)
	}
}

// TestDoneScript_UntrackedOnlyPasses — untracked files are ignored by the
// pane route exactly as by the Go gate.
func TestVG1_DoneScript_UntrackedOnlyPasses(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}
	wt := vg1SeedDoneScriptTask(t, pool, "ds-untracked", "caller-untracked")
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runDoneScript(t, script, dsn, "ds-untracked", "caller-untracked", "true"); err != nil {
		t.Fatalf("untracked-only done = %v, want success", err)
	}
	if got := taskCol(t, pool, "ds-untracked", "status"); got != "review" {
		t.Errorf("task status = %q, want review", got)
	}
	var refused int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-untracked' AND kind='done_refused'
	`).Scan(&refused); err != nil {
		t.Fatal(err)
	}
	if refused != 0 {
		t.Errorf("done_refused rows = %d, want 0 (untracked ignored)", refused)
	}
	var shadow int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-untracked' AND kind='shadow_done'
	`).Scan(&shadow); err != nil {
		t.Fatal(err)
	}
	if shadow != 1 {
		t.Errorf("shadow_done rows = %d, want 1", shadow)
	}
}

// TestDoneScript_ReplayDoesNotRecordGateEvent (VG-5): the done gate_event is
// written only when the guarded UPDATE actually flips the task. A replay after
// the task already advanced must not inflate the done-gate denominator.
func TestDoneScript_ReplayDoesNotRecordGateEvent(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}
	wt := vg1SeedDoneScriptTask(t, pool, "ds-gate-replay", "caller-gate-replay")
	sha := gitRun(t, wt, "rev-parse", "HEAD")

	if err := runDoneScript(t, script, dsn, "ds-gate-replay", "caller-gate-replay", "true"); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if err := runDoneScript(t, script, dsn, "ds-gate-replay", "caller-gate-replay", "true"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	var events int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-gate-replay' AND kind='gate_event'
	`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("gate_event rows = %d, want 1 (replay must not record another)", events)
	}
	var content string
	if err := pool.QueryRow(context.Background(), `
		SELECT content FROM task_context WHERE task_id='ds-gate-replay' AND kind='gate_event'
	`).Scan(&content); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"gate":"done"`, `"outcome":"pass"`, `"sha":"` + sha + `"`, `"attempt":1`} {
		if !strings.Contains(content, want) {
			t.Errorf("done gate_event = %q, missing %q", content, want)
		}
	}
}

// TestDoneScript_NoWorktreeDoesNotRecordGateEvent (VG-5): a task without a
// worktree never had a done-gate interaction, so it records no pass event.
func TestDoneScript_NoWorktreeDoesNotRecordGateEvent(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, claimed_by, metadata, attempt, max_attempts)
		VALUES ('ds-no-wt', 'done script no worktree', 'claimed', 'caller-no-wt',
		        '{"ticket_issue_id":"uuid-ds-no-wt"}'::jsonb, 1, 3)
	`)
	if err := runDoneScript(t, script, dsn, "ds-no-wt", "caller-no-wt", "true"); err != nil {
		t.Fatalf("no-worktree done: %v", err)
	}
	var events int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-no-wt' AND kind='gate_event'
	`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("gate_event rows = %d, want 0 without a worktree", events)
	}
}

// TestDoneScript_StaleRefusalDoesNotRecordPass (VG-5): a stale would_refuse
// invocation is a no-op; it must not fall through and record a pass. The live
// refusal's event remains the only one.
func TestDoneScript_StaleRefusalDoesNotRecordPass(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}
	wt := vg1SeedDoneScriptTask(t, pool, "ds-stale-refuse", "caller-stale-refuse")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = runDoneScript(t, script, dsn, "ds-stale-refuse", "caller-stale-refuse", "true")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("live dirty done = %v, want exit 1 refusal", err)
	}
	// The task advanced to another owner; this replay is stale.
	execOK(t, pool, `UPDATE tasks SET claimed_by='next-owner' WHERE id='ds-stale-refuse'`)
	if err := runDoneScript(t, script, dsn, "ds-stale-refuse", "caller-stale-refuse", "true"); err != nil {
		t.Fatalf("stale replay: %v", err)
	}
	var events, passes int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-stale-refuse' AND kind='gate_event'
	`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='ds-stale-refuse' AND kind='gate_event' AND content LIKE '%"outcome":"pass"%'
	`).Scan(&passes); err != nil {
		t.Fatal(err)
	}
	if events != 1 || passes != 0 {
		t.Fatalf("gate_event rows = %d (pass=%d), want only the live refusal", events, passes)
	}
}
