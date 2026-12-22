package inboxecho

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// TestRun_FanoutListenerOutsidePool is the MAQ-372 regression for the inbox
// echo fanout: its LISTEN connection must be dedicated, not a checked-out
// pool slot. With MaxConns=1 the old pool.Acquire listener deadlocked every
// ProcessOne call; the dedicated listener leaves the single pool slot free
// for the drain work.
func TestRun_FanoutListenerOutsidePool(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// PgContainerWithInit retries once on a replacement container when the
	// shared postmaster exits mid-migration (gate infra hiccup).
	adminPool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		if _, err := db.RunMigrations(pool); err != nil {
			return fmt.Errorf("migrations: %w", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('echo-a','s','w')
		`); err != nil {
			return fmt.Errorf("seed agent: %w", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO topic_agent_bindings
				(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
			VALUES (42, 'echo-a', 'owner', 'u1', '42', -1001)
		`); err != nil {
			return fmt.Errorf("seed binding: %w", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content)
			VALUES ('echo-a', 'user', 'dashboard', '{"type":"text","text":"hello"}'::jsonb)
		`); err != nil {
			return fmt.Errorf("seed inbox: %w", err)
		}
		return nil
	})
	dsn := adminPool.Config().ConnString()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("pool config: %v", err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("limited pool: %v", err)
	}
	t.Cleanup(pool.Close)

	done := make(chan error, 1)
	go func() { done <- Run(ctx, pool, "test-worker") }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := adminPool.QueryRow(ctx, `SELECT count(*) FROM inbox_echoes`).Scan(&n); err != nil {
			t.Fatalf("count echoes: %v", err)
		}
		if n == 1 {
			cancel()
			<-done
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatal("fanout never produced an inbox_echo with MaxConns=1 (listener consumed the only pool slot)")
}
