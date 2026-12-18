package db

// Migration 059 (MAQ-387): channels substrate — tables exist, no rows are
// backfilled, membership identity is per (channel, kind, id), and inbox/outbox
// rows can carry a nullable channel destination without changing old writes.

import (
	"context"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration059_ChannelsSubstrate(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()

	for _, tbl := range []string{"channels", "channel_members"} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.tables
				WHERE table_schema='public' AND table_name=$1
			)`, tbl).Scan(&exists); err != nil {
			t.Fatalf("table lookup %s: %v", tbl, err)
		}
		if !exists {
			t.Fatalf("table %s not present", tbl)
		}
	}

	// S-1b is substrate only: no Telegram bindings are rewritten into channels.
	var channelCount, memberCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM channels`).Scan(&channelCount); err != nil {
		t.Fatalf("channels count: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM channel_members`).Scan(&memberCount); err != nil {
		t.Fatalf("channel_members count: %v", err)
	}
	if channelCount != 0 || memberCount != 0 {
		t.Fatalf("zero-backfill violated: channels=%d members=%d", channelCount, memberCount)
	}

	var channelID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO channels (slug, name)
		VALUES ('general', 'General')
		RETURNING id`).Scan(&channelID); err != nil {
		t.Fatalf("insert channel: %v", err)
	}

	// Humans and agents share the membership universe (F-1/F-5 shape).
	if _, err := pool.Exec(ctx, `
		INSERT INTO channel_members (channel_id, member_kind, member_id, role)
		VALUES ($1, 'user', 'u-1', 'owner'),
		       ($1, 'agent', 'a-1', 'member')`, channelID); err != nil {
		t.Fatalf("insert members: %v", err)
	}

	_, err := pool.Exec(ctx, `
		INSERT INTO channel_members (channel_id, member_kind, member_id)
		VALUES ($1, 'user', 'u-1')`, channelID)
	if err == nil {
		t.Fatal("expected membership duplicate to violate the primary key")
	}

	// A channel is a destination stamp on the existing message rows, not a
	// second timeline. Old writers omit channel_id; new writers may set it.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('a-1', 's', 'w')`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	var inboxID, outboxID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, content)
		VALUES ('a-1', 'user', '{"type":"text","text":"legacy"}'::jsonb)
		RETURNING id`).Scan(&inboxID); err != nil {
		t.Fatalf("legacy inbox insert: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_outbox (agent_id, content)
		VALUES ('a-1', '{"type":"text","text":"legacy"}'::jsonb)
		RETURNING id`).Scan(&outboxID); err != nil {
		t.Fatalf("legacy outbox insert: %v", err)
	}
	var stamped *string
	if err := pool.QueryRow(ctx, `
		SELECT channel_id FROM agent_inbox WHERE id=$1`, inboxID).Scan(&stamped); err != nil {
		t.Fatalf("legacy inbox channel stamp: %v", err)
	}
	if stamped != nil {
		t.Fatalf("legacy inbox channel_id = %q, want NULL", *stamped)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, channel_id, content)
		VALUES ('a-1', 'user', $1, '{"type":"text","text":"in channel"}'::jsonb)`, channelID); err != nil {
		t.Fatalf("channel inbox insert: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_outbox (agent_id, channel_id, content)
		VALUES ('a-1', $1, '{"type":"text","text":"in channel"}'::jsonb)`, channelID); err != nil {
		t.Fatalf("channel outbox insert: %v", err)
	}
	var inboxChannel, outboxChannel string
	if err := pool.QueryRow(ctx, `
		SELECT channel_id FROM agent_inbox WHERE channel_id=$1 LIMIT 1`, channelID).Scan(&inboxChannel); err != nil {
		t.Fatalf("channel inbox stamp: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT channel_id FROM agent_outbox WHERE channel_id=$1 LIMIT 1`, channelID).Scan(&outboxChannel); err != nil {
		t.Fatalf("channel outbox stamp: %v", err)
	}
	if inboxChannel != channelID || outboxChannel != channelID {
		t.Fatalf("channel stamps: inbox=%s outbox=%s want %s", inboxChannel, outboxChannel, channelID)
	}
}
