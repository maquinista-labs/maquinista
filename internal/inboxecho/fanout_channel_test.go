package inboxecho

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// TestProcessOne_SkipsChannelStampedInbox pins the web-only delivery rule for
// channel posts: a dashboard message stamped with channel_id is read by the
// dashboard directly and must not be mirrored to member agents' Telegram
// topics by the inbox echo fanout. The outbound relay applies the same rule
// to channel-stamped outbox rows.
func TestProcessOne_SkipsChannelStampedInbox(t *testing.T) {
	// PgContainerWithInit retries once on a replacement container when the
	// shared postmaster exits mid-migration (gate infra hiccup).
	pool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		ctx := context.Background()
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
		var channelID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO channels (slug, name, kind, created_by)
			VALUES ('echo-room', 'Echo Room', 'channel', 'operator')
			RETURNING id::text
		`).Scan(&channelID); err != nil {
			return fmt.Errorf("insert channel: %w", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content, channel_id)
			VALUES ('echo-a', 'user', 'dashboard', '{"type":"text","text":"web only"}'::jsonb, $1)
		`, channelID); err != nil {
			return fmt.Errorf("seed channel inbox: %w", err)
		}
		return nil
	})
	ctx := context.Background()

	processed, err := ProcessOne(ctx, pool, "test-worker")
	if err != nil {
		t.Fatalf("ProcessOne: %v", err)
	}
	if processed {
		t.Error("ProcessOne claimed a channel-stamped inbox row; want it left for the dashboard")
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM inbox_echoes`).Scan(&n); err != nil {
		t.Fatalf("count echoes: %v", err)
	}
	if n != 0 {
		t.Errorf("inbox_echoes rows=%d, want 0 (web-only channel post)", n)
	}

	// A plain dashboard row still fans out: the guard only excludes
	// channel-stamped rows.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content)
		VALUES ('echo-a', 'user', 'dashboard', '{"type":"text","text":"mirror me"}'::jsonb)
	`); err != nil {
		t.Fatalf("seed plain inbox: %v", err)
	}
	processed, err = ProcessOne(ctx, pool, "test-worker")
	if err != nil {
		t.Fatalf("ProcessOne plain row: %v", err)
	}
	if !processed {
		t.Fatal("ProcessOne skipped a plain dashboard inbox row")
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM inbox_echoes`).Scan(&n); err != nil {
		t.Fatalf("count echoes: %v", err)
	}
	if n != 1 {
		t.Errorf("inbox_echoes rows=%d, want 1 for the plain dashboard row", n)
	}
}
