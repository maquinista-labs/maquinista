// Package dbtest provides test-only helpers for integration tests that need a
// real Postgres. PgContainer spins up a disposable Postgres 16 container via
// testcontainers-go; prefer it over any ad-hoc DB setup so migration state is
// always applied fresh.
package dbtest

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// PgContainer runs a postgres:16-alpine container and returns a connected
// pool plus the connection string. The container is terminated via
// t.Cleanup. Tests are skipped (not failed) when Docker is unavailable so
// this package stays usable in CI environments without Docker.
func PgContainer(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	if os.Getenv("MAQUINISTA_SKIP_DOCKER_TESTS") != "" {
		t.Skip("MAQUINISTA_SKIP_DOCKER_TESTS set")
	}

	// Startup timeout 180s per attempt, not testcontainers' typical 60s:
	// this box runs container-PER-TEST — when several suites churn
	// containers at once (a merge gate + a fixer pane mid-verification),
	// dockerd degrades measurably (port-bind retries, broken first execs —
	// see dockerd logs 2026-10-06 07:15-07:17). A container declared ready
	// into a congested daemon hands the test a sick Postgres and the suite
	// goes red for infra reasons; the higher bound just refuses to do that.
	// Worst case (daemon truly stuck) is the same skip as before, three
	// minutes later.
	//
	// The context deadline is load-bearing beyond the wait strategy: the
	// docker API calls inside Run (reaper connect, ContainerStart) run on
	// the given ctx and can otherwise block FOREVER under a congested
	// daemon — internal/pipeline (the heaviest container churner) died
	// three consecutive runs at the stock 10m go-test timeout with a test
	// parked in Reaper.connect (MAQ-275 heal round, 2026-12-07). A bounded
	// attempt that gives up converts that into a clean skip (the pre-existing
	// no-docker policy); the single retry absorbs the transient stall so a
	// one-off dockerd hiccup does not skip a test that would have started
	// fine a few seconds later. The partial container from a failed attempt
	// is terminated explicitly — GenericContainer does not clean up on a
	// failed start.
	const startAttemptTimeout = 180 * time.Second
	const startAttempts = 2

	var container *tcpg.PostgresContainer
	var err error
	for attempt := 1; attempt <= startAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), startAttemptTimeout)
		container, err = tcpg.Run(ctx,
			"postgres:16-alpine",
			tcpg.WithDatabase("maquinista_test"),
			tcpg.WithUsername("test"),
			tcpg.WithPassword("test"),
			testcontainers.WithWaitStrategy(
				wait.ForLog("database system is ready to accept connections").
					WithOccurrence(2).
					WithStartupTimeout(startAttemptTimeout),
			),
		)
		if err == nil {
			cancel()
			break
		}
		cancel()
		if container != nil {
			killCtx, killCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = container.Terminate(killCtx)
			killCancel()
			container = nil
		}
		if attempt < startAttempts {
			time.Sleep(3 * time.Second)
		}
	}
	if err != nil {
		t.Skipf("postgres container unavailable after %d bounded attempts: %v", startAttempts, err)
	}
	ctx := context.Background()
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	t.Cleanup(pool.Close)

	return pool, dsn
}
