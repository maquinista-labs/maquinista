// agent_maq463_test.go — MAQ-463: KillAll is the daemon-restart park, not a
// blanket status rewrite. Only rows a restart should boot (live states) move
// to `provisioning`; stopped/archived/dead rows keep their status AND
// stop_requested, so a user-stopped agent is never resurrected by
// `maquinista stop` / `start` (or the bot's /killall path).
package agent

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestKillAllParksOnlyLiveRows(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()
	seed := func(id, status string, stopRequested bool) {
		if _, err := pool.Exec(ctx, `
			INSERT INTO agents
				(id, tmux_session, tmux_window, role, status, stop_requested,
				 window_name, started_at, last_seen)
			VALUES ($1, 'maquinista', '@7', 'user', $2, $3, $1, NOW(), NOW())
		`, id, status, stopRequested); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	seed("live-running", "running", false)
	seed("live-idle", "idle", false)
	seed("user-stopped", "stopped", false)
	seed("user-stopped-flag", "stopped", true)
	seed("archived-row", "archived", true)
	seed("dead-row", "dead", false)

	if err := KillAll(pool, "maquinista"); err != nil {
		t.Fatalf("KillAll: %v", err)
	}

	type row struct {
		status        string
		stopRequested bool
		window        string
	}
	read := func(id string) row {
		var r row
		if err := pool.QueryRow(ctx, `
			SELECT status, stop_requested, COALESCE(tmux_window,'')
			FROM agents WHERE id = $1
		`, id).Scan(&r.status, &r.stopRequested, &r.window); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return r
	}

	for _, id := range []string{"live-running", "live-idle"} {
		r := read(id)
		if r.status != "provisioning" || r.stopRequested || r.window != "" {
			t.Errorf("%s = (%s, stop=%v, window=%q), want (provisioning, false, \"\")",
				id, r.status, r.stopRequested, r.window)
		}
	}
	for _, id := range []string{"user-stopped", "user-stopped-flag"} {
		r := read(id)
		if r.status != "stopped" {
			t.Errorf("%s status = %q, want stopped (user intent survives restart)", id, r.status)
		}
	}
	if r := read("user-stopped-flag"); !r.stopRequested {
		t.Error("user-stopped-flag lost stop_requested across KillAll")
	}
	if r := read("archived-row"); r.status != "archived" || !r.stopRequested {
		t.Errorf("archived-row = (%s, stop=%v), want (archived, true)", r.status, r.stopRequested)
	}
	if r := read("dead-row"); r.status != "dead" {
		t.Errorf("dead-row status = %q, want dead", r.status)
	}
}
