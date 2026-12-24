package dbtest

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestIsGone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, want: true},
		{name: "plain EOF", err: io.EOF, want: true},
		{name: "wrapped unexpected EOF", err: fmt.Errorf("applying migration 009_mailbox.sql: %w", io.ErrUnexpectedEOF), want: true},
		{name: "admin shutdown sqlstate", err: &pgconn.PgError{Code: "57P01"}, want: true},
		{name: "crash shutdown sqlstate", err: &pgconn.PgError{Code: "57P02"}, want: true},
		{name: "cannot connect now sqlstate", err: &pgconn.PgError{Code: "57P03"}, want: true},
		{name: "sqlclient unable to establish sqlstate", err: &pgconn.PgError{Code: "08000"}, want: true},
		{name: "sqlserver rejected connection sqlstate", err: &pgconn.PgError{Code: "08003"}, want: true},
		{name: "connection exception sqlstate", err: &pgconn.PgError{Code: "08006"}, want: true},
		{name: "wrapped sqlstate", err: fmt.Errorf("migrate: %w", &pgconn.PgError{Code: "08006"}), want: true},
		{name: "postmaster exit", err: errors.New("unexpected postmaster exit"), want: true},
		{name: "terminating connection", err: errors.New("FATAL: terminating connection due to administrator command"), want: true},
		{name: "connection refused", err: errors.New("dial tcp 127.0.0.1:5432: connect: connection refused"), want: true},
		{name: "connection reset", err: errors.New("read tcp: connection reset by peer"), want: true},
		{name: "failed to connect", err: errors.New("failed to connect to `host=127.0.0.1`: server error"), want: true},
		{name: "migration syntax error", err: errors.New("migrate 071: syntax error at or near \"ALTER\""), want: false},
		{name: "non-connection sqlstate", err: &pgconn.PgError{Code: "42P01", Message: "relation does not exist"}, want: false},
		{name: "generic failure", err: errors.New("migration checksum mismatch"), want: false},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsGone(tc.err); got != tc.want {
				t.Fatalf("IsGone(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestInitWithRetryRetriesContainerGone(t *testing.T) {
	t.Parallel()

	first := new(pgxpool.Pool)
	second := new(pgxpool.Pool)
	provisions := 0
	inits := 0
	var abandoned []*pgxpool.Pool

	pool, err := initWithRetry(
		func() (*pgxpool.Pool, error) {
			provisions++
			if provisions == 1 {
				return first, nil
			}
			return second, nil
		},
		func(got *pgxpool.Pool) error {
			inits++
			if got == first {
				return fmt.Errorf("migrate: %w", &pgconn.PgError{Code: "57P01"})
			}
			return nil
		},
		func(got *pgxpool.Pool) { abandoned = append(abandoned, got) },
	)
	if err != nil {
		t.Fatalf("initWithRetry: %v", err)
	}
	if pool != second {
		t.Fatalf("pool = %p, want replacement %p", pool, second)
	}
	if provisions != 2 || inits != 2 {
		t.Fatalf("provisions=%d inits=%d, want 2 and 2", provisions, inits)
	}
	if len(abandoned) != 1 || abandoned[0] != first {
		t.Fatalf("abandoned = %v, want exactly the dead first pool %p", abandoned, first)
	}
}

func TestInitWithRetryRetriesProvisionGone(t *testing.T) {
	t.Parallel()

	pool := new(pgxpool.Pool)
	provisions := 0

	got, err := initWithRetry(
		func() (*pgxpool.Pool, error) {
			provisions++
			if provisions == 1 {
				return nil, errors.New("connect admin database: connection refused")
			}
			return pool, nil
		},
		func(*pgxpool.Pool) error { return nil },
		func(*pgxpool.Pool) {},
	)
	if err != nil {
		t.Fatalf("initWithRetry: %v", err)
	}
	if got != pool {
		t.Fatalf("pool = %p, want %p", got, pool)
	}
	if provisions != 2 {
		t.Fatalf("provisions = %d, want 2", provisions)
	}
}

func TestInitWithRetryDoesNotMaskMigrationFailure(t *testing.T) {
	t.Parallel()

	pool := new(pgxpool.Pool)
	provisions := 0
	inits := 0
	abandons := 0
	boom := errors.New("migration 071: syntax error")

	got, err := initWithRetry(
		func() (*pgxpool.Pool, error) {
			provisions++
			return pool, nil
		},
		func(*pgxpool.Pool) error {
			inits++
			return boom
		},
		func(*pgxpool.Pool) { abandons++ },
	)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if got != nil {
		t.Fatalf("pool = %p, want nil", got)
	}
	if provisions != 1 || inits != 1 {
		t.Fatalf("provisions=%d inits=%d, want 1 and 1", provisions, inits)
	}
	if abandons != 0 {
		t.Fatalf("abandons = %d, want 0 on a real migration failure", abandons)
	}
}
