package db

// Migration 065 (MAQ-441 / ADR-0027 Option A): an asking inbox row may own at
// most one task. The partial unique index is the durable half of the intake
// contract — CreateTask turns its conflict into an idempotent lookup.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration065_OriginInboxUnique(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()

	var inboxID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content)
		VALUES ('coordinator', 'user', 'telegram', '{"type":"text","text":"ask"}')
		RETURNING id::text
	`).Scan(&inboxID); err != nil {
		t.Fatalf("insert inbox: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, origin_inbox_id)
		VALUES ('t-ask', 'ask', $1::uuid)
	`, inboxID); err != nil {
		t.Fatalf("first task insert: %v", err)
	}

	_, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, origin_inbox_id)
		VALUES ('t-duplicate', 'second ask', $1::uuid)
	`, inboxID)
	if err == nil {
		t.Fatal("second task for the same origin inbox was accepted")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("duplicate origin inbox error = %v, want unique violation 23505", err)
	}

	// NULL origins stay unrestricted (CLI / ticket tasks).
	if _, err := pool.Exec(ctx,
		`INSERT INTO tasks (id, title) VALUES ('t-cli-a', 'a'), ('t-cli-b', 'b')`); err != nil {
		t.Fatalf("originless tasks rejected: %v", err)
	}
}
