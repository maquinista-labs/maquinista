package db

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// migratedPool provisions a fresh database and applies the full migration
// chain. PgContainerWithInit retries once on a replacement Postgres container
// when the postmaster exits mid-migration (MAQ-456 infra flake).
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := migratedPoolApplied(t)
	return pool
}

func migratedPoolApplied(t *testing.T) (*pgxpool.Pool, []string) {
	t.Helper()
	var applied []string
	pool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		var err error
		applied, err = RunMigrations(pool)
		return err
	})
	return pool, applied
}

func migratedPoolDSN(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	return dbtest.PgContainerWithInitDSN(t, func(pool *pgxpool.Pool) error {
		_, err := RunMigrations(pool)
		return err
	})
}
