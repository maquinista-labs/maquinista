package db

// Migration 051 (MAQ-320): task_outbox — the work-plane outbox. Covers the
// duplicate-intent rejection (OUT-02), claim ordering + per-task
// single-flight (OUT-04), the fail/retry ledger (OUT-07), stale-claim
// reclaim (daemon restart self-heal), and the ready_to_merge invariant
// probe (ghost-card detection).

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func outboxPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return pool
}

func seedOutboxTask(t *testing.T, pool *pgxpool.Pool, id, status string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status) VALUES ($1, $2, $3)`,
		id, "task "+id, status); err != nil {
		t.Fatalf("seed task %s: %v", id, err)
	}
}

func enqueueIntent(t *testing.T, pool *pgxpool.Pool, taskID, kind string) {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(context.Background())
	if err := EnqueueOutboxIntent(context.Background(), tx, taskID, kind); err != nil {
		t.Fatalf("EnqueueOutboxIntent: %v", err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func countIntents(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM task_outbox`).Scan(&n); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	return n
}

// TestMigration051_OutboxIntentDedup: OUT-02 — a second live enqueue for
// the same (task, kind) is a no-op via the partial unique index; a DONE
// intent does not block a future live one.
func TestMigration051_OutboxIntentDedup(t *testing.T) {
	pool := outboxPool(t)
	ctx := context.Background()
	seedOutboxTask(t, pool, "ob-dedup", "ready_to_merge")

	enqueueIntent(t, pool, "ob-dedup", "open_pr")
	enqueueIntent(t, pool, "ob-dedup", "open_pr") // duplicate live — no-op
	if n := countIntents(t, pool); n != 1 {
		t.Fatalf("intents = %d, want 1 (ON CONFLICT no-op)", n)
	}

	// Mark the intent done, then a fresh live enqueue must land again.
	var id int64
	if err := pool.QueryRow(ctx, `SELECT id FROM task_outbox`).Scan(&id); err != nil {
		t.Fatalf("select intent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE task_outbox SET status='done', done_at=now() WHERE id=$1`, id); err != nil {
		t.Fatalf("complete intent: %v", err)
	}
	enqueueIntent(t, pool, "ob-dedup", "open_pr")
	if n := countIntents(t, pool); n != 2 {
		t.Fatalf("intents = %d, want 2 (done does not block a new live intent)", n)
	}
}

// TestMigration051_ClaimOldestFirstSingleFlight: OUT-04 — claims are oldest
// first and at most one intent per task is claimed per round.
func TestMigration051_ClaimOldestFirstSingleFlight(t *testing.T) {
	pool := outboxPool(t)
	ctx := context.Background()
	seedOutboxTask(t, pool, "ob-a", "ready_to_merge")
	seedOutboxTask(t, pool, "ob-b", "ready_to_merge")

	// ob-a gets TWO live intents (different kinds): single-flight must pick
	// exactly one of them. ob-b gets one, aged OLDER so ordering is checked.
	enqueueIntent(t, pool, "ob-a", "open_pr")
	enqueueIntent(t, pool, "ob-a", "notify")
	enqueueIntent(t, pool, "ob-b", "open_pr")
	if _, err := pool.Exec(ctx,
		`UPDATE task_outbox SET created_at = now() - interval '5 minutes' WHERE task_id = 'ob-b'`); err != nil {
		t.Fatalf("age ob-b: %v", err)
	}

	got, err := ClaimOutboxIntents(ctx, pool, 10)
	if err != nil {
		t.Fatalf("ClaimOutboxIntents: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("claimed %d, want 2 (one per task)", len(got))
	}
	if got[0].TaskID != "ob-b" {
		t.Fatalf("first claimed = %s, want ob-b (oldest first)", got[0].TaskID)
	}
	if got[1].TaskID != "ob-a" {
		t.Fatalf("second claimed = %s, want ob-a", got[1].TaskID)
	}
	if got[0].Status != "running" || got[0].ClaimedAt == nil {
		t.Fatalf("claimed row not running/stamped: %+v", got[0])
	}

	// A second claim round must not re-claim the still-running rows.
	got2, err := ClaimOutboxIntents(ctx, pool, 10)
	if err != nil {
		t.Fatalf("ClaimOutboxIntents 2: %v", err)
	}
	if len(got2) != 0 {
		t.Fatalf("re-claimed %d running intents, want 0", len(got2))
	}
}

// TestMigration051_FailIncrementsAttempts: OUT-07 — fail re-parks as
// pending with attempts+1 and the row is claimable again.
func TestMigration051_FailIncrementsAttempts(t *testing.T) {
	pool := outboxPool(t)
	ctx := context.Background()
	seedOutboxTask(t, pool, "ob-fail", "ready_to_merge")
	enqueueIntent(t, pool, "ob-fail", "open_pr")

	got, err := ClaimOutboxIntents(ctx, pool, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("claim: %v (len %d)", err, len(got))
	}
	attempts, err := FailOutboxIntent(ctx, pool, got[0].ID, "ob-fail")
	if err != nil {
		t.Fatalf("FailOutboxIntent: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	var status string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM task_outbox WHERE id=$1`, got[0].ID).Scan(&status); err != nil {
		t.Fatalf("select status: %v", err)
	}
	if status != "pending" {
		t.Fatalf("status = %s, want pending (re-parked)", status)
	}
}

// TestMigration051_StaleReclaim: a 'running' row whose claimed_at is older
// than the 10-minute stale window is claimable again (daemon restart).
func TestMigration051_StaleReclaim(t *testing.T) {
	pool := outboxPool(t)
	ctx := context.Background()
	seedOutboxTask(t, pool, "ob-stale", "ready_to_merge")
	enqueueIntent(t, pool, "ob-stale", "open_pr")

	got, err := ClaimOutboxIntents(ctx, pool, 1)
	if err != nil || len(got) != 1 {
		t.Fatalf("claim: %v (len %d)", err, len(got))
	}
	if _, err := pool.Exec(ctx,
		`UPDATE task_outbox SET claimed_at = now() - interval '11 minutes' WHERE id=$1`,
		got[0].ID); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	re, err := ClaimOutboxIntents(ctx, pool, 1)
	if err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if len(re) != 1 || re[0].ID != got[0].ID {
		t.Fatalf("stale row not reclaimed: %+v", re)
	}
}

// TestMigration051_ReadyToMergeWithoutIntent: the invariant probe returns
// seeded ghost rows (ready_to_merge with no open_pr intent) and nothing
// else.
func TestMigration051_ReadyToMergeWithoutIntent(t *testing.T) {
	pool := outboxPool(t)
	seedOutboxTask(t, pool, "ob-ghost", "ready_to_merge")
	seedOutboxTask(t, pool, "ob-covered", "ready_to_merge")
	enqueueIntent(t, pool, "ob-covered", "open_pr")
	seedOutboxTask(t, pool, "ob-other", "review") // not ready_to_merge — ignored

	got, err := ReadyToMergeWithoutIntent(context.Background(), pool)
	if err != nil {
		t.Fatalf("ReadyToMergeWithoutIntent: %v", err)
	}
	if len(got) != 1 || got[0] != "ob-ghost" {
		t.Fatalf("probe = %v, want [ob-ghost]", got)
	}
}