// Package nativejobs runs the orchestrator daemon's built-in recurring loops
// and records one heartbeat row per job (MAQ-432).
//
// The pipeline's human-decision poller and the doctor's stalled-task watchdogs
// used to depend on external crons on playa (maq-decisao-humana and the vigia
// siblings). That made playa a second brain: when it slept, decisions and
// stalls waited with nobody watching. The daemon now owns these jobs as
// goroutines. The external crons are graceful fallback only: they should call
// ShouldFallback (or read native_job_heartbeat) and act only when the native
// job is disabled or stale. Every state transition these jobs trigger remains
// guarded by its own single-writer transition (one goroutine/one writer per
// transition), so an overlapping fallback tick is idempotent.
package nativejobs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// NativeCronsEnv is the operator switch for the daemon-owned primary
	// loops. Default on; set off/0/false/disabled to let the external
	// fallback crons own the cadence during an incident or migration.
	NativeCronsEnv = "MAQUINISTA_NATIVE_CRONS"

	// DecisionJobName is the native job absorbing the playa
	// maq-decisao-humana cron: poll pending_approval tasks for human
	// approve/reject decisions and re-ping decisions that wait too long.
	DecisionJobName = "maq-decisao-humana"

	// StalledWatchdogJobName is the native job absorbing the playa vigia
	// siblings: the doctor's state-vs-artifact / stalled-task sweep.
	StalledWatchdogJobName = "maq-vigia-stalled"
)

// Job is one named recurring loop. Run is called once immediately on start,
// then every Interval until ctx is cancelled.
type Job struct {
	Name     string
	Interval time.Duration
	Run      func(ctx context.Context) error
}

// Enabled reports whether the daemon-owned primary loops should run.
// Unset means enabled (native is the primary path).
func Enabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(NativeCronsEnv)))
	switch v {
	case "0", "false", "off", "no", "disabled":
		return false
	default:
		return true
	}
}

// JobStallBound is the liveness bound for a job polling every interval:
// three missed ticks with a 10m floor, matching the bridge heartbeat.
func JobStallBound(interval time.Duration) time.Duration {
	bound := 3 * interval
	if bound < 10*time.Minute {
		bound = 10 * time.Minute
	}
	return bound
}

// Run starts one goroutine per job and blocks until ctx is cancelled. Each job
// ticks immediately (so a daemon restart catches up decisions/stalls at once)
// and then on its interval. Per-tick errors are logged and recorded in the
// heartbeat; they never kill the loop.
func Run(ctx context.Context, pool *pgxpool.Pool, jobs []Job) error {
	var wg sync.WaitGroup
	for _, job := range jobs {
		if job.Name == "" || job.Run == nil {
			continue
		}
		if job.Interval <= 0 {
			job.Interval = 60 * time.Second
		}
		wg.Add(1)
		go func(j Job) {
			defer wg.Done()
			runLoop(ctx, pool, j)
		}(job)
	}
	wg.Wait()
	return nil
}

func runLoop(ctx context.Context, pool *pgxpool.Pool, job Job) {
	if err := RunJobOnce(ctx, pool, job); err != nil && ctx.Err() == nil {
		log.Printf("nativejobs: %s: %v", job.Name, err)
	}
	ticker := time.NewTicker(job.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := RunJobOnce(ctx, pool, job); err != nil && ctx.Err() == nil {
				log.Printf("nativejobs: %s: %v", job.Name, err)
			}
		}
	}
}

// RunJobOnce executes one tick of job with panic isolation and heartbeat
// bookkeeping (attempt before run, outcome after). A nil pool skips
// heartbeats but still runs the job.
func RunJobOnce(ctx context.Context, pool *pgxpool.Pool, job Job) (err error) {
	start := time.Now()
	recordAttempt(ctx, pool, job.Name, job.Interval, start)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
		recordOutcome(ctx, pool, job.Name, job.Interval, time.Since(start), err)
	}()
	return job.Run(ctx)
}

