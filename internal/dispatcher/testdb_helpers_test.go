package dispatcher

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// migratedPool provisions a fresh database and applies the full migration
// chain, retrying once on a replacement container if the postmaster exits
// mid-migration.
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
}
