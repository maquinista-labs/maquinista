package pipeline

// Merger-leg ownership lock (MAQ-438). The merger episode marker says WHICH
// resolution is wanted; this lock says WHO is currently allowed to touch the
// task worktree for it. Without it, retiring an agents row (the resolve
// verb's stale-row cleanup) left the actual tmux/VM session alive: the old
// leg kept rebasing and pushing while a replacement leg ran in the same
// worktree (PR #216, 20/12/2026).
//
// The lock is task-scoped, not entry/attempt-scoped: a task has one worktree
// and only one merger may write it at a time. The holder refreshes
// heartbeat_at from transcript growth (monitor touch); a heartbeat older
// than MergerLockStaleAfter is abandoned and a new leg may take over. The
// resolve verb additionally sweeps every lingering merger pane for the task
// before spawning, so deliberate replacement never relies on the stale bound.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultMergerLockStale is the no-heartbeat takeover bound. A merger that
// has not grown its transcript for this long is a zombie/crash: holding the
// task lock forever would wedge every later episode. 15m is comfortably
// inside the 30m freeze watchdog bound while leaving room for long quiet
// tool calls (the transcript still grows during those in practice).
const DefaultMergerLockStale = 15 * time.Minute

// MergerLockStaleAfter resolves MAQUINISTA_MERGER_LOCK_STALE, falling back
// to DefaultMergerLockStale on absent or malformed values.
func MergerLockStaleAfter() time.Duration {
	for _, key := range []string{
		"MAQUINISTA_MERGER_LOCK_STALE",
		"MAQUINISTA_MERGER_HEARTBEAT_TIMEOUT",
		"MAQUINISTA_MERGER_LOCK_TTL",
	} {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			continue
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			log.Printf("pipeline: merger lock: invalid %s %q — using %s", key, v, DefaultMergerLockStale)
			return DefaultMergerLockStale
		}
		return d
	}
	return DefaultMergerLockStale
}

// mergerLockOwner is the read model of the task's current lock holder.
type mergerLockOwner struct {
	AgentID     string
	HeartbeatAt time.Time
}

// acquireMergerLock atomically claims the task for agentID. It returns the
// previous holder (empty on a fresh task) and acquired=false while another
// holder's heartbeat is still fresh. A stale heartbeat is taken over by the
// caller, which must retire/kill the previous leg.
func acquireMergerLock(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string, staleAfter time.Duration) (prevAgent string, acquired bool, err error) {
	if staleAfter <= 0 {
		staleAfter = DefaultMergerLockStale
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)

	var owner mergerLockOwner
	var stale bool
	err = tx.QueryRow(ctx, `
		SELECT agent_id, heartbeat_at,
		       heartbeat_at < NOW() - make_interval(secs => $2)
		FROM merger_locks
		WHERE task_id = $1
		FOR UPDATE
	`, taskID, staleAfter.Seconds()).Scan(&owner.AgentID, &owner.HeartbeatAt, &stale)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO merger_locks (task_id, agent_id, heartbeat_at, acquired_at)
			VALUES ($1, $2, NOW(), NOW())
		`, taskID, agentID); err != nil {
			return "", false, fmt.Errorf("pipeline: acquiring merger lock %s: %w", taskID, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("pipeline: reading merger lock %s: %w", taskID, err)
	}

	if owner.AgentID == agentID {
		// Re-acquire by the same live leg: refresh the timestamp.
		if _, err := tx.Exec(ctx, `
			UPDATE merger_locks SET heartbeat_at = NOW()
			WHERE task_id = $1 AND agent_id = $2
		`, taskID, agentID); err != nil {
			return "", false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return owner.AgentID, true, nil
	}
	if !stale {
		if err := tx.Commit(ctx); err != nil {
			return "", false, err
		}
		return owner.AgentID, false, nil
	}

	// Stale holder: take over. The caller retires/kills the previous leg.
	if _, err := tx.Exec(ctx, `
		UPDATE merger_locks
		SET agent_id = $2, heartbeat_at = NOW(), acquired_at = NOW()
		WHERE task_id = $1
	`, taskID, agentID); err != nil {
		return "", false, fmt.Errorf("pipeline: taking over merger lock %s: %w", taskID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return owner.AgentID, true, nil
}

// heartbeatMergerLock refreshes the task lock only while agentID still owns
// it. A stale takeover can change the owner at any moment, so the guarded
// UPDATE is important: an old zombie must not resurrect its own lock.
func heartbeatMergerLock(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE merger_locks SET heartbeat_at = NOW()
		WHERE task_id = $1 AND agent_id = $2
	`, taskID, agentID)
	return err
}

