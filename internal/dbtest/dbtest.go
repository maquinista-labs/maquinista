// Package dbtest provides test-only helpers for integration tests that need a
// real Postgres. PgContainer starts one disposable Postgres 16 container per
// test PROCESS (not per test) and gives each caller its own fresh database on
// it; prefer it over any ad-hoc DB setup so migration state is always applied
// fresh without churning a container per test.
package dbtest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	sharedOnce      sync.Once
	sharedContainer *tcpg.PostgresContainer
	sharedErr       error
	nextDatabase    atomic.Uint64
)

// startSharedContainer runs postgres:16-alpine once for the test binary. All
// PgContainer calls share it; per-call isolation comes from creating and
// dropping a dedicated database, which is cheap compared with the container
// churn that used to push the package suite into a bare FAIL (no --- FAIL
// block) on co-tenanted boxes.
func startSharedContainer() {
	// Startup timeout 180s per attempt, not testcontainers' typical 60s:
	// when several package suites churn containers at once (a merge gate + a
	// fixer pane mid-verification), dockerd degrades measurably (port-bind
	// retries, broken first execs — see dockerd logs 2026-10-06 07:15-07:17).
	// A container declared ready into a congested daemon hands the test a
	// sick Postgres and the suite goes red for infra reasons; the higher
	// bound just refuses to do that. Worst case (daemon truly stuck) is the
	// same skip as before, three minutes later.
	//
	// The context deadline is load-bearing beyond the wait strategy: the
	// docker API calls inside Run (reaper connect, ContainerStart) run on
	// the given ctx and can otherwise block FOREVER under a congested
	// daemon — internal/pipeline died three consecutive runs at the stock
	// 10m go-test timeout with a test parked in Reaper.connect (MAQ-275 heal
	// round, 2026-12-07). A bounded attempt that gives up converts that into
	// a clean skip (the pre-existing no-docker policy); the single retry
	// absorbs the transient stall so a one-off dockerd hiccup does not skip a
	// suite that would have started fine a few seconds later. The partial
	// container from a failed attempt is terminated explicitly —
	// GenericContainer does not clean up on a failed start.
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
		cancel()
		if err == nil {
			sharedContainer = container
			return
		}
		if container != nil {
			killCtx, killCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = container.Terminate(killCtx)
			killCancel()
		}
		if attempt < startAttempts {
			time.Sleep(3 * time.Second)
		}
	}
	sharedErr = err
}

func databaseDSN(base, database string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("unexpected connection string %q", base)
	}
	u.Path = "/" + database
	return u.String(), nil
}

// PgContainer returns a connected pool plus its connection string for a fresh
// database inside the process-wide postgres container. The database is dropped
// via t.Cleanup; the container itself outlives individual tests and is reaped
// with the test process. Tests are skipped (not failed) when Docker is
// unavailable so this package stays usable in CI environments without Docker.
func PgContainer(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	if os.Getenv("MAQUINISTA_SKIP_DOCKER_TESTS") != "" {
		t.Skip("MAQUINISTA_SKIP_DOCKER_TESTS set")
	}

	sharedOnce.Do(startSharedContainer)
	if sharedErr != nil {
		t.Skipf("postgres container unavailable: %v", sharedErr)
	}

	ctx := context.Background()
	adminDSN, err := sharedContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}

	dbName := fmt.Sprintf("maquinista_t_%d_%d", os.Getpid(), nextDatabase.Add(1))
	quoted := pgx.Identifier{dbName}.Sanitize()

	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("create database %s: %v", dbName, err)
	}
	if err := admin.Close(ctx); err != nil {
		t.Fatalf("close admin database: %v", err)
	}

	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cleaner, err := pgx.Connect(dropCtx, adminDSN)
		if err != nil {
			return
		}
		defer cleaner.Close(dropCtx)
		_, _ = cleaner.Exec(dropCtx, "DROP DATABASE IF EXISTS "+quoted+" WITH (FORCE)")
	})

	dsn, err := databaseDSN(adminDSN, dbName)
	if err != nil {
		t.Fatalf("database connection string: %v", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	t.Cleanup(pool.Close)

	return pool, dsn
}
