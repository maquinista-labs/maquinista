package pipeline

// Board reconciler (G8, MAQ-483). With the engine as the only admission
// writer, the board is a derived projection of the tasks state machine. This
// pass is the cosmetic hygiene belt for the two contradictions the sync loop
// cannot repair on its own:
//
//   - a ghost "In Progress" card with no live task row (the MAQ-430/431
//     shape: a hand move that minted an inflight card nobody owns);
//   - a merged task (status=done) whose card is still sitting in an open
//     lane (the post-merge window MAQ-353/354 exposed).
//
// It moves card STATE only and announces every move. It never rewrites a
// card body: the board's mid-flight law (§9c) is not negotiable.
//
// The same pass records the DB-vs-board inflight comparison. DB is the
// admission source; the board count is evidence, not a decision input.

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultBoardReconcileInterval = 5 * time.Minute
	// inflightDivergenceGrace is how long DB and board may disagree before
	// the reconciler logs it. A short post-merge window is expected; a
	// persistent divergence is a regression signal.
	inflightDivergenceGrace = 5 * time.Minute
)

// boardActiveStates are the lanes whose card count corresponds to the DB's
// active task statuses. Todo/Backlog are queues, not inflight; Needs Human
// is parked (no leg), matching pending_approval's exclusion.
var boardActiveStates = map[string]bool{
	ColInProgress.String():       true,
	ColInReview.String():         true,
	ColChangesRequested.String(): true,
	ColReadyToMerge.String():     true,
}

// BoardReconcileResult is one pass's evidence. Counts are recorded in
// board_reconcile_runs and mirrored on the bridge heartbeat.
type BoardReconcileResult struct {
	BoardOpen          int
	BoardInflight      int
	DBInflight         int
	Divergence         int
	DivergenceSince    *time.Time
	GhostInProgress    int
	MergedStuckOpen    int
	GhostsMoved        int
	MergedMoved        int
	MoveFailures       int
	Note               string
}

// boardActiveCount is the board half of the inflight comparison.
func boardActiveCount(issues []OperatorIssue) int {
	n := 0
	for _, iss := range issues {
		if boardActiveStates[iss.State] {
			n++
		}
	}
	return n
}