// TouchMergerLock records output-driven liveness for a merger agent (the
// monitor calls this whenever the leg's transcript grows). Non-merger
// agents have no lock row, so the guarded UPDATE is a no-op.
func TouchMergerLock(ctx context.Context, pool *pgxpool.Pool, agentID string) {
	if _, err := pool.Exec(ctx, `
		UPDATE merger_locks SET heartbeat_at = NOW()
		WHERE agent_id = $1
	`, agentID); err != nil {
		log.Printf("pipeline: merger lock: heartbeat %s: %v", agentID, err)
	}
}

// releaseMergerLock removes the task lock when agentID owns it. Empty
// agentID releases regardless of holder (used by whole-task sweeps).
func releaseMergerLock(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) {
	var err error
	if agentID == "" {
		_, err = pool.Exec(ctx, `DELETE FROM merger_locks WHERE task_id = $1`, taskID)
	} else {
		_, err = pool.Exec(ctx, `DELETE FROM merger_locks WHERE task_id = $1 AND agent_id = $2`, taskID, agentID)
	}
	if err != nil {
		log.Printf("pipeline: merger lock: release %s (agent %s): %v", taskID, agentID, err)
	}
}

// releaseMergerLockTx is the transaction-scoped form used by retire cleanup:
// the egress re-drive must free the dead merger's lock in the SAME tx as the
// guarded retire, so a fresh merger can acquire it on the next dispatch tick.
func releaseMergerLockTx(ctx context.Context, tx pgx.Tx, taskID, agentID string) error {
	if agentID == "" {
		_, err := tx.Exec(ctx, `DELETE FROM merger_locks WHERE task_id = $1`, taskID)
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM merger_locks WHERE task_id = $1 AND agent_id = $2`, taskID, agentID)
	return err
}

// mergerLockActive reports whether a merger leg still owns the task with a
// heartbeat inside the stale bound. The merge processor treats this like a
// live merger episode: it must not touch the worktree underneath it.
func mergerLockActive(ctx context.Context, pool *pgxpool.Pool, taskID string, staleAfter time.Duration) (bool, error) {
	if staleAfter <= 0 {
		staleAfter = DefaultMergerLockStale
	}
	var active bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM merger_locks
			WHERE task_id = $1
			  AND heartbeat_at >= NOW() - make_interval(secs => $2)
		)
	`, taskID, staleAfter.Seconds()).Scan(&active)
	return active, err
}

// releaseMergerLockByAgent removes any lock still owned by a retired leg.
func releaseMergerLockByAgent(ctx context.Context, pool *pgxpool.Pool, agentID string) {
	if _, err := pool.Exec(ctx, `DELETE FROM merger_locks WHERE agent_id = $1`, agentID); err != nil {
		log.Printf("pipeline: merger lock: release by agent %s: %v", agentID, err)
	}
}

// releaseOldMergerRow retires a lock's previous holder before a new spawn.
// Called for the narrow race where the lock went stale after the sweep.
func releaseOldMergerRow(ctx context.Context, pool *pgxpool.Pool, agentID string) {
	if agentID == "" {
		return
	}
	if _, err := pool.Exec(ctx, `
		UPDATE agents SET status = 'dead', last_seen = NOW()
		WHERE id = $1 AND status <> 'dead'
	`, agentID); err != nil {
		log.Printf("pipeline: merger lock: retire previous holder %s: %v", agentID, err)
	}
}

