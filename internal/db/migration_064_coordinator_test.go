package db

// Migration 064 (MAQ-441 / ADR-0027 Option A): coordinator agent seed and
// narrowed soul contract. The task origin schema itself is covered by the
// MAQ-442 migration (063_task_origin_projector.sql), whose columns this test
// still verifies as the integration contract.

import (
	"context"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration064_CoordinatorCore(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()

	// Origin/owner columns are first-class, nullable task columns.
	for _, col := range []string{
		"origin_channel", "origin_chat_id", "origin_thread_id",
		"origin_inbox_id", "owner_agent_id",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name='tasks' AND column_name=$1
				  AND is_nullable='YES'
			)`, col).Scan(&exists); err != nil {
			t.Fatalf("tasks.%s lookup: %v", col, err)
		}
		if !exists {
			t.Errorf("tasks.%s missing or NOT NULL", col)
		}
	}

	// The origin-thread index exists for the projector follow-up.
	var indexDef string
	if err := pool.QueryRow(ctx, `
		SELECT indexdef FROM pg_indexes
		WHERE tablename='tasks' AND indexname='idx_tasks_origin_thread'
	`).Scan(&indexDef); err != nil {
		t.Fatalf("origin index lookup: %v", err)
	}
	if !strings.Contains(indexDef, "origin_thread_id") || !strings.Contains(indexDef, "created_at") {
		t.Errorf("origin index = %q, want origin_thread_id + created_at", indexDef)
	}

	// The one persistent coordinator agent is seeded from the coordinator
	// template and bound to a normal user pane.
	var id, handle, role, status, templateID string
	if err := pool.QueryRow(ctx, `
		SELECT a.id, COALESCE(a.handle,''), a.role, a.status,
		       COALESCE(s.template_id,'')
		FROM agents a LEFT JOIN agent_souls s ON s.agent_id = a.id
		WHERE a.id='coordinator'
	`).Scan(&id, &handle, &role, &status, &templateID); err != nil {
		t.Fatalf("coordinator agent lookup: %v", err)
	}
	if id != "coordinator" || handle != "coordinator" || role != "user" || status != "stopped" {
		t.Errorf("coordinator row = (%q,%q,%q,%q)", id, handle, role, status)
	}
	if templateID != "coordinator" {
		t.Errorf("coordinator soul template = %q, want coordinator", templateID)
	}

	// The soul template carries the narrowed intake contract.
	var goal, truths, boundaries string
	if err := pool.QueryRow(ctx, `
		SELECT goal, core_truths, boundaries FROM soul_templates WHERE id='coordinator'
	`).Scan(&goal, &truths, &boundaries); err != nil {
		t.Fatalf("coordinator template lookup: %v", err)
	}
	for _, want := range []string{"exactly one task", "at most ONE clarifying question", "owner_agent_id", "A2A"} {
		if !strings.Contains(goal, want) {
			t.Errorf("coordinator goal missing %q: %q", want, goal)
		}
	}
	if !strings.Contains(truths, "origin") || !strings.Contains(truths, "owner-agent") {
		t.Errorf("coordinator core_truths missing origin/owner contract: %q", truths)
	}
	if !strings.Contains(boundaries, "Do not write or edit code") {
		t.Errorf("coordinator boundaries missing no-implementation contract: %q", boundaries)
	}

	// A task can carry both edges; the FK targets are real rows.
	var inboxID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content)
		VALUES ('coordinator', 'user', 'telegram', '{"type":"text","text":"ask"}')
		RETURNING id::text
	`).Scan(&inboxID); err != nil {
		t.Fatalf("insert origin inbox: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks
			(id, title, origin_channel, origin_chat_id, origin_thread_id,
			 origin_inbox_id, owner_agent_id)
		VALUES ('t-origin', 'ask', 'telegram', -100, '42', CAST($1 AS text)::uuid, 'coordinator')
	`, inboxID); err != nil {
		t.Fatalf("insert task with origin: %v", err)
	}

	// Nullable means bridgeless tasks still insert cleanly.
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title) VALUES ('t-noorigin', 'cli task')
	`); err != nil {
		t.Fatalf("insert task without origin: %v", err)
	}
}
