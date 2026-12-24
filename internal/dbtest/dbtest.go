// Package dbtest provides test-only helpers for integration tests that need a
// real Postgres. PgContainer starts one disposable Postgres 16 container per
// test PROCESS (not per test) and gives each caller its own fresh database on
// it; prefer it over any ad-hoc DB setup so migration state is always applied
// fresh without churning a container per test.
package dbtest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	sharedMu        sync.Mutex
	sharedContainer *tcpg.PostgresContainer
	sharedErr       error
	nextDatabase    atomic.Uint64
)

// ensureSharedContainer starts the process-wide container once. The mutex
// replaces sync.Once because a container can die mid-suite (postmaster exit)
// and the next caller must be able to start a fresh one.
func ensureSharedContainer() {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedContainer == nil && sharedErr == nil {
		startSharedContainer()
	}
}

// restartSharedContainer replaces a dead container. A postmaster that exits
// mid-migration otherwise poisons every later test with "connection refused"
// even though only the first test hit the crash.
func restartSharedContainer() {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedContainer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = sharedContainer.Terminate(ctx)
		cancel()
	}
	sharedContainer = nil
	sharedErr = nil
	startSharedContainer()
}

func sharedDSN() (string, error) {
	sharedMu.Lock()
	defer sharedMu.Unlock()
	if sharedErr != nil {
		return "", sharedErr
	}
	if sharedContainer == nil {
		return "", fmt.Errorf("postgres container is not running")
	}
	return sharedContainer.ConnectionString(context.Background(), "sslmode=disable")
}

// IsGone reports whether err means the shared Postgres container went away
// rather than the test/migration being wrong. It is deliberately confined to
// callers that provision a replacement container and rerun their init; a
// match turns "postmaster exited mid-migration" into one retry instead of a
// package-wide red. Only the provisioning seam in this file and
// PgContainerWithInit use it.
func IsGone(err error) bool {
	if err == nil {
		return false
	}
	// A postmaster that dies while migrations are in flight severs the
	// connection at the protocol layer, which pgx surfaces as io.EOF or
	// io.ErrUnexpectedEOF ("unexpected EOF") rather than a PgError. Treat
	// those as container loss too; otherwise the retry never runs and the
	// package reds on an infra hiccup.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "08000", "08003", "08006", "57P01", "57P02", "57P03":
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, hint := range []string{
		"unexpected postmaster exit",
		"unexpected eof",
		"unexpected end of file",
		"terminating connection",
		"connection refused",
		"connection reset by peer",
		"failed to connect",
	} {
		if strings.Contains(msg, hint) {
			return true
		}
	}
	return false
}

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

	ctx := context.Background()
	// Two attempts: if the shared container died between tests, restart it
	// and provision the fresh database again. The first attempt's cleanup
	// stays registered but is harmless against the old container.
	for attempt := 1; attempt <= 2; attempt++ {
		ensureSharedContainer()
		sharedMu.Lock()
		err := sharedErr
		sharedMu.Unlock()
		if err != nil {
			t.Skipf("postgres container unavailable: %v", err)
		}

		adminDSN, err := sharedDSN()
		if err != nil {
			if attempt == 1 {
				restartSharedContainer()
				continue
			}
			t.Fatalf("connection string: %v", err)
		}

		dbName := fmt.Sprintf("maquinista_t_%d_%d", os.Getpid(), nextDatabase.Add(1))
		quoted := pgx.Identifier{dbName}.Sanitize()

		admin, err := pgx.Connect(ctx, adminDSN)
		if err != nil {
			if attempt == 1 && IsGone(err) {
				restartSharedContainer()
				continue
			}
			t.Fatalf("connect admin database: %v", err)
		}
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
			_ = admin.Close(ctx)
			if attempt == 1 && IsGone(err) {
				restartSharedContainer()
				continue
			}
			t.Fatalf("create database %s: %v", dbName, err)
		}
		if err := admin.Close(ctx); err != nil {
			// The database exists at this point; a close failure is only
			// interesting as a signal that the container died in this
			// exact window, which the first attempt can retry.
			if attempt == 1 && IsGone(err) {
				restartSharedContainer()
				continue
			}
			t.Logf("close admin database: %v", err)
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
			if attempt == 1 && IsGone(err) {
				restartSharedContainer()
				continue
			}
			t.Fatalf("new pool: %v", err)
		}
		t.Cleanup(pool.Close)

		return pool, dsn
	}

	t.Fatal("postgres container provisioning did not succeed")
	return nil, ""
}