func recordAttempt(ctx context.Context, pool *pgxpool.Pool, name string, interval time.Duration, now time.Time) {
	if pool == nil || name == "" {
		return
	}
	if interval <= 0 {
		interval = 60 * time.Second
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO native_job_heartbeat
			(job_name, interval_seconds, last_attempt_at, born_at, updated_at)
		VALUES ($1, $2, $3, $3, $3)
		ON CONFLICT (job_name) DO UPDATE
		SET interval_seconds = $2,
		    last_attempt_at  = $3,
		    updated_at       = $3
	`, name, int64(interval/time.Second), now)
	if err != nil {
		log.Printf("nativejobs: %s: heartbeat attempt: %v", name, err)
	}
}

func recordOutcome(ctx context.Context, pool *pgxpool.Pool, name string, interval time.Duration, dur time.Duration, runErr error) {
	if pool == nil || name == "" {
		return
	}
	if interval <= 0 {
		interval = 60 * time.Second
	}
	var lastErr *string
	if runErr != nil {
		s := runErr.Error()
		if len(s) > 500 {
			s = s[:500]
		}
		lastErr = &s
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO native_job_heartbeat
			(job_name, interval_seconds, last_attempt_at, born_at, last_ok_at,
			 last_error, last_error_at, runs_total, last_duration_ms, updated_at)
		VALUES
			($1, $2, NOW(), NOW(),
			 CASE WHEN $4::boolean THEN NOW() END,
			 CASE WHEN $4::boolean THEN NULL ELSE $5 END,
			 CASE WHEN $4::boolean THEN NULL ELSE NOW() END,
			 1, $3, NOW())
		ON CONFLICT (job_name) DO UPDATE
		SET interval_seconds = $2,
		    last_attempt_at  = COALESCE(native_job_heartbeat.last_attempt_at, NOW()),
		    last_ok_at       = CASE WHEN $4::boolean THEN NOW() ELSE native_job_heartbeat.last_ok_at END,
		    runs_total       = native_job_heartbeat.runs_total + 1,
		    last_duration_ms = $3,
		    last_error       = CASE WHEN $4::boolean THEN NULL ELSE $5 END,
		    last_error_at    = CASE WHEN $4::boolean THEN NULL ELSE NOW() END,
		    updated_at       = NOW()
	`, name, int64(interval/time.Second), dur.Milliseconds(), runErr == nil, lastErr)
	if err != nil {
		log.Printf("nativejobs: %s: heartbeat outcome: %v", name, err)
	}
}

// Heartbeat is the read model of one native job's liveness row.
type Heartbeat struct {
	JobName        string
	Interval       time.Duration
	LastAttemptAt  *time.Time
	BornAt         time.Time
	LastOKAt       *time.Time
	LastError      *string
	LastErrorAt    *time.Time
	RunsTotal      int64
	LastDurationMS *int64
	UpdatedAt      time.Time
}

// ReadHeartbeat returns the job's row, or nil when the job has never run.
func ReadHeartbeat(ctx context.Context, pool *pgxpool.Pool, name string) (*Heartbeat, error) {
	var h Heartbeat
	var interval int64
	err := pool.QueryRow(ctx, `
		SELECT job_name, interval_seconds, last_attempt_at, born_at, last_ok_at,
		       last_error, last_error_at, runs_total, last_duration_ms, updated_at
		FROM   native_job_heartbeat
		WHERE  job_name = $1
	`, name).Scan(&h.JobName, &interval, &h.LastAttemptAt, &h.BornAt, &h.LastOKAt,
		&h.LastError, &h.LastErrorAt, &h.RunsTotal, &h.LastDurationMS, &h.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("nativejobs: read heartbeat %s: %w", name, err)
	}
	h.Interval = time.Duration(interval) * time.Second
	return &h, nil
}

// Healthy reports whether the job's heartbeat anchor is inside its stall
// bound. A missing row is not healthy: the native job has not proven it runs.
func Healthy(ctx context.Context, pool *pgxpool.Pool, name string, now time.Time) (bool, error) {
	if pool == nil {
		return false, nil
	}
	h, err := ReadHeartbeat(ctx, pool, name)
	if err != nil || h == nil {
		return false, err
	}
	anchor := h.BornAt
	if h.LastOKAt != nil {
		anchor = *h.LastOKAt
	}
	return now.Sub(anchor) <= JobStallBound(h.Interval), nil
}

// ShouldFallback answers the external-cron question: should the fallback run
// for this job right now? True when native jobs are disabled or the native
// job's heartbeat is missing/stale. Transient read errors return true
// (fail-safe: the fallback is idempotent and the native path may be broken).
func ShouldFallback(ctx context.Context, pool *pgxpool.Pool, name string, now time.Time) bool {
	if !Enabled() || pool == nil {
		return true
	}
	healthy, err := Healthy(ctx, pool, name, now)
	if err != nil {
		log.Printf("nativejobs: fallback probe %s: %v (falling back)", name, err)
		return true
	}
	return !healthy
}

// ListHeartbeats returns every native job's heartbeat row ordered by name.
func ListHeartbeats(ctx context.Context, pool *pgxpool.Pool) ([]Heartbeat, error) {
	rows, err := pool.Query(ctx, `
		SELECT job_name, interval_seconds, last_attempt_at, born_at, last_ok_at,
		       last_error, last_error_at, runs_total, last_duration_ms, updated_at
		FROM   native_job_heartbeat
		ORDER BY job_name
	`)
	if err != nil {
		return nil, fmt.Errorf("nativejobs: list heartbeats: %w", err)
	}
	defer rows.Close()
	var out []Heartbeat
	for rows.Next() {
		var h Heartbeat
		var interval int64
		if err := rows.Scan(&h.JobName, &interval, &h.LastAttemptAt, &h.BornAt, &h.LastOKAt,
			&h.LastError, &h.LastErrorAt, &h.RunsTotal, &h.LastDurationMS, &h.UpdatedAt); err != nil {
			return nil, fmt.Errorf("nativejobs: scan heartbeat: %w", err)
		}
		h.Interval = time.Duration(interval) * time.Second
		out = append(out, h)
	}
	return out, rows.Err()
}
