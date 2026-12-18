package bot

import (
	"context"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestCreateOperatorCredentialRollsBackIdentityFailure(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()

	// Make the users insert fail on the handle unique constraint (while the
	// operator_credentials insert succeeds). The credential must roll back
	// with it instead of leaving a half-created operator behind.
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, handle, display_name, kind)
		VALUES ('someone-else', 'dashboard:rollback-user', 'Someone Else', 'human')
	`); err != nil {
		t.Fatalf("seed conflicting handle: %v", err)
	}

	_, err := createOperatorCredential(ctx, pool, "rollback-user", "password")
	if err == nil || !strings.Contains(err.Error(), "linking dashboard identity") {
		t.Fatalf("createOperatorCredential error = %v; want identity link failure", err)
	}

	var creds, identities int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM operator_credentials WHERE username = 'rollback-user'`).Scan(&creds); err != nil {
		t.Fatalf("count credentials: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM users WHERE id = 'dashboard:rollback-user'`).Scan(&identities); err != nil {
		t.Fatalf("count identities: %v", err)
	}
	if creds != 0 || identities != 0 {
		t.Fatalf("partial operator survived: credentials=%d identities=%d", creds, identities)
	}
}
