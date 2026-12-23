package taskscheduler

// MAQ-449: the shell claim path (scripts/maquinista-claim) is the auto-mode
// agent's door into the queue. DispatchOne reserves owner-addressed rows for
// their delegate hand-off, so the script must honour the same reservation —
// otherwise an autonomous implementor can steal a task delegated to another
// specialist. These tests execute the real script against the test Postgres.

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestClaimScript_RespectsDelegatedOwner(t *testing.T) {
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	if _, err := osexec.LookPath("psql"); err != nil {
		t.Skip("psql not installed (the claim route shells out to it)")
	}
	pool, dsn := dbtest.PgContainerWithInitDSN(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
	ctx := context.Background()
	script, err := filepath.Abs("../../scripts/maquinista-claim")
	if err != nil {
		t.Fatal(err)
	}

	// The reserved row outranks the free one, so an unfiltered claim would
	// take it first. The agent also owns a row of its own: it may claim that.
	exec(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window)
		VALUES ('specialist-other', 's', 'w'),
		       ('claimer', 's', 'w')
	`)
	exec(t, pool, `
		INSERT INTO tasks (id, title, status, priority, owner_agent_id)
		VALUES ('claim-other', 'someone else''s ask', 'ready', 10, 'specialist-other'),
		       ('claim-mine', 'my own ask', 'ready', 1, 'claimer'),
		       ('claim-free', 'unowned ask', 'ready', 0, NULL)
	`)

	cmd := osexec.Command("bash", script)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"DATABASE_URL=" + dsn,
		"AGENT_ID=claimer",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("claim script: %v\n%s", err, out)
	}

	if got := taskStatus(t, pool, "claim-other"); got != "ready" {
		t.Errorf("foreign-owned task status = %q, want ready (reserved for its owner)", got)
	}
	var claimed string
	if err := pool.QueryRow(ctx, `
		SELECT id FROM tasks WHERE status = 'claimed'
	`).Scan(&claimed); err != nil {
		t.Fatalf("claimed row: %v", err)
	}
	// Priority picks the owner's own row before the unowned one.
	if claimed != "claim-mine" {
		t.Errorf("claimed %q, want claim-mine (the caller's own delegated row)", claimed)
	}
	if got := taskStatus(t, pool, "claim-free"); got != "ready" {
		t.Errorf("free task status = %q, want ready (only one claim per run)", got)
	}
}
