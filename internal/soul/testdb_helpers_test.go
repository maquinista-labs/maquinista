package soul

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// migratedPool provisions a fresh database and applies the full migration
// chain. PgContainerWithInit retries once on a replacement Postgres container
// when the postmaster exits mid-migration (MAQ-527 test-gate flake).
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
}
