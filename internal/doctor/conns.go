// Connection-accounting doctor arm (MAQ-372): a leaked LISTEN backend per
// retired agent exhausted Postgres max_connections and froze the pipeline
// with no error surfaced anywhere. This sweep makes the daemon's own
// connection footprint visible on every pass and logs a "conns by last query"
// breakdown when it crosses the operator threshold. It needs no superuser or
// pg_read_all_stats membership: pg_stat_activity is filtered to current_user.
package doctor

import (
	"context"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

const (
	// DefaultConnWarn is the daemon-wide connection warning threshold. The
	// Postgres budget is max_connections=100 with a 3-slot superuser reserve;
	// DefaultMaxConns (20) + singleton listeners + a handful of sidecars stay
	// below this, so crossing it means accumulation rather than steady state.
	DefaultConnWarn = 60
	// ConnWarnEnv overrides DefaultConnWarn.
	ConnWarnEnv = "MAQUINISTA_DOCTOR_CONN_WARN"
)

// EffectiveConnWarn applies the connection warning default.
func (c Config) EffectiveConnWarn() int {
	if c.ConnWarnThreshold > 0 {
		return c.ConnWarnThreshold
	}
	return DefaultConnWarn
}

// sweepConnections records the daemon role's connection count and, past the
// threshold, logs the full "conns by last query" breakdown. It never files a
// card: the list is diagnostic evidence for the operator.
func sweepConnections(ctx context.Context, pool *pgxpool.Pool, cfg Config, res *Result) error {
	stats, err := db.ConnectionStats(ctx, pool)
	if err != nil {
		log.Printf("doctor: connection accounting: %v (skipping this sweep)", err)
		return nil
	}
	res.Connections = stats.Total
	limit := cfg.EffectiveConnWarn()
	if stats.Total <= limit {
		return nil
	}
	res.ConnWarn = true
	log.Printf("doctor: CONNECTION WARNING: role holds %d Postgres connections (threshold %d) — breakdown by last query:",
		stats.Total, limit)
	for _, g := range stats.Groups {
		log.Printf("doctor: conns: %5d  %-10s  %s", g.Count, g.State, truncateQuery(g.Query, 160))
	}
	log.Printf("doctor: connection warning: if the top bucket is LISTEN agent_inbox_new, retired sidecars are leaking listeners (MAQ-372); `maquinista db conns` prints this breakdown interactively")
	return nil
}

func truncateQuery(q string, n int) string {
	if len(q) <= n {
		return q
	}
	return q[:n] + "…"
}
