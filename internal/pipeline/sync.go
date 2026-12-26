package pipeline

// sync (ADR-0005/0006): the mirror half of the bridge. Every tick derives
// the target canonical column from tasks.status and pushes pending
// transitions with exponential backoff. The bookkeeping is diff-based —
// pending_state is the desired canonical column, last_synced_state the last
// one successfully pushed — so a missed tick or a provider outage self-heals
// without losing transitions. Only canonical column names are ever stored.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const syncInterval = 10 * time.Second

// DerivedState maps tasks.status → the canonical column it mirrors, taking
// whether the task has a recorded PR (hasPR). It is the stopReason-less
// wrapper kept for existing callers/tests; new code should prefer
// DerivedStateFor so an infrastructure stop's terminal-but-not-human board
// state is derived in one place.
func DerivedState(status string, hasPR bool) (Column, bool) {
	return DerivedStateFor(status, hasPR, "")
}

// DerivedStateFor is DerivedState plus the task's metadata stop_reason. A
// failed infrastructure stop is terminal for the leg but not for the work:
// it derives Backlog (MAQ-466), never Needs Human, while an ordinary failed
// task still reaches the human gate. Both the sync loop and the bridge's
// reclaim check use this helper so they cannot disagree about a settled card.
// A `ready_to_merge` task whose PR is not recorded yet derives In Review,
// not Ready to Merge (MAQ-326 finding B): the column promises a mergeable
// PR, and the vigia flagged exactly that lie — a Ready-to-Merge card with
// pr_url NULL and no PR in any repo. The approval is banked, but the
// artifact does not exist until the outbox drainer stamps pr_url; the
// derived column advances the moment it does. Every ready_to_merge task
// owes an open_pr intent (the outbox invariant), so the wait is bounded —
// and a task stuck past it is the MAQ-318 belt's business, not the board's.
func DerivedStateFor(status string, hasPR bool, stopReason string) (Column, bool) {
	switch status {
	case "ready", "claimed":
		return ColInProgress, true
	case "review":
		return ColInReview, true
	case "changes_requested":
		return ColChangesRequested, true
	case "pending_approval":
		return ColNeedsHuman, true
	case "failed":
		if stopReason == "infra" {
			return ColBacklog, true
		}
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

// InfraRequeueArtifactPriority is the floor for a terminal infra failure
// whose task already pushed a branch/PR (MAQ-489). Work with an artifact is
// not speculative: leaving it below p2 makes both the p1/p2 promoter and
// the p3 idle-fill lane skip it, so it would sit in Backlog forever until a
// human re-ranked it. p1 is higher urgency and is preserved.
const InfraRequeueArtifactPriority = 2

// InfraRequeueUntriagedPriority is the fallback for a terminal infra stop
// whose card has no priority and no recorded artifact: p0 is never written
// back (it is invisible to every admission lane), so the card lands in the
// idle-fill shelf instead of becoming shelfware.
const InfraRequeueUntriagedPriority = 3

// infraRequeuePriority returns the priority a terminal infra stop writes
// back before the card lands in Backlog. A real existing priority is
// preserved, except that pushed work is floored at p2 and p0/no-priority is
// replaced by a lane admission can actually read.
func infraRequeuePriority(existing int, hasArtifact bool) int {
	p := existing
	if p < 1 || p > 4 {
		p = InfraRequeueUntriagedPriority
	}
	if hasArtifact && p > InfraRequeueArtifactPriority {
		p = InfraRequeueArtifactPriority
	}
	return p
}

// boardPriorityFromMeta parses the claim-time board priority captured in
// task metadata. A missing/malformed value is 0 ("No priority"); the requeue
// repair then picks a lane admission can read.
func boardPriorityFromMeta(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	return 0
}

// artifactFromInfraStop reports whether the failed leg had already produced
// reviewable work. A recorded PR is the explicit marker; the pre-stop status
// covers the local/no-PR flow, where a reviewer/fixer/merger only exists
// because the branch was pushed.
func artifactFromInfraStop(hasPR bool, fromStatus string) bool {
	if hasPR {
		return true
	}
	switch fromStatus {
	case "review", "changes_requested", "ready_to_merge":
		return true
	default:
		return false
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
		       COALESCE(t.pr_url, '') <> '',
		       COALESCE(t.metadata->>'stop_reason', ''),
		       COALESCE(t.metadata->>'board_priority', '0'),
		       COALESCE(t.metadata->>'infra_from_status', '')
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
		// Terminal infra requeue priority repair (MAQ-489). priority == 0
		// means no repair; priorityCurrent is the live board value when the
		// provider could read it, -1 when the metadata fallback was used.
		priority        int
		priorityCurrent int
	}
	var (
		derivedUpdates [][2]string // issueID, derived canonical name → pending_state
		pushes         []pushJob
	)
	for rows.Next() {
		var (
			issueID, pend, last, status, stopReason string
			attempts                                int
			nextAttempt                             time.Time
			hasPR                                   bool
			boardPriorityMeta                       string
			infraFromStatus                         string
		)
		if err := rows.Scan(&issueID, &pend, &last, &attempts, &nextAttempt, &status, &hasPR, &stopReason, &boardPriorityMeta, &infraFromStatus); err != nil {
			return 0, fmt.Errorf("pipeline: sync scan: %w", err)
		}
		var wantCol Column
		if pend == "" || pend == last {
			// Nothing unsynced is pending: the derived value may fill in.
			d, ok := DerivedStateFor(status, hasPR, stopReason)
			if !ok || d.String() == last {
				continue // unmapped status, or already mirrored
			}
			// Done is terminal for the mirror. A failed outline task can
			// still look like a Backlog candidate (DerivedStateFor) after the
			// card already reached Done; pushing that derivation would both
			// hide the finished card and overwrite last_synced_state, which
			// is exactly what the infra recovery's Done guard reads. Never
			// regress a finished mapping — a reopened task needs an explicit
			// transition, not an automatic derivation (MAQ-466 review r3).
			if last == ColDone.String() {
				continue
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
		job := pushJob{issueID: issueID, col: wantCol, attempts: attempts}
		if wantCol == ColBacklog && status == "failed" && stopReason == "infra" {
			// The card is being returned to the refill lane, not parked for
			// a human. Repair the priority in the same push so a flapping
			// provider outage cannot turn committed work into p0 shelfware.
			current, known := boardPriorityFromMeta(boardPriorityMeta), false
			if pr, ok := prov.(IssuePrioritizer); ok {
				if p, err := pr.IssuePriority(ctx, issueID); err != nil {
					log.Printf("pipeline: sync %s: read board priority: %v — using claim-time metadata", issueID, err)
				} else {
					current, known = p, true
				}
			}
			job.priority = infraRequeuePriority(current, artifactFromInfraStop(hasPR, infraFromStatus))
			job.priorityCurrent = current
			if !known {
				job.priorityCurrent = -1 // cannot prove it is already right
			}
		}
		pushes = append(pushes, job)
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
		}
		// Priority repair happens BEFORE the state move so the card never
		// lands in Backlog at p0, even between two provider writes (MAQ-489).
		// A failed priority write backs the whole transition off; retrying
		// the state-only push next tick would strand the card at p0.
		if colID != "" && p.priority > 0 {
			if pr, ok := prov.(IssuePrioritizer); ok && p.priority != p.priorityCurrent {
				if err := pr.SetIssuePriority(ctx, p.issueID, p.priority); err != nil {
					log.Printf("pipeline: sync %s: push priority %d: %v", p.issueID, p.priority, err)
					colID = ""
				}
			}
		}
		if colID != "" {
			if err := prov.SetIssueColumn(ctx, p.issueID, colID); err != nil {
				log.Printf("pipeline: sync %s: push %q: %v", p.issueID, p.col.String(), err)
				colID = ""
			}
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
// exactly once per URL (MAQ-10). Two dedup keys make the 10 s ticks
// idempotent: ticket_issue_map.pr_url_synced (the last URL successfully
// written) and pr_url_sync_failed (a URL the provider permanently refused —
// MAQ-329). A task with no PR (or an unchanged one) selects nothing. A
// failed provider call is retried on the next tick — UNLESS the failure is a
// hard reject (the card is archived or deleted, MAQ-329): Linear answers
// "Entity not found: Issue" on every mutation of an archived card while
// issue(id:) still resolves it, so retrying would re-charge the rejection
// forever (MAQ-269: one row storming every 10 s for ~2 days). Such rows are
// drained into pr_url_sync_failed and never re-selected for that URL — a
// DIFFERENT pr_url later still gets a fresh attempt. Returns the number of
// links pushed.
func SyncIssueLinks(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider) (int, error) {
	rows, err := pool.Query(ctx, `
		SELECT m.issue_id, t.pr_url
		FROM   ticket_issue_map m
		JOIN   tasks t ON t.id = m.task_id
		WHERE  t.pr_url IS NOT NULL AND t.pr_url <> ''
		       AND (m.pr_url_synced IS NULL OR m.pr_url_synced <> t.pr_url)
		       AND (m.pr_url_sync_failed IS NULL OR m.pr_url_sync_failed <> t.pr_url)`)
	if err != nil {
		return 0, fmt.Errorf("pipeline: pr-link select: %w", err)
	}
	defer rows.Close()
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
			if drainIfCardUnwritable(ctx, pool, prov, l, err) {
				continue
			}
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

// link is one pending pr-link writeback selected out of ticket_issue_map.
type link struct{ issueID, url string }

// drainIfCardUnwritable classifies a failed AddIssueLink writeback and, when
// the card is provably unable to ever accept it (MAQ-329), drains the row:
// pr_url_sync_failed records the refused URL so the next 10 s tick stops
// re-selecting it. Hard-reject evidence (either the probe's verdict):
//   - the card is archived — Linear hard-rejects every mutation with
//     "Entity not found: Issue" while issue(id:) still resolves (readable,
//     not writable), the exact MAQ-269 storm shape;
//   - the card is gone (deleted) — nothing left to write to.
//
// Everything else keeps the transient contract: no probe capability,
// probe failure (transport/auth), or a live card → retry on the next tick.
// A failed drain bookkeeping also returns false — the row retries and
// re-probes next tick, losing nothing.
func drainIfCardUnwritable(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, l link, writeErr error) bool {
	probe, ok := prov.(IssueArchivalProbe)
	if !ok {
		return false // pre-MAQ-329 providers keep the retry-on-next-tick contract
	}
	archived, err := probe.IssueArchived(ctx, l.issueID)
	var why string
	switch {
	case errors.Is(err, ErrIssueGone):
		why = "card deleted"
	case err != nil:
		log.Printf("pipeline: pr-link %s: archival probe failed (%v) — treating %v as transient", l.issueID, err, writeErr)
		return false
	case archived:
		why = "card archived"
	default:
		return false // live card: the write failure was a fluke, retry next tick
	}
	if _, err := pool.Exec(ctx, `
		UPDATE ticket_issue_map SET pr_url_sync_failed = $2, updated_at = NOW()
		WHERE issue_id = $1`, l.issueID, l.url); err != nil {
		log.Printf("pipeline: pr-link %s: drain bookkeeping: %v", l.issueID, err)
		return false
	}
	log.Printf("pipeline: pr-link %s: drained %s — %s, write hard-rejected (%v); never retried (MAQ-329)", l.issueID, l.url, why, writeErr)
	return true
}