// RunBoardReconciler reconciles the board every interval until ctx is
// cancelled. A provider without BoardStateSource is a clean no-op (the DB
// remains the source of admission truth).
func RunBoardReconciler(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, interval time.Duration) error {
	if interval <= 0 {
		interval = defaultBoardReconcileInterval
	}
	log.Printf("pipeline: board reconciler every %s (team %s)", interval, teamID)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := ReconcileBoardOnce(ctx, pool, prov, teamID, time.Now()); err != nil {
			log.Printf("pipeline: board reconcile tick: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type boardMove struct {
	issue  OperatorIssue
	target Column
	reason string
}

// ReconcileBoardOnce is one reconciler pass. It reads the open machine cards,
// compares them with ticket_issue_map/tasks, moves the two contradiction
// classes it owns, announces the moves, and records the DB/board inflight
// metric. A provider without BoardStateSource returns an empty result.
func ReconcileBoardOnce(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, teamID string, now time.Time) (BoardReconcileResult, error) {
	var res BoardReconcileResult
	src, ok := prov.(BoardStateSource)
	if !ok || src == nil {
		return res, nil
	}
	issues, err := src.BoardIssues(ctx, teamID)
	if err != nil {
		return res, fmt.Errorf("board reconciler: board snapshot: %w", err)
	}
	res.BoardOpen = len(issues)
	res.BoardInflight = boardActiveCount(issues)

	dbInflight, err := boardInflightDB(ctx, pool)
	if err != nil {
		return res, fmt.Errorf("board reconciler: db inflight: %w", err)
	}
	res.DBInflight = dbInflight
	res.Divergence = absInt(res.BoardInflight - res.DBInflight)

	ids := make([]string, 0, len(issues))
	for _, iss := range issues {
		ids = append(ids, iss.ID)
	}
	dbStatus := map[string]string{}
	if len(ids) > 0 {
		rows, err := pool.Query(ctx, `
			SELECT m.issue_id, t.status
			FROM   ticket_issue_map m
			JOIN   tasks t ON t.id = m.task_id
			WHERE  m.issue_id = ANY($1)`, ids)
		if err != nil {
			return res, fmt.Errorf("board reconciler: task statuses: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var issueID, status string
			if err := rows.Scan(&issueID, &status); err != nil {
				return res, fmt.Errorf("board reconciler: scan task status: %w", err)
			}
			dbStatus[issueID] = status
		}
		if err := rows.Err(); err != nil {
			return res, fmt.Errorf("board reconciler: task status rows: %w", err)
		}
		rows.Close()
	}

	var moves []boardMove
	for _, iss := range issues {
		status, mapped := dbStatus[iss.ID]
		switch {
		case iss.State == ColInProgress.String() && !mapped:
			// A hand-moved In Progress card with no task row. Parking it in
			// Backlog removes the ghost inflight and lets the engine's own
			// admission decide whether it is real work again.
			res.GhostInProgress++
			moves = append(moves, boardMove{issue: iss, target: ColBacklog, reason: "ghost In Progress (no task row)"})
		case mapped && status == "done" && iss.State != ColDone.String():
			// The task merged; the card did not follow. This is the
			// post-merge open-card contradiction.
			res.MergedStuckOpen++
			moves = append(moves, boardMove{issue: iss, target: ColDone, reason: "merged task still open on the board"})
		}
	}

	if len(moves) > 0 {
		cols, cerr := prov.Columns(ctx, teamID)
		if cerr != nil {
			res.MoveFailures += len(moves)
			log.Printf("pipeline: board reconciler: resolving columns: %v", cerr)
		} else {
			for _, mv := range moves {
				target := mv.target
				if _, ok := cols[target]; !ok && target == ColBacklog {
					// A board without a Backlog lane: park in Needs Human so
					// the ghost is loudly parked instead of left in flight.
					target = ColNeedsHuman
				}
				columnID, ok := cols[target]
				if !ok {
					res.MoveFailures++
					log.Printf("pipeline: board reconciler: %s (%s): board has no %q column — left for a human", mv.issue.Key, mv.issue.ID, target.String())
					continue
				}
				if err := prov.SetIssueColumn(ctx, mv.issue.ID, columnID); err != nil {
					res.MoveFailures++
					log.Printf("pipeline: board reconciler: move %s (%s) → %s: %v", mv.issue.Key, mv.issue.ID, target.String(), err)
					continue
				}
				switch target {
				case ColDone:
					res.MergedMoved++
				default:
					res.GhostsMoved++
				}
				log.Printf("pipeline: board reconciler: moved %s (%s) → %s — %s", mv.issue.Key, mv.issue.ID, target.String(), mv.reason)
			}
		}
	}

	if res.GhostInProgress > 0 || res.MergedStuckOpen > 0 {
		res.Note = fmt.Sprintf("ghost_in_progress=%d merged_stuck_open=%d ghosts_moved=%d merged_moved=%d move_failures=%d",
			res.GhostInProgress, res.MergedStuckOpen, res.GhostsMoved, res.MergedMoved, res.MoveFailures)
		if err := Notifyf(ctx, pool, "🧹 Board reconciler: %d ghost In Progress card(s) with no task row, %d merged card(s) still open — moved %d/%d (state only, never a body rewrite).", res.GhostInProgress, res.MergedStuckOpen, res.GhostsMoved, res.MergedMoved); err != nil {
			log.Printf("pipeline: board reconciler: notify: %v", err)
		}
	}

	since, err := recordBoardReconcile(ctx, pool, res, now)
	if err != nil {
		return res, fmt.Errorf("board reconciler: record: %w", err)
	}
	res.DivergenceSince = since
	if res.Divergence > 0 && since != nil && now.Sub(*since) >= inflightDivergenceGrace {
		log.Printf("pipeline: board reconciler: inflight divergence %d (db=%d board=%d) persisted since %s — DB is authoritative; investigate the board writer",
			res.Divergence, res.DBInflight, res.BoardInflight, since.UTC().Format(time.RFC3339))
	}
	return res, nil
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// recordBoardReconcile appends the pass evidence, computes the rolling 24h
// ghost metric, and updates the heartbeat's current counts + divergence
// episode anchor. A clean pass (divergence zero) resets the anchor.
func recordBoardReconcile(ctx context.Context, pool *pgxpool.Pool, res BoardReconcileResult, now time.Time) (*time.Time, error) {
	if _, err := pool.Exec(ctx, `
		INSERT INTO board_reconcile_runs
			(ran_at, board_open, board_inflight, db_inflight, inflight_divergence,
			 ghost_in_progress, merged_stuck_open, ghosts_moved, merged_moved,
			 move_failures, note)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		now, res.BoardOpen, res.BoardInflight, res.DBInflight, res.Divergence,
		res.GhostInProgress, res.MergedStuckOpen, res.GhostsMoved, res.MergedMoved,
		res.MoveFailures, res.Note); err != nil {
		return nil, err
	}

	var ghosts24h, merged24h int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(ghost_in_progress), 0), COALESCE(SUM(merged_stuck_open), 0)
		FROM   board_reconcile_runs
		WHERE  ran_at > $1::timestamptz - INTERVAL '24 hours'`, now).Scan(&ghosts24h, &merged24h); err != nil {
		return nil, err
	}

	var since *time.Time
	if err := pool.QueryRow(ctx, `
		INSERT INTO bridge_heartbeat
			(id, inflight_db, inflight_board, inflight_divergence_since,
			 board_ghost_count, board_merged_stuck_count, board_ghost_24h,
			 board_merged_24h, board_reconciled_at)
		VALUES (1, $1, $2, CASE WHEN $3 > 0 THEN $4 ELSE NULL END, $5, $6, $7, $8, $4)
		ON CONFLICT (id) DO UPDATE
		SET inflight_db               = EXCLUDED.inflight_db,
		    inflight_board            = EXCLUDED.inflight_board,
		    inflight_divergence_since = CASE WHEN $3 > 0
		                                     THEN COALESCE(bridge_heartbeat.inflight_divergence_since, $4)
		                                     ELSE NULL END,
		    board_ghost_count         = EXCLUDED.board_ghost_count,
		    board_merged_stuck_count  = EXCLUDED.board_merged_stuck_count,
		    board_ghost_24h           = EXCLUDED.board_ghost_24h,
		    board_merged_24h          = EXCLUDED.board_merged_24h,
		    board_reconciled_at       = EXCLUDED.board_reconciled_at,
		    updated_at                = NOW()
		RETURNING inflight_divergence_since`,
		res.DBInflight, res.BoardInflight, res.Divergence, now,
		res.GhostInProgress, res.MergedStuckOpen, ghosts24h, merged24h).Scan(&since); err != nil {
		return nil, err
	}
	return since, nil
}

// BoardGhostCount24h is the before/after regression metric: how many ghost
// In Progress and merged-stuck-open findings the board produced in the last
// 24 hours (one observation per reconciler pass).
func BoardGhostCount24h(ctx context.Context, pool *pgxpool.Pool, now time.Time) (ghosts, merged int64, err error) {
	err = pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(ghost_in_progress), 0), COALESCE(SUM(merged_stuck_open), 0)
		FROM   board_reconcile_runs
		WHERE  ran_at > $1::timestamptz - INTERVAL '24 hours'`, now).Scan(&ghosts, &merged)
	if err == pgx.ErrNoRows {
		return 0, 0, nil
	}
	return ghosts, merged, err
}
