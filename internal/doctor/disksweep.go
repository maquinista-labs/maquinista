// Low-disk doctor arm (MAQ-298): /tmp on this deployment is a separate
// 2.7G partition, and the merge gate used to materialize its clone there
// plus spill `go test` work dirs into it. On 2026-12-07 21:08-21:16 stale
// /tmp/go-build* leftovers (≈2.4G) filled it to 96%; gate runs then died
// with "No space left on device" materializing /tmp/maquinista-gateclone-*
// while the root filesystem sat at 23%. The gate itself was healthy (it
// later rejected maq289/maq280 honestly); the partition was not.
//
// The code fixes route the gate off /tmp and reclaim leftovers (see
// internal/pipeline/mergegate.go), but an operator still needs to hear
// about the next partition creeping toward full. This arm files one open
// operator card per watched path when free space drops below the floor
// (default 500 MiB), announces it on the Pipeline topic, and auto-resolves
// when free space recovers. It never deletes anything: reclamation advice
// belongs on the card, not in a background sweeper that could race a live
// build.

package doctor

import (
	"context"
	"fmt"
	"log"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

const (
	// KindDiskLow is the low-free-space card kind.
	KindDiskLow = "doctor_disk_low"
	// DefaultDiskWatchPath is the partition that killed the gate: /tmp is a
	// small, separate mount on our box. ConfigFromEnv wires this for the
	// daemon; hand-built configs leave it empty and disable the arm.
	DefaultDiskWatchPath = "/tmp"
	// DefaultDiskFreeMin is the alert floor (500 MiB, per the MAQ-298 spec).
	DefaultDiskFreeMin int64 = 500 << 20
)

// diskFreeBytes is the statfs seam (tests replace it to simulate a filling
// partition).
var diskFreeBytes = func(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// EffectiveDiskFreeMin applies the low-disk floor default.
func (c Config) EffectiveDiskFreeMin() int64 {
	if c.DiskFreeMin > 0 {
		return c.DiskFreeMin
	}
	return DefaultDiskFreeMin
}

// sweepDisk runs one low-disk pass. A stat failure is logged by the caller
// and never blocks the rest of the sweep; a DB failure returns so the
// caller's log reflects it without aborting other arms.
func sweepDisk(ctx context.Context, pool *pgxpool.Pool, cfg Config, res *Result) error {
	path := cfg.DiskWatchPath
	if path == "" {
		return nil // disk arm disabled (test/zero-config)
	}
	free, err := diskFreeBytes(path)
	if err != nil {
		log.Printf("doctor: disk check %s: %v (skipping this sweep)", path, err)
		return nil
	}
	min := cfg.EffectiveDiskFreeMin()

	var opened []string
	if free < min {
		created, err := claimDiskCard(ctx, pool, path, free, min)
		if err != nil {
			return err
		}
		if created {
			opened = append(opened, path)
			res.DiskOpened++
			log.Printf("doctor: %s has %s free (< %s floor) — low-disk operator card opened",
				path, humanBytes(free), humanBytes(min))
		}
	}

	// File (or retry) every open low-disk card without a board issue. Skips
	// once recovered — the card is about to resolve, filing it would post a
	// stale alarm to the board for nothing.
	if free < min && cfg.Filer != nil {
		if err := filePendingDiskCards(ctx, pool, cfg.Filer, opened, res); err != nil {
			log.Printf("doctor: disk file pass: %v", err)
		}
	}

	// Announce fresh opens, carrying the board link when filing landed this
	// same sweep.
	for _, p := range opened {
		var key, url *string
		if err := pool.QueryRow(ctx, `
			SELECT issue_key, issue_url FROM operator_cards
			WHERE kind = $1 AND dedup_key = $2 AND status = 'open'`,
			KindDiskLow, p).Scan(&key, &url); err != nil {
			return fmt.Errorf("doctor: re-read disk card: %w", err)
		}
		msg := "🚑 operator card" + cardKeyPrefix(deref(key)) +
			fmt.Sprintf(": %s free space is %s, below the %s floor. The merge gate builds and tests in a temp workspace on this filesystem, so a full partition kills the gate with ENOSPC. Reclaim stale build temp (`/tmp/go-build*`, abandoned gate clones) or point `MAQUINISTA_WORKSPACE_TMP_DIR` at a larger partition; the card auto-resolves when free space recovers.",
				p, humanBytes(free), humanBytes(min))
		if deref(key) != "" {
			msg += fmt.Sprintf(" Filed as %s: %s", deref(key), deref(url))
		}
		pipeline.Notify(ctx, pool, msg)
	}

	// Heal: free space recovered above the floor.
	if free >= min {
		if err := resolveDiskCards(ctx, pool, cfg, path, res); err != nil {
			return err
		}
	}
	return nil
}

// claimDiskCard inserts the open card; the partial unique index on
// (kind, dedup_key) makes the INSERT the claim. agent_id is NOT NULL but
// empty — the subject is the filesystem path, not an agent/task.
func claimDiskCard(ctx context.Context, pool *pgxpool.Pool, path string, free, min int64) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO operator_cards (kind, dedup_key, agent_id, cwd, detail)
		VALUES ($1, $2, '', $2, $3)
		ON CONFLICT (kind, dedup_key) WHERE status = 'open' DO NOTHING`,
		KindDiskLow, path, diskCardBody(path, free, min),
	)
	if err != nil {
		return false, fmt.Errorf("doctor: claim disk card: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

func diskCardTitle(path string) string {
	return fmt.Sprintf("Doctor: %s free space below %s (merge gate ENOSPC risk)", path, humanBytes(DefaultDiskFreeMin))
}

func diskCardBody(path string, free, min int64) string {
	return fmt.Sprintf(`**ADR-0017 operator card — filed automatically by the daemon doctor (MAQ-298).**

**%s has %s free, below the %s floor.**

The merge gate materializes a throwaway clone and runs `+"`go test`"+` in a temp workspace; when that workspace shares this partition, ENOSPC kills gate materialization and the queue backs up. The gate itself stays honest — it fails rather than merging unverified code — but no branch can merge while the partition is full.

- **watched path**: %s
- **free**: %s
- **floor**: %s

**Action (human):** reclaim stale build temp (`+"`rm -rf /tmp/go-build* /tmp/maquinista-gateclone-*`"+` is safe for abandoned trees; live gate clones carry an `+"`owner.pid`"+` marker and are skipped by the gate's own cleanup), or point `+"`MAQUINISTA_WORKSPACE_TMP_DIR`"+` at a larger partition and restart the daemon. The card auto-resolves when free space rises above the floor.`,
		path, humanBytes(free), humanBytes(min), path, humanBytes(free), humanBytes(min))
}

// filePendingDiskCards files every open low-disk card that lacks a board
// issue — fresh opens and retry-after-failure, same best-effort contract as
// the other doctor file passes.
func filePendingDiskCards(ctx context.Context, pool *pgxpool.Pool, filer Filer, openedThisSweep []string, res *Result) error {
	rows, err := pool.Query(ctx, `
		SELECT id, dedup_key, detail FROM operator_cards
		WHERE kind = $1 AND status = 'open' AND issue_id IS NULL
		ORDER BY created_at ASC`, KindDiskLow)
	if err != nil {
		return fmt.Errorf("doctor: pending disk cards: %w", err)
	}
	type pending struct {
		id     int64
		path   string
		detail string
	}
	var cards []pending
	for rows.Next() {
		var c pending
		if err := rows.Scan(&c.id, &c.path, &c.detail); err != nil {
			rows.Close()
			return fmt.Errorf("doctor: scan pending disk cards: %w", err)
		}
		cards = append(cards, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("doctor: rows pending disk cards: %w", err)
	}

	thisRun := map[string]bool{}
	for _, p := range openedThisSweep {
		thisRun[p] = true
	}
	for _, c := range cards {
		issueID, issueKey, issueURL, err := filer.FileCard(ctx, diskCardTitle(c.path), c.detail)
		if err != nil {
			log.Printf("doctor: file disk card %q: %v (retries next sweep)", c.path, err)
			continue
		}
		if _, err := pool.Exec(ctx, `
			UPDATE operator_cards SET issue_id = $2, issue_key = $3, issue_url = $4
			WHERE id = $1`, c.id, issueID, issueKey, issueURL); err != nil {
			return fmt.Errorf("doctor: stamp disk card %q: %w", c.path, err)
		}
		res.Filed++
		log.Printf("doctor: disk card %q filed as %s (%s)", c.path, issueKey, issueURL)
		if !thisRun[c.path] {
			pipeline.Notifyf(ctx, pool, "📎 Operator card filed — %s: %s (%s)",
				issueKey, c.path, issueURL)
		}
	}
	return nil
}

// resolveDiskCards closes open low-disk cards for path once free space is
// back above the floor. Board closure is best-effort; the row is the system
// of record.
func resolveDiskCards(ctx context.Context, pool *pgxpool.Pool, cfg Config, path string, res *Result) error {
	rows, err := pool.Query(ctx, `
		UPDATE operator_cards
		SET    status = 'resolved', resolved_by = $2, resolved_at = NOW()
		WHERE  kind = $1 AND dedup_key = $3 AND status = 'open'
		RETURNING id, dedup_key, issue_id`,
		KindDiskLow, resolvedHealed, path)
	if err != nil {
		return fmt.Errorf("doctor: resolve disk cards: %w", err)
	}
	type closed struct {
		id       int64
		path     string
		issueID  *string
	}
	var closedRows []closed
	for rows.Next() {
		var c closed
		if err := rows.Scan(&c.id, &c.path, &c.issueID); err != nil {
			rows.Close()
			return fmt.Errorf("doctor: scan resolved disk cards: %w", err)
		}
		closedRows = append(closedRows, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("doctor: rows resolved disk cards: %w", err)
	}
	res.DiskHealed += len(closedRows)
	for _, c := range closedRows {
		log.Printf("doctor: disk card %q resolved (%s)", c.path, resolvedHealed)
		pipeline.Notifyf(ctx, pool, "✅ Operator card resolved — %s free space is back above the floor — the doctor card closed itself.", c.path)
		if cfg.Filer != nil && c.issueID != nil && *c.issueID != "" {
			if err := cfg.Filer.CloseCard(ctx, *c.issueID); err != nil {
				log.Printf("doctor: close board disk card %s: %v (card row already resolved; board copy stays open)", *c.issueID, err)
			} else {
				log.Printf("doctor: board disk card %s closed (%s)", *c.issueID, resolvedHealed)
			}
		}
	}
	return nil
}
