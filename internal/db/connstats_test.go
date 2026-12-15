package db

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMaxConnsFromEnv(t *testing.T) {
	t.Setenv(MaxConnsEnv, "")
	if got := MaxConnsFromEnv(); got != DefaultMaxConns {
		t.Errorf("default MaxConns = %d, want %d", got, DefaultMaxConns)
	}
	t.Setenv(MaxConnsEnv, "7")
	if got := MaxConnsFromEnv(); got != 7 {
		t.Errorf("env MaxConns = %d, want 7", got)
	}
	t.Setenv(MaxConnsEnv, "not-a-number")
	if got := MaxConnsFromEnv(); got != DefaultMaxConns {
		t.Errorf("invalid env MaxConns = %d, want default %d", got, DefaultMaxConns)
	}
}

func TestConnectSetsMaxConns(t *testing.T) {
	t.Setenv(MaxConnsEnv, "9")
	_, dsn := dbtest.PgContainer(t)
	pool, err := Connect(dsn)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer pool.Close()
	if got := pool.Config().MaxConns; got != 9 {
		t.Errorf("pool MaxConns = %d, want 9", got)
	}
}

func TestConnectionStatsGroupsByLastQuery(t *testing.T) {
	pool, _ := dbtest.PgContainer(t)
	ctx := context.Background()

	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		t.Fatalf("dedicated conn: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "LISTEN maq372_stats_test"); err != nil {
		t.Fatalf("LISTEN: %v", err)
	}

	stats, err := ConnectionStats(ctx, pool)
	if err != nil {
		t.Fatalf("ConnectionStats: %v", err)
	}
	for _, g := range stats.Groups {
		if g.Query == "LISTEN maq372_stats_test" {
			if g.Count < 1 {
				t.Errorf("listener group count = %d, want >= 1", g.Count)
			}
			return
		}
	}
	t.Fatalf("listener not present in connection groups: %+v", stats.Groups)
}
