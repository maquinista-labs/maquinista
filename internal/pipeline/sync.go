package pipeline

// sync (ADR-0005/0006): the mirror half of the bridge. Every tick derives
// the target canonical column from tasks.status and pushes pending
// transitions with exponential backoff. The bookkeeping is diff-based —
// pending_state is the desired canonical column, last_synced_state the last
// one successfully pushed — so a missed tick or a provider outage self-heals
// without losing transitions. Only canonical column names are ever stored.

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const syncInterval = 10 * time.Second

// DerivedState maps tasks.status → the canonical column it mirrors, taking
// whether the task has a recorded PR (hasPR). The bool is false for unmapped
// statuses (skip). Review-loop statuses (EX-03) derive directly:
// `changes_requested` and `ready_to_merge` are written by the dispatch
// loop's verdict transitions, `review` by the done-path branch. An
// operator's explicit pending_state (set via the map row) still wins over
// every derived value until synced.
//
// A `ready_to_merge` task whose PR is not recorded yet derives In Review,
// not Ready to Merge (MAQ-326 finding B): the column promises a mergeable
// PR, and the vigia flagged exactly that lie — a Ready-to-Merge card with
// pr_url NULL and no PR in any repo. The approval is banked, but the
// artifact does not exist until the outbox drainer stamps pr_url; the
// derived column advances the moment it does. Every ready_to_merge task
// owes an open_pr intent (the outbox invariant), so the wait is bounded —
// and a task stuck past it is the MAQ-318 belt's business, not the
// board's.
func DerivedState(status string, hasPR bool) (Column, bool) {
	switch status {
	case "ready", "claimed":
		return ColInProgress, true
	case "review":
		return ColInReview, true
	case "changes_requested":
		return ColChangesRequested, true
	case "pending_approval", "failed":
		return ColNeedsHuman, true
	case "ready_to_merge":
		if !hasPR {
			return ColInReview, true
		}
		return ColReadyToMerge, true
	case "done":
		return ColDone, true
	default:
		return 0, false
	}
}

