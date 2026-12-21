package nativejobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

func TestRunJobOnceRecordsHeartbeat(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	job := Job{
		Name:     DecisionJobName,
		Interval: 60 * time.Second,
		Run:      func(context.Context) error { return nil },
	}
	if err := RunJobOnce(ctx, pool, job); err != nil {
		t.Fatal(err)
	}
	h, err := ReadHeartbeat(ctx, pool, DecisionJobName)
	if err != nil || h == nil {
		t.Fatalf("heartbeat = %v, err = %v", h, err)
	}
	if h.RunsTotal != 1 || h.LastOKAt == nil || h.Interval != time.Minute {
		t.Fatalf("heartbeat = %+v, want one ok run at 1m", h)
	}
	if _, err := pool.Exec(ctx, `UPDATE native_job_heartbeat SET last_ok_at = NULL WHERE job_name = $1`, DecisionJobName); err != nil {
		t.Fatal(err)
	}
	if err := RunJobOnce(ctx, pool, Job{
		Name:     DecisionJobName,
		Interval: 60 * time.Second,
		Run:      func(context.Context) error { return errors.New("linear 502") },
	}); err == nil {
		t.Fatal("failing job must return its error")
	}
	h, _ = ReadHeartbeat(ctx, pool, DecisionJobName)
	if h.LastOKAt != nil || h.LastError == nil || h.RunsTotal != 2 {
		t.Fatalf("failed run should keep last_ok_at NULL and record error: %+v", h)
	}
}

func TestShouldFallback(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	now := time.Now()

	// No row yet: native has not proven it runs → fallback.
	if !ShouldFallback(ctx, pool, DecisionJobName, now) {
		t.Fatal("missing heartbeat must allow fallback")
	}
	if err := RunJobOnce(ctx, pool, Job{
		Name: DecisionJobName, Interval: 60 * time.Second,
		Run: func(context.Context) error { return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if ShouldFallback(ctx, pool, DecisionJobName, now.Add(time.Minute)) {
		t.Fatal("fresh healthy job must suppress fallback")
	}
	if !ShouldFallback(ctx, pool, DecisionJobName, now.Add(11*time.Minute)) {
		t.Fatal("stale job (past 10m floor) must allow fallback")
	}
	t.Setenv(NativeCronsEnv, "off")
	if !ShouldFallback(ctx, pool, DecisionJobName, now) {
		t.Fatal("MAQUINISTA_NATIVE_CRONS=off must allow fallback")
	}
}
