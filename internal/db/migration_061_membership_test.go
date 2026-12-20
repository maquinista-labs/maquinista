package db

// Migration 061 (MAQ-383): membership foundation — users identity table,
// agents.owner_user_id canonical edge, backfill defaults, and the owner-binding
// trigger that keeps the edge fresh. The migration itself must not change
// routing behavior, so the assertions here are schema + ownership only.

import (
	"context"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration061_MembershipFoundation(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	ctx := context.Background()

	// users exists with the identity shape and the baseline owner row.
	for _, col := range []string{
		"id", "handle", "display_name", "kind", "telegram_user_id",
		"operator_id", "created_at", "updated_at",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name='users' AND column_name=$1
			)`, col).Scan(&exists); err != nil {
			t.Fatalf("users.%s lookup: %v", col, err)
		}
		if !exists {
			t.Errorf("users.%s missing", col)
		}
	}
	var ownerCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE id='owner'`).Scan(&ownerCount); err != nil {
		t.Fatalf("count owner user: %v", err)
	}
	if ownerCount != 1 {
		t.Errorf("baseline owner user count = %d, want 1", ownerCount)
	}

	// New agents default to the owner identity (zero behavior change while no
	// membership-specific code runs).
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status)
		VALUES ('legacy-agent', 's', 'w', 'stopped')`); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `
		SELECT owner_user_id FROM agents WHERE id='legacy-agent'`).Scan(&owner); err != nil {
		t.Fatalf("select owner_user_id: %v", err)
	}
	if owner != "owner" {
		t.Errorf("default owner_user_id = %q, want owner", owner)
	}

	// Regression: 059 must leave migration 042's ledger attribution untouched.
	// A turn from an agent with no inbox origin and no owner binding stays
	// unattributed even though the canonical owner defaults to 'owner'.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status)
		VALUES ('ledger-agent', 's', 'lw', 'stopped')`); err != nil {
		t.Fatalf("insert ledger agent: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_turn_costs
			(agent_id, model, input_tokens, output_tokens, cache_read, cache_write,
			 input_usd_cents, output_usd_cents, started_at, finished_at)
		VALUES ('ledger-agent', 'ledger-model', 1, 0, 0, 0, 1, 0, NOW(), NOW())`); err != nil {
		t.Fatalf("insert ledger turn: %v", err)
	}
	var ledgerUser *string
	if err := pool.QueryRow(ctx, `
		SELECT user_id FROM cost_ledger WHERE agent_id='ledger-agent'`).Scan(&ledgerUser); err != nil {
		t.Fatalf("select ledger user: %v", err)
	}
	if ledgerUser != nil {
		t.Errorf("unbound turn ledger user = %q, want NULL", *ledgerUser)
	}

	// An owner binding syncs the canonical edge and materializes the user.
	if _, err := pool.Exec(ctx, `
		INSERT INTO topic_agent_bindings
			(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES (42, 'legacy-agent', 'owner', '12345', '42', -42)`); err != nil {
		t.Fatalf("insert owner binding: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT owner_user_id FROM agents WHERE id='legacy-agent'`).Scan(&owner); err != nil {
		t.Fatalf("select synced owner: %v", err)
	}
	if owner != "12345" {
		t.Errorf("binding owner_user_id = %q, want 12345", owner)
	}
	var userHandle string
	var telegramID int64
	if err := pool.QueryRow(ctx, `
		SELECT handle, telegram_user_id FROM users WHERE id='12345'`).Scan(&userHandle, &telegramID); err != nil {
		t.Fatalf("select binding user: %v", err)
	}
	if userHandle != "user-12345" || telegramID != 12345 {
		t.Errorf("user row = (%q, %d), want (user-12345, 12345)", userHandle, telegramID)
	}

	// Observer bindings never confer ownership.
	if _, err := pool.Exec(ctx, `
		INSERT INTO topic_agent_bindings
			(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES (43, 'legacy-agent', 'observer', '999', '43', -43)`); err != nil {
		t.Fatalf("insert observer binding: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT owner_user_id FROM agents WHERE id='legacy-agent'`).Scan(&owner); err != nil {
		t.Fatalf("select owner after observer: %v", err)
	}
	if owner != "12345" {
		t.Errorf("observer binding changed owner to %q", owner)
	}

	// Ownership is intentionally sticky: demoting or deleting the owner
	// binding leaves the canonical agent→owner edge intact for session caps
	// and future permissions. Only an explicit membership operation reassigns
	// it.
	if _, err := pool.Exec(ctx, `
		UPDATE topic_agent_bindings SET binding_type='observer'
		WHERE topic_id=42 AND agent_id='legacy-agent'`); err != nil {
		t.Fatalf("demote owner binding: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT owner_user_id FROM agents WHERE id='legacy-agent'`).Scan(&owner); err != nil {
		t.Fatalf("select owner after demotion: %v", err)
	}
	if owner != "12345" {
		t.Errorf("demoted owner binding changed owner to %q", owner)
	}
	if _, err := pool.Exec(ctx, `
		DELETE FROM topic_agent_bindings WHERE topic_id=42 AND agent_id='legacy-agent'`); err != nil {
		t.Fatalf("delete owner binding: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT owner_user_id FROM agents WHERE id='legacy-agent'`).Scan(&owner); err != nil {
		t.Fatalf("select owner after delete: %v", err)
	}
	if owner != "12345" {
		t.Errorf("deleted owner binding changed owner to %q", owner)
	}
	// Restore the owner binding for the re-apply/backfill assertion below.
	if _, err := pool.Exec(ctx, `
		INSERT INTO topic_agent_bindings
			(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES (42, 'legacy-agent', 'owner', '12345', '42', -42)`); err != nil {
		t.Fatalf("restore owner binding: %v", err)
	}

	// Dashboard operators share the membership universe.
	if _, err := pool.Exec(ctx, `
		INSERT INTO operator_credentials (username, pbkdf2_hash, salt)
		VALUES ('dash-op', 'hash', 'salt')`); err != nil {
		t.Fatalf("insert operator: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, handle, kind, operator_id)
		SELECT 'dashboard:' || username, 'dashboard:' || username, 'human', id
		FROM operator_credentials WHERE username='dash-op'`); err != nil {
		t.Fatalf("link operator identity: %v", err)
	}
	var linked bool
	if err := pool.QueryRow(ctx, `
		SELECT operator_id IS NOT NULL FROM users WHERE id='dashboard:dash-op'`).Scan(&linked); err != nil {
		t.Fatalf("select dashboard identity: %v", err)
	}
	if !linked {
		t.Error("dashboard identity missing operator_id")
	}

	// Re-applying 061 must backfill a pre-existing owner binding over the
	// column default (the upgrade path for databases written before S-4a).
	if _, err := pool.Exec(ctx, `UPDATE agents SET owner_user_id='owner' WHERE id='legacy-agent'`); err != nil {
		t.Fatalf("reset owner: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM schema_migrations WHERE filename='061_membership_foundation.sql'`); err != nil {
		t.Fatalf("unmark migration: %v", err)
	}
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("re-run migration 061: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT owner_user_id FROM agents WHERE id='legacy-agent'`).Scan(&owner); err != nil {
		t.Fatalf("select backfilled owner: %v", err)
	}
	if owner != "12345" {
		t.Errorf("backfilled owner = %q, want 12345", owner)
	}
}
