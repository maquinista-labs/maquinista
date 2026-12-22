package a2a

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/soul"
)

func delegationSetup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role)
		VALUES ('planner','s','wp','planner','user')
	`); err != nil {
		t.Fatal(err)
	}
	// Migration 064 seeds the coordinator row and its soul; only the
	// specialist needs a row here.
	if err := soul.CreateFromTemplate(ctx, pool, "planner", "planner", soul.Overrides{}); err != nil {
		t.Fatalf("planner soul: %v", err)
	}
	return pool
}

func TestSendToAgent_DeliversAndIsIdempotent(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	first, err := SendToAgent(ctx, pool, "alpha", "beta", "hello peer", "send:test-1")
	if err != nil {
		t.Fatalf("SendToAgent: %v", err)
	}
	if first.InboxID.String() == "" || first.ConversationID.String() == "" {
		t.Fatalf("empty delivery ids: %+v", first)
	}

	var fromKind, fromID, origin string
	if err := pool.QueryRow(ctx, `
		SELECT from_kind, from_id, origin_channel FROM agent_inbox WHERE id=$1
	`, first.InboxID).Scan(&fromKind, &fromID, &origin); err != nil {
		t.Fatal(err)
	}
	if fromKind != "agent" || fromID != "alpha" || origin != "a2a" {
		t.Errorf("inbox row = %s/%s/%s, want agent/alpha/a2a", fromKind, fromID, origin)
	}

	var kind string
	if err := pool.QueryRow(ctx, `
		SELECT kind FROM conversations WHERE id=$1
	`, first.ConversationID).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "a2a" {
		t.Errorf("conversation kind = %q, want a2a", kind)
	}

	// The same idempotency key must converge on the first row, not duplicate.
	replay, err := SendToAgent(ctx, pool, "alpha", "beta", "hello peer", "send:test-1")
	if err != nil {
		t.Fatalf("SendToAgent replay: %v", err)
	}
	if replay.InboxID != first.InboxID || replay.ConversationID != first.ConversationID {
		t.Errorf("replay ids = %+v, want %+v", replay, first)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id='send:test-1'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("delivery rows = %d, want 1", n)
	}
}

func TestDelegateTask_StampsOwnerAndCarriesTaskID(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, body, status, origin_channel, origin_chat_id, origin_thread_id)
		VALUES ('t-delegate', 'Fix the parser', 'The parser drops the last token.', 'ready',
		        'telegram', -100, '42')
	`); err != nil {
		t.Fatal(err)
	}

	d, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-delegate",
		Instruction: "Plan the parser fix.",
	})
	if err != nil {
		t.Fatalf("DelegateTask: %v", err)
	}
	if d.AgentID != "planner" || d.TaskID != "t-delegate" {
		t.Fatalf("delegation = %+v", d)
	}

	var owner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id='t-delegate'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "planner" {
		t.Errorf("task owner = %q, want planner", owner)
	}

	var content []byte
	if err := pool.QueryRow(ctx,
		`SELECT content FROM agent_inbox WHERE id=$1`, d.InboxID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	text := string(content)
	for _, want := range []string{"t-delegate", "Plan the parser fix.", "planner"} {
		if !strings.Contains(text, want) {
			t.Errorf("delegation text missing %q: %s", want, text)
		}
	}

	var notes int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='t-delegate' AND kind='delegation'
	`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Errorf("delegation context rows = %d, want 1", notes)
	}

	// A replay with the default idempotency key does not mint a second inbox
	// row or a second audit note.
	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-delegate",
	}); err != nil {
		t.Fatalf("DelegateTask replay: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE agent_id='planner' AND from_id='coordinator' AND origin_channel='a2a'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("planner inbox rows = %d, want 1 after replay", n)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='t-delegate' AND kind='delegation'
	`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Errorf("delegation context rows = %d, want 1 after replay", notes)
	}
}

func TestDelegateTask_RequiresAllowDelegation(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := soul.CreateFromTemplate(ctx, pool, "alpha", "", soul.Overrides{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES ('t-denied', 'Nope', 'ready')
	`); err != nil {
		t.Fatal(err)
	}
	_, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "alpha", To: "beta", TaskID: "t-denied",
	})
	if !errors.Is(err, ErrDelegationDenied) {
		t.Fatalf("want ErrDelegationDenied, got %v", err)
	}
}

func TestDelegateTask_RejectsDifferentOwner(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, owner_agent_id)
		VALUES ('t-owned', 'Owned', 'ready', 'coordinator')
	`); err != nil {
		t.Fatal(err)
	}
	_, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-owned",
	})
	if !errors.Is(err, ErrTaskOwned) {
		t.Fatalf("want ErrTaskOwned, got %v", err)
	}
}