// PgContainerWithInit provisions a fresh database and runs init against it,
// retrying once on a replacement container when init fails because the
// postmaster exited mid-suite. The migration chain is the long pole here, so
// this is the seam that keeps a single infra hiccup from reding a package.
// Adoption is per call site: callers that already use PgContainerWithInit get
// the retry, while packages still running RunMigrations on a bare PgContainer
// keep their existing setup until their own task moves them.
func PgContainerWithInit(t *testing.T, init func(*pgxpool.Pool) error) *pgxpool.Pool {
	t.Helper()
	pool, _ := PgContainerWithInitDSN(t, init)
	return pool
}

// PgContainerWithInitDSN is PgContainerWithInit plus the fresh database's
// connection string (for tests that hand a DSN to a subprocess or a separate
// connection).
func PgContainerWithInitDSN(t *testing.T, init func(*pgxpool.Pool) error) (*pgxpool.Pool, string) {
	t.Helper()
	pool, dsn, err := initWithRetryDSN(func() (*pgxpool.Pool, string, error) {
		pool, dsn := PgContainer(t)
		return pool, dsn, nil
	}, init, abandonSharedContainer)
	if err != nil {
		t.Fatalf("initialize database: %v", err)
	}
	return pool, dsn
}

// RunWithInit provisions a fresh initialized database and runs fn against it,
// retrying the whole fn body once when fn returns a container-gone error.
// PgContainerWithInit only covers setup; a test body that polls for long
// enough can straddle a mid-test postmaster exit, and the next query then reds
// the package with "connection refused" even though provisioning succeeded.
// fn must return infra errors instead of calling t.Fatal so this seam can see
// them; ordinary assertion failures are returned unchanged.
func RunWithInit(t *testing.T, init func(*pgxpool.Pool) error, fn func(*pgxpool.Pool) error) {
	t.Helper()
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		pool := PgContainerWithInit(t, init)
		err := fn(pool)
		if err == nil {
			return
		}
		lastErr = err
		if attempt == 1 && IsGone(err) {
			pool.Close()
			continue
		}
		break
	}
	t.Fatalf("database-backed test run failed after retry: %v", lastErr)
}

// abandonSharedContainer discards the pool whose init failed and replaces the
// shared container before the retry. An EOF can leave the old postmaster
// reachable for admin connections while migration clients still get severed;
// retrying against it would just reproduce the same failure.
func abandonSharedContainer(pool *pgxpool.Pool) {
	if pool != nil {
		pool.Close()
	}
	restartSharedContainer()
}

// initWithRetry is the pool-only view of initWithRetryDSN, kept as the small
// unit-test seam for the retry classification.
func initWithRetry(provision func() (*pgxpool.Pool, error), init func(*pgxpool.Pool) error, abandon func(*pgxpool.Pool)) (*pgxpool.Pool, error) {
	pool, _, err := initWithRetryDSN(func() (*pgxpool.Pool, string, error) {
		pool, err := provision()
		return pool, "", err
	}, init, abandon)
	return pool, err
}

// initWithRetryDSN is the testable core of PgContainerWithInit and
// PgContainerWithInitDSN. provision may itself fail (a dead container at
// connection time); init failures classified as container-gone are retried
// once after abandon replaces the dead container. Any other failure --
// including a real migration error -- is returned after the first attempt so
// it cannot be masked by a restart.
func initWithRetryDSN(provision func() (*pgxpool.Pool, string, error), init func(*pgxpool.Pool) error, abandon func(*pgxpool.Pool)) (*pgxpool.Pool, string, error) {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		pool, dsn, err := provision()
		if err != nil {
			lastErr = err
			if attempt == 1 && IsGone(err) {
				continue
			}
			return nil, "", err
		}
		if err := init(pool); err != nil {
			lastErr = err
			if attempt == 1 && IsGone(err) {
				abandon(pool)
				continue
			}
			return nil, "", err
		}
		return pool, dsn, nil
	}
	return nil, "", lastErr
}
