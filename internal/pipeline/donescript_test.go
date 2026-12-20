package pipeline

// MAQ-437: the pane completion route (scripts/maquinista-done) is a terminal
// resolve door too. These tests execute the real script against the test
// Postgres so its success and max-attempt-failure branches cannot drift from
// db.MarkDone/db.RecordFailure: both must leave zero non-dead agent rows
// bound to the resolved task.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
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
	pool, dsn := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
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
}
