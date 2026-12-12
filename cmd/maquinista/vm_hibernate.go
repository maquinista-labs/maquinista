// vm_hibernate.go — MAQ-290 idle-session hibernation for Firecracker VMs.
//
// The policy is deliberately daemon-side: it needs agent_inbox activity and
// the host's SANDBOX_MAX_VMS cap. The firecracker package supplies only the
// mechanics (Suspend/Resume/Hibernated/Discard) and the pure LRU planner.
//
// A session is idle when it has no pending/processing inbox row and no
// transcript mirror write for MAQUINISTA_VM_IDLE_TIMEOUT (default 30m). Live
// VMs above SANDBOX_MAX_VMS (default 8, matching the dashboard budget) are
// suspended least-recently-active first, even if not yet idle. Resume is
// on-demand: the sidecar's first inbox drive calls Hibernator.Resume before
// Attach (internal/sidecar/manager.go driveVM).
package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker"
)

const (
	defaultVMIdleTimeout      = 30 * time.Minute
	defaultVMHibernateEvery   = 1 * time.Minute
	defaultVMMaxLiveSessions  = 8
	envVMIdleTimeout          = "MAQUINISTA_VM_IDLE_TIMEOUT"
	envVMHibernateInterval    = "MAQUINISTA_VM_HIBERNATE_INTERVAL"
	envVMMaxLiveSessions      = "SANDBOX_MAX_VMS"
	altVMIdleTimeout          = "MAQUINISTA_SANDBOX_IDLE_TIMEOUT"
	altVMIdleTimeout2         = "MAQUINISTA_SANDBOX_VM_IDLE_TIMEOUT"
	altVMIdleTimeout3         = "SANDBOX_VM_IDLE_TIMEOUT"
	altVMHibernateInterval    = "MAQUINISTA_SANDBOX_HIBERNATE_INTERVAL"
	altVMHibernateInterval2   = "SANDBOX_VM_HIBERNATE_INTERVAL"
	altVMMaxLiveSessions      = "MAQUINISTA_SANDBOX_MAX_LIVE_VMS"
)

type vmHibernateSettings struct {
	idle     time.Duration
	interval time.Duration
	maxLive  int
}

func envDuration(def time.Duration, names ...string) time.Duration {
	for _, name := range names {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			log.Printf("hibernate: ignoring invalid %s=%q (want duration), using %s", name, raw, def)
			continue
		}
		return d
	}
	return def
}

func envNonNegativeInt(def int, names ...string) int {
	for _, name := range names {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			log.Printf("hibernate: ignoring invalid %s=%q (want non-negative int), using %d", name, raw, def)
			continue
		}
		return n
	}
	return def
}

func vmHibernateSettingsFromEnv() vmHibernateSettings {
	return vmHibernateSettings{
		idle: envDuration(defaultVMIdleTimeout, envVMIdleTimeout, altVMIdleTimeout,
			altVMIdleTimeout2, altVMIdleTimeout3),
		interval: envDuration(defaultVMHibernateEvery, envVMHibernateInterval,
			altVMHibernateInterval, altVMHibernateInterval2),
		maxLive: envNonNegativeInt(defaultVMMaxLiveSessions, envVMMaxLiveSessions,
			altVMMaxLiveSessions),
	}
}

// runVMHibernation starts the periodic idle/LRU pass for a firecracker fleet.
// It is a no-op for tmux and for a provider without the Hibernator seam.
func runVMHibernation(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, prov sandbox.Provider) {
	h, ok := prov.(sandbox.Hibernator)
	if !ok {
		return
	}
	if cfg.SandboxBackend != "firecracker" {
		return
	}
	s := vmHibernateSettingsFromEnv()
	if s.idle <= 0 && s.maxLive <= 0 {
		log.Printf("hibernate: disabled (idle timeout and live-VM cap both 0)")
		return
	}
	if s.interval <= 0 {
		log.Printf("hibernate: interval 0 is not a ticker period; using %s", defaultVMHibernateEvery)
		s.interval = defaultVMHibernateEvery
	}
	log.Printf("hibernate: started (idle=%s, interval=%s, max_live=%d, run_dir=%s)",
		s.idle, s.interval, s.maxLive, cfg.SandboxRunDir)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Println("hibernate: stopped")
			return
		case <-ticker.C:
			hibernateIdleVMs(ctx, pool, h, cfg.SandboxRunDir, s, time.Now())
		}
	}
}

// transcriptActivity returns the newest mtime under a run dir's transcript
// mirror tree. The mirror is the durable observable of the runner producing
// output, so a recent write means the session is still working (or a turn
// finished less than the idle threshold ago).
func transcriptActivity(dir string) time.Time {
	var newest time.Time
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest
}

// hibernateIdleVMs runs one policy pass. It logs suspend/resume metrics and
// is safe to call with an empty fleet.
func hibernateIdleVMs(ctx context.Context, pool *pgxpool.Pool, h sandbox.Hibernator, runRoot string, s vmHibernateSettings, now time.Time) int {
	d, ok := h.(sandbox.Destroyer)
	if !ok {
		return 0
	}
	legs, err := d.LiveLegs()
	if err != nil {
		log.Printf("hibernate: enumerate live VMs: %v", err)
		return 0
	}
	if len(legs) == 0 {
		return 0
	}
	rows, err := pool.Query(ctx, `
		SELECT a.id, a.started_at, a.last_seen,
		       MAX(i.enqueued_at) AS last_inbox,
		       COUNT(*) FILTER (WHERE i.status IN ('pending','processing')) AS busy
		FROM agents a
		LEFT JOIN agent_inbox i ON i.agent_id = a.id
		WHERE a.id = ANY($1)
		GROUP BY a.id, a.started_at, a.last_seen
	`, legs)
	if err != nil {
		log.Printf("hibernate: read agent activity: %v", err)
		return 0
	}
	defer rows.Close()
	cands := make([]firecracker.HibernateCandidate, 0, len(legs))
	for rows.Next() {
		var id string
		var started, lastSeen, lastInbox *time.Time
		var busy int64
		if err := rows.Scan(&id, &started, &lastSeen, &lastInbox, &busy); err != nil {
			log.Printf("hibernate: scan agent activity: %v", err)
			return 0
		}
		last := time.Time{}
		for _, t := range []*time.Time{started, lastSeen, lastInbox} {
			if t != nil && t.After(last) {
				last = *t
			}
		}
		if t := transcriptActivity(filepath.Join(runRoot, id, "transcript")); t.After(last) {
			last = t
		}
		cands = append(cands, firecracker.HibernateCandidate{ID: id, LastActivity: last, Busy: busy > 0})
	}
	if err := rows.Err(); err != nil {
		log.Printf("hibernate: read agent activity: %v", err)
		return 0
	}
	// A live leg with no agents row is terminal garbage, not inactivity:
	// the candidate list only carries ids the join found, so the retired-leg
	// sweep/Discard owns those.

	plan := firecracker.PlanHibernation(cands, now, s.idle, s.maxLive)
	if len(plan) == 0 {
		return 0
	}
	suspended := 0
	for _, id := range plan {
		if err := h.Suspend(id); err != nil {
			log.Printf("hibernate: suspend %s: %v", id, err)
			continue
		}
		suspended++
	}
	remaining := len(legs) - suspended
	log.Printf("hibernate: pass complete — live_before=%d suspended=%d live_after=%d idle_threshold=%s max_live=%d",
		len(legs), suspended, remaining, s.idle, s.maxLive)
	return suspended
}