// sweepMergerSessions kills every lingering merger pane bound to a task,
// including rows already marked dead whose tmux_window survived. The resolve
// verb calls this BEFORE RetireTaskAgents (which clears tmux_window), so a
// replacement leg starts only after the old merge loop is gone.
func sweepMergerSessions(ctx context.Context, pool *pgxpool.Pool, taskID, sessionName string, killWindow func(session, windowID string) error) error {
	rows, err := pool.Query(ctx, `
		SELECT id, COALESCE(tmux_session, ''), COALESCE(instance_ref, '')
		FROM agents
		WHERE task_id = $1 AND role = '`+mergerRole+`'
		  AND instance_ref IS NOT NULL AND instance_ref <> ''
	`, taskID)
	if err != nil {
		return fmt.Errorf("pipeline: merger sweep %s: %w", taskID, err)
	}
	type pane struct{ id, session, window string }
	var panes []pane
	for rows.Next() {
		var p pane
		if err := rows.Scan(&p.id, &p.session, &p.window); err != nil {
			rows.Close()
			return err
		}
		panes = append(panes, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	releaseMergerLock(ctx, pool, taskID, "")
	for _, p := range panes {
		killReviewerPane(sessionName, p.session, p.window, killWindow)
		log.Printf("pipeline: merger sweep: killed lingering merger pane %s for task %s", p.id, taskID)
	}
	return nil
}

// mergerStaleLockSweepPass frees task locks whose heartbeat is past the
// stale bound, retiring and killing the old holder before the normal spawn
// pass runs. Without this a dead leg's fresh-at-crash lock would block the
// task until the full stale window, and a still-running stale zombie would
// keep the unique-live slot forever.
func mergerStaleLockSweepPass(ctx context.Context, pool *pgxpool.Pool, sessionName string, killWindow func(session, windowID string) error, staleAfter time.Duration) error {
	if staleAfter <= 0 {
		staleAfter = DefaultMergerLockStale
	}
	rows, err := pool.Query(ctx, `
		SELECT l.task_id, l.agent_id,
		       COALESCE(a.tmux_session, ''), COALESCE(a.instance_ref, '')
		FROM merger_locks l
		LEFT JOIN agents a ON a.id = l.agent_id
		WHERE l.heartbeat_at < NOW() - make_interval(secs => $1)
	`, staleAfter.Seconds())
	if err != nil {
		return err
	}
	type stale struct{ taskID, agentID, session, window string }
	var stales []stale
	for rows.Next() {
		var s stale
		if err := rows.Scan(&s.taskID, &s.agentID, &s.session, &s.window); err != nil {
			rows.Close()
			return err
		}
		stales = append(stales, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, s := range stales {
		// Claim the stale row atomically: if a heartbeat landed between the
		// scan and here, the DELETE matches nothing and the leg keeps it.
		tag, err := pool.Exec(ctx, `
			DELETE FROM merger_locks
			WHERE task_id = $1 AND agent_id = $2
			  AND heartbeat_at < NOW() - make_interval(secs => $3)
		`, s.taskID, s.agentID, staleAfter.Seconds())
		if err != nil {
			log.Printf("pipeline: merger lock: stale sweep %s: %v", s.taskID, err)
			continue
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		if _, err := pool.Exec(ctx, `
			UPDATE agents SET status = 'dead', last_seen = NOW()
			WHERE id = $1 AND status <> 'dead'
		`, s.agentID); err != nil {
			log.Printf("pipeline: merger lock: retire stale holder %s: %v", s.agentID, err)
		}
		killReviewerPane(sessionName, s.session, s.window, killWindow)
		log.Printf("pipeline: merger lock: stale lock on %s held by %s (no heartbeat for %s) — took over", s.taskID, s.agentID, DurHuman(staleAfter))
	}
	return nil
}

// Exported lock seams for callers/tests outside the pipeline package. The
// dispatch and resolve paths use the unexported forms directly.
func AcquireMergerLock(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string, staleAfter time.Duration) (string, bool, error) {
	return acquireMergerLock(ctx, pool, taskID, agentID, staleAfter)
}

func HeartbeatMergerLock(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) error {
	return heartbeatMergerLock(ctx, pool, taskID, agentID)
}

func ReleaseMergerLock(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) {
	releaseMergerLock(ctx, pool, taskID, agentID)
}

func SweepMergerSessions(ctx context.Context, pool *pgxpool.Pool, taskID, sessionName string, killWindow func(session, windowID string) error) error {
	return sweepMergerSessions(ctx, pool, taskID, sessionName, killWindow)
}

func MergerLockActive(ctx context.Context, pool *pgxpool.Pool, taskID string, staleAfter time.Duration) (bool, error) {
	return mergerLockActive(ctx, pool, taskID, staleAfter)
}
