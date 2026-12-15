package db

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ConnGroup is one bucket of the connection-accounting probe: how many
// connections this role holds in a given state, and the last query each
// bucket was running.
type ConnGroup struct {
	Count int
	State string
	Query string
}

// ConnStats is the probe result. Total counts the caller's own role only —
// no superuser / pg_read_all_stats membership is required.
type ConnStats struct {
	Total  int
	Groups []ConnGroup
}

// ConnectionStats reads pg_stat_activity for the CURRENT USER, excluding the
// probe's own backend. This is the operator-visible answer to "what are all
// these connections doing?" without superuser visibility into other roles.
func ConnectionStats(ctx context.Context, pool *pgxpool.Pool) (ConnStats, error) {
	rows, err := pool.Query(ctx, `
		SELECT COALESCE(state, ''), COALESCE(query, '')
		FROM pg_stat_activity
		WHERE usename = current_user
		  AND pid <> pg_backend_pid()
	`)
	if err != nil {
		return ConnStats{}, fmt.Errorf("connection stats: %w", err)
	}
	defer rows.Close()

	counts := make(map[ConnGroup]int)
	var stats ConnStats
	for rows.Next() {
		var state, query string
		if err := rows.Scan(&state, &query); err != nil {
			return ConnStats{}, fmt.Errorf("scan connection stats: %w", err)
		}
		query = strings.TrimSpace(query)
		if query == "" {
			query = "<none>"
		}
		stats.Total++
		counts[ConnGroup{State: state, Query: query}]++
	}
	if err := rows.Err(); err != nil {
		return ConnStats{}, fmt.Errorf("iterate connection stats: %w", err)
	}

	stats.Groups = make([]ConnGroup, 0, len(counts))
	for group, count := range counts {
		group.Count = count
		stats.Groups = append(stats.Groups, group)
	}
	sort.Slice(stats.Groups, func(i, j int) bool {
		if stats.Groups[i].Count != stats.Groups[j].Count {
			return stats.Groups[i].Count > stats.Groups[j].Count
		}
		if stats.Groups[i].State != stats.Groups[j].State {
			return stats.Groups[i].State < stats.Groups[j].State
		}
		return stats.Groups[i].Query < stats.Groups[j].Query
	})
	return stats, nil
}
