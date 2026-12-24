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
	"testing"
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

// ADR-0031 VG-2: the pane route records the same shadow verdict as the Go
// sink, and the guarded transition still lands (log-only).
func TestDoneScript_LogsShadowVerdict(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := exec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the pane completion route shells out to it)")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	pool, dsn := testPoolDSN(t)
	script, err := filepath.Abs("../../scripts/maquinista-done")
	if err != nil {
		t.Fatal(err)
	}

	wt := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %v", args, string(out), err)
		}
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.txt")
	runGit("commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, claimed_by, metadata, worktree_path, attempt, max_attempts)
		VALUES ('ds-shadow', 'done script shadow', 'claimed', 'caller-shadow',
		        '{"ticket_issue_id":"uuid-ds-shadow"}'::jsonb, $1, 1, 3)
	`, wt)
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		                    runner_type, started_at, last_seen, stop_requested)
		VALUES ('caller-shadow', 'sess', 'caller-shadow', 'implementor', NULL, 'working',
		        'pi', NOW(), NOW(), FALSE)
	`)

	if err := runDoneScript(t, script, dsn, "ds-shadow", "caller-shadow", "true"); err != nil {
		t.Fatalf("script success branch: %v", err)
	}
	if got := taskCol(t, pool, "ds-shadow", "status"); got != "review" {
		t.Errorf("task status = %q, want review (shadow must not change behavior)", got)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM task_context WHERE task_id='ds-shadow' AND kind='shadow_done'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("shadow_done rows = %d, want 1", n)
	}
}
