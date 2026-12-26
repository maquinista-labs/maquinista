package telemetry_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
}

func seedTask(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tasks (id, title, status) VALUES ($1, $1, 'ready')`, id); err != nil {
		t.Fatalf("seed task %s: %v", id, err)
	}
}

func record(t *testing.T, pool *pgxpool.Pool, taskID string, ev telemetry.Event) {
	t.Helper()
	if err := telemetry.Record(context.Background(), pool, taskID, "merger", ev); err != nil {
		t.Fatalf("record %+v: %v", ev, err)
	}
}

// TestCollect_AggregatesGateInteractions (VG-5 AC1/AC2): per-task gate events
// roll up into per-gate counts, the three revisit metrics, and the per-task
// retry list; rows outside the window are excluded.
func TestCollect_AggregatesGateInteractions(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedTask(t, pool, "t1")
	seedTask(t, pool, "t2")
	seedTask(t, pool, "old")

	record(t, pool, "t1", telemetry.Event{Gate: telemetry.GateDone, Outcome: telemetry.OutcomePass})
	record(t, pool, "t1", telemetry.Event{Gate: telemetry.GateBuild, Outcome: telemetry.OutcomePass})
	record(t, pool, "t1", telemetry.Event{Gate: telemetry.GatePseudoAssertion, Outcome: telemetry.OutcomeReject})
	record(t, pool, "t1", telemetry.Event{Gate: telemetry.GatePseudoAssertion, Outcome: telemetry.OutcomeRetry, Attempt: 1})
	record(t, pool, "t1", telemetry.Event{Gate: telemetry.GateAssertionRemoval, Outcome: telemetry.OutcomeReject})
	record(t, pool, "t1", telemetry.Event{Gate: telemetry.GateAssertionRemoval, Outcome: telemetry.OutcomeClear})
	record(t, pool, "t2", telemetry.Event{Gate: telemetry.GateDone, Outcome: telemetry.OutcomeBypass})
	record(t, pool, "t2", telemetry.Event{Gate: telemetry.GatePseudoAssertion, Outcome: telemetry.OutcomeRetry, Attempt: 1})

	// A stale interaction outside the window must not leak into the report.
	record(t, pool, "old", telemetry.Event{Gate: telemetry.GateAssertionRemoval, Outcome: telemetry.OutcomeReject})
	if _, err := pool.Exec(ctx, `
		UPDATE task_context SET created_at = NOW() - interval '30 days'
		WHERE task_id = 'old'
	`); err != nil {
		t.Fatalf("age old row: %v", err)
	}

	r, err := telemetry.Collect(ctx, pool, 7)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if r.Tasks != 2 {
		t.Fatalf("tasks = %d, want 2", r.Tasks)
	}
	if got := r.Removals(); got != 1 {
		t.Errorf("removals = %d, want 1", got)
	}
	if got := r.RetryCount(); got != 2 {
		t.Errorf("retries = %d, want 2", got)
	}
	if got := r.BypassCount(); got != 2 { // one done bypass + one D4 clear
		t.Errorf("bypasses = %d, want 2", got)
	}
	if len(r.Retries) != 2 {
		t.Fatalf("retry rows = %d, want one per task/gate pair: %+v", len(r.Retries), r.Retries)
	}
	if r.Retries[0].Retries < 1 || r.Retries[1].Retries < 1 {
		t.Fatalf("retry rows = %+v, want positive counts", r.Retries)
	}
	if got := r.Gates[telemetry.GatePseudoAssertion].Interactions; got != 3 {
		t.Errorf("pseudo-assertion interactions = %d, want 3", got)
	}
	if got := r.Gates[telemetry.GateTest]; got != nil {
		t.Errorf("test gate = %+v, want nil (never ran)", got)
	}
}

// TestReport_RatesCountTasksNotEvents guards the denominator: one task
// cycling five times must not print a 500% retry rate. The rate methods count
// distinct tasks, so every rate stays within the task denominator.
func TestReport_RatesCountTasksNotEvents(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedTask(t, pool, "cycler")

	for i := 1; i <= 5; i++ {
		record(t, pool, "cycler", telemetry.Event{
			Gate: telemetry.GateTest, Outcome: telemetry.OutcomeRetry, Attempt: i,
		})
	}
	record(t, pool, "cycler", telemetry.Event{
		Gate: telemetry.GateAssertionRemoval, Outcome: telemetry.OutcomeReject,
	})
	record(t, pool, "cycler", telemetry.Event{
		Gate: telemetry.GateAssertionRemoval, Outcome: telemetry.OutcomeClear,
	})

	r, err := telemetry.Collect(ctx, pool, 7)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if r.Tasks != 1 {
		t.Fatalf("tasks = %d, want 1", r.Tasks)
	}
	if got := r.RetryCount(); got != 1 {
		t.Errorf("retry tasks = %d, want 1 (five events on one task)", got)
	}
	if got := r.Removals(); got != 1 {
		t.Errorf("removal tasks = %d, want 1", got)
	}
	if got := r.BypassCount(); got != 1 {
		t.Errorf("bypass tasks = %d, want 1", got)
	}
	for name, n := range map[string]int{
		"removal": r.Removals(),
		"retry":   r.RetryCount(),
		"bypass":  r.BypassCount(),
	} {
		if p := r.Percent(n); p > 100 {
			t.Errorf("%s rate = %.1f%%, want <= 100%%", name, p)
		}
	}
}