// backoffDelay is the retry delay after `failures` consecutive failures:
// 15 s doubling, capped at 10 minutes.
func backoffDelay(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	shift := failures - 1
	if shift > 6 {
		shift = 6
	}
	d := 15 * time.Second << uint(shift)
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

// RunSync reconciles the map every syncInterval until ctx is cancelled.
// Each tick also pushes PR links (SyncIssueLinks) so a freshly opened PR
// reaches the issue within one interval.
func RunSync(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, interval time.Duration) error {
	if interval <= 0 {
		interval = syncInterval
	}
	log.Printf("pipeline: sync reconciling every %s (team %s)", interval, teamID)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if n, err := ReconcileOnce(ctx, pool, prov, teamID); err != nil {
			log.Printf("pipeline: sync tick: %v", err)
		} else if n > 0 {
			log.Printf("pipeline: synced %d transition(s)", n)
		}
		if n, err := SyncIssueLinks(ctx, pool, prov); err != nil {
			log.Printf("pipeline: sync pr-link tick: %v", err)
		} else if n > 0 {
			log.Printf("pipeline: synced %d pr link(s)", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// ReconcileOnce is one mirror tick: fill derived pending states where
// nothing unsynced is explicit, then push every due transition. Returns the
// number of successful pushes; infra failures (reading rows) return an
// error, per-row push failures are bookkept with backoff and logged.
func ReconcileOnce(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string) (int, error) {
	rows, err := pool.Query(ctx, `
		SELECT m.issue_id, COALESCE(m.pending_state, ''), COALESCE(m.last_synced_state, ''),
		       m.attempts, m.next_attempt_at, t.status,
		       COALESCE(t.pr_url, '') <> ''
		FROM   ticket_issue_map m
		JOIN   tasks t ON t.id = m.task_id`)
	if err != nil {
		return 0, fmt.Errorf("pipeline: sync select: %w", err)
	}
	defer rows.Close()

	type pushJob struct {
		issueID  string
		col      Column
		attempts int // failures seen before this push attempt
	}
	var (
		derivedUpdates [][2]string // issueID, derived canonical name → pending_state
		pushes         []pushJob
	)
	for rows.Next() {
		var (
			issueID, pend, last, status string
			attempts                    int
			nextAttempt                 time.Time
			hasPR                       bool
		)
		if err := rows.Scan(&issueID, &pend, &last, &attempts, &nextAttempt, &status, &hasPR); err != nil {
			return 0, fmt.Errorf("pipeline: sync scan: %w", err)
		}
		var wantCol Column
		if pend == "" || pend == last {
			// Nothing unsynced is pending: the derived value may fill in.
			d, ok := DerivedState(status, hasPR)
			if !ok || d.String() == last {
				continue // unmapped status, or already mirrored
			}
			wantCol = d
			derivedUpdates = append(derivedUpdates, [2]string{issueID, d.String()})
		} else {
			// Explicit pending wins. A stored value that is not a canonical
			// column name cannot be pushed — leave the row untouched.
			c, ok := columnFromName(pend)
			if !ok {
				continue
			}
			wantCol = c
		}
		if wantCol.String() == last || time.Now().Before(nextAttempt) {
			continue
		}
		pushes = append(pushes, pushJob{issueID: issueID, col: wantCol, attempts: attempts})
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("pipeline: sync rows: %w", err)
	}
	rows.Close()

	for _, u := range derivedUpdates {
		if _, err := pool.Exec(ctx, `
			UPDATE ticket_issue_map SET pending_state = $2, updated_at = NOW()
			WHERE issue_id = $1`, u[0], u[1]); err != nil {
			return 0, fmt.Errorf("pipeline: sync derived update: %w", err)
		}
	}
	if len(pushes) == 0 {
		return 0, nil
	}

	cols, err := prov.Columns(ctx, teamID)
	if err != nil {
		return 0, fmt.Errorf("pipeline: sync provider columns: %w", err)
	}

	pushed := 0
	for _, p := range pushes {
		colID, ok := cols[p.col]
		if !ok {
			// The board lost this canonical column (renamed/removed); treat
			// as a failure so the row backs off instead of hot-looping.
			log.Printf("pipeline: sync %s: column %q not mapped by provider", p.issueID, p.col.String())
			colID = ""
		} else if err := prov.SetIssueColumn(ctx, p.issueID, colID); err != nil {
			log.Printf("pipeline: sync %s: push %q: %v", p.issueID, p.col.String(), err)
			colID = ""
		}
		if colID == "" {
			if _, err := pool.Exec(ctx, `
				UPDATE ticket_issue_map
				SET    attempts = attempts + 1,
				       next_attempt_at = NOW() + make_interval(secs => $2)
				WHERE  issue_id = $1`, p.issueID, backoffDelay(p.attempts+1).Seconds()); err != nil {
				return pushed, fmt.Errorf("pipeline: sync backoff update: %w", err)
			}
			continue
		}
		if _, err := pool.Exec(ctx, `
			UPDATE ticket_issue_map
			SET    last_synced_state = $2, attempts = 0, next_attempt_at = NOW(),
			       synced_at = NOW(), updated_at = NOW()
			WHERE  issue_id = $1`, p.issueID, p.col.String()); err != nil {
			return pushed, fmt.Errorf("pipeline: sync success update: %w", err)
		}
		pushed++
	}
	return pushed, nil
}

// SyncIssueLinks pushes every mapped task's pr_url to its ticket issue —
// exactly once per URL (MAQ-10). The dedup key is
// ticket_issue_map.pr_url_synced, the last URL successfully written:
// a task with no PR (or an unchanged one) selects nothing, so repeated
// 10 s ticks never re-write. A failed provider call is only logged — the
// row stays unsynced and the next tick retries. Returns the number of
// links pushed.
func SyncIssueLinks(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider) (int, error) {
	rows, err := pool.Query(ctx, `
		SELECT m.issue_id, t.pr_url
		FROM   ticket_issue_map m
		JOIN   tasks t ON t.id = m.task_id
		WHERE  t.pr_url IS NOT NULL AND t.pr_url <> ''
		       AND (m.pr_url_synced IS NULL OR m.pr_url_synced <> t.pr_url)`)
	if err != nil {
		return 0, fmt.Errorf("pipeline: pr-link select: %w", err)
	}
	defer rows.Close()
	type link struct{ issueID, url string }
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.issueID, &l.url); err != nil {
			return 0, fmt.Errorf("pipeline: pr-link scan: %w", err)
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("pipeline: pr-link rows: %w", err)
	}
	rows.Close()

	pushed := 0
	for _, l := range links {
		if err := prov.AddIssueLink(ctx, l.issueID, l.url); err != nil {
			log.Printf("pipeline: pr-link %s: push %s: %v (retry next tick)", l.issueID, l.url, err)
			continue
		}
		if _, err := pool.Exec(ctx, `
			UPDATE ticket_issue_map SET pr_url_synced = $2, updated_at = NOW()
			WHERE issue_id = $1`, l.issueID, l.url); err != nil {
			return pushed, fmt.Errorf("pipeline: pr-link bookkeeping %s: %w", l.issueID, err)
		}
		pushed++
	}
	return pushed, nil
}
