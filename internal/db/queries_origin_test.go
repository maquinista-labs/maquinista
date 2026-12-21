package db

// MAQ-441 (ADR-0027): the `maquinista add` intake path writes origin/owner
// stamps in the same INSERT as the task. These tests cover the two hardening
// properties the review called out: origin-inbox idempotency and a missing
// task not silently accepting an origin stamp.

import (
	"context"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestCreateTaskWithOriginIdempotent(t *testing.T) {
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

	chatID := int64(-1001)
	origin := &TaskOrigin{
		Channel:      "telegram",
		ChatID:       &chatID,
		ThreadID:     "42",
		InboxID:      &inboxID,
		OwnerAgentID: "coordinator",
	}

	id, created, err := CreateTaskWithOrigin(pool, "ask-first", "ask", "", 5, nil, nil, false, origin)
	if err != nil {
		t.Fatalf("first CreateTaskWithOrigin: %v", err)
	}
	if !created || id != "ask-first" {
		t.Fatalf("first = (%q, created=%v), want (ask-first, true)", id, created)
	}

	// A retry with a different generated id must converge on the first task.
	retryID, created, err := CreateTaskWithOrigin(pool, "ask-retry", "ask retry", "", 5, nil, nil, false, origin)
	if err != nil {
		t.Fatalf("retry CreateTaskWithOrigin: %v", err)
	}
	if created || retryID != "ask-first" {
		t.Fatalf("retry = (%q, created=%v), want (ask-first, false)", retryID, created)
	}

	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM tasks WHERE origin_inbox_id = $1::uuid`, inboxID).Scan(&n); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if n != 1 {
		t.Fatalf("tasks for inbox = %d, want exactly 1", n)
	}

	var channel, thread, owner string
	var chat int64
	if err := pool.QueryRow(ctx, `
		SELECT origin_channel, origin_chat_id, origin_thread_id, owner_agent_id
		FROM tasks WHERE id = 'ask-first'
	`).Scan(&channel, &chat, &thread, &owner); err != nil {
		t.Fatalf("select origin: %v", err)
	}
	if channel != "telegram" || chat != chatID || thread != "42" || owner != "coordinator" {
		t.Errorf("origin = (%q,%d,%q,%q)", channel, chat, thread, owner)
	}
}

func TestCreateTaskWithOriginBadStampLeavesNoRow(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()

	_, _, err := CreateTaskWithOrigin(pool, "bad-owner", "ask", "", 5, nil, nil, false,
		&TaskOrigin{OwnerAgentID: "no-such-agent"})
	if err == nil {
		t.Fatal("CreateTaskWithOrigin accepted an unknown owner agent")
	}

	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM tasks WHERE id = 'bad-owner')`).Scan(&exists); err != nil {
		t.Fatalf("task lookup: %v", err)
	}
	if exists {
		t.Fatal("failed origin stamp left a partial task row")
	}
}

func TestSetTaskOriginMissingTask(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}

	err := SetTaskOrigin(pool, "no-such-task", "", nil, "", nil, "")
	if err == nil || !strings.Contains(err.Error(), "no task") {
		t.Fatalf("SetTaskOrigin on missing task = %v, want a no-task error", err)
	}
}
