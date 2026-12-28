// Package taskscheduler implements §D.4: drains the ready-tasks queue,
// ensures a per-task implementor agent exists, enqueues its /work-on-task
// inbox row, and flips the task to 'claimed'. Designed for multiple
// replicas — FOR UPDATE SKIP LOCKED + uq_agents_task_live keep each task
// dispatched exactly once.
package taskscheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/agentspawn"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
	"github.com/maquinista-labs/maquinista/internal/orchestrator"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/proofcontract"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// EnsureAgentFn is a thin adapter so the scheduler can be tested without
// importing the real orchestrator spawner chain. Production injects
// orchestrator.EnsureAgent via a closure that also supplies a Spawner.
type EnsureAgentFn func(ctx context.Context, role, taskID string) (agentID string, err error)

// parkNoWorktreeNote is the task_context verdict row recorded when a task is
// parked for having no worktree_path (DispatchOne claim-time park and the
// ParkUnspawnable backstop share it).
const parkNoWorktreeNote = "no worktree_path — implementor can never spawn (EnsureAgent refuses worktree-less tasks by design); parked needs-human"

// parkRunnerNotReadyNote is the task_context verdict row recorded when a
// spawn died genuinely (MAQ-299): two full ready-waits, no runner process,
// no session — requeueing would only mint the next -rN round.
const parkRunnerNotReadyNote = "runner never became ready after spawn + one in-place retry (no pane process, no session store growth) — parked needs-human instead of requeueing into the -rN churn loop (MAQ-299)"

// parkSpawnChurnNote is the task_context verdict row recorded when a task
// burned its leg budget: N legs died inside the churn window, all of them
// after spawn or during readiness. Parking is the only safe exit — requeueing
// just mints leg N+1 (MAQ-294 r2..r13, MAQ-342 99 legs).
const parkSpawnChurnNote = "spawn churn cord tripped: the task burned its dead-leg budget inside the window (legs died on spawn/readiness, no artifact) — parked needs-human instead of minting another -rN leg (MAQ-294/MAQ-342)"

// parkMintExhaustedNote is the task_context verdict row recorded when the
// agent-id mint can never produce another id. Older builds returned
// "mintAgentID: exhausted retries" after a hard 99-candidate cap; newer ones
// resolve max+1 in one query, but a future hard mint failure is still
// immutable. Requeueing it only produces the hot ready→claimed→ready loop
// that starved the whole ready queue (MAQ-342/MAQ-346).
const parkMintExhaustedNote = "agent-id mint exhausted: no free implementor id can be minted for this task (immutable mint failure) — parked needs-human instead of requeueing the same task into a hot ready→claimed→ready loop (MAQ-346)"

// mintExhaustedMarker is the immutable failure string emitted by older builds
// (the 99-candidate cap). The cap is gone, but a deployment can still run an
// old orchestrator during a rolling upgrade; recognising the marker keeps
// that failure parked instead of hot-looping.
const mintExhaustedMarker = "mintAgentID: exhausted retries"

// isMintExhaustedErr reports the immutable mint failure. Any retry of the
// same task hits the same id space, so DispatchOne must park, not requeue.
func isMintExhaustedErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), mintExhaustedMarker)
}

// Config bundles scheduler knobs.
type Config struct {
	PollInterval time.Duration
	EnsureAgent  EnsureAgentFn
	// ParkGrace is how long a claimed task with no worktree_path and no
	// live agent sits before ParkUnspawnable parks it needs-human
	// (MAQ-13 backstop). <= 0 → default 10m, overridable via
	// MAQUINISTA_WORKTREE_GRACE.
	ParkGrace time.Duration
	// SessionName is the tmux session frozen-agent panes are killed from
	// (MAQ-31 freeze arms; used when the row's own tmux_session is empty).
	SessionName string
	// KillWindow is best-effort pane cleanup on freeze retires (MAQ-31;
	// tmux.KillWindow-shaped). nil skips it — the row still retires.
	KillWindow func(session, windowID string) error
	// ParkFanout fans a needs-human park out beyond the Pipeline topic
	// (MAQ-34): the cmd layer wires it to pipeline.NotifyParkFanout with
	// gh + provider, so the PR and the mapped ticket issue learn the task
	// is parked and how to approve. nil skips the fan-out (tests).
	ParkFanout func(ctx context.Context, taskID, summary string)
	// PaneExists probes whether a tmux pane exists for an agent id
	// (tmux.WindowNameExists-shaped, name-based — MAQ-38 AC 2). The
	// implementor freeze arm rides the answer on every retire note so a
	// freeze with a live pane (the stale-id starvation signature) is
	// diagnosable from the 🆘 alone. nil → notes say "unknown".
	PaneExists func(session, name string) bool
	// BranchUpToDate probes the silent-success artifacts question
	// (ADR-0008): is the task worktree's branch clean and current with
	// base? The freeze arm consults it when retiring a silent success —
	// open PR + branch current sends the task straight to review instead
	// of respawning. git.BranchUpToDate in production; nil → never
	// straight-to-review (plain requeue, still no budget burned).
	BranchUpToDate func(worktree string) bool
	// MonitorPollInterval mirrors config.Config.MonitorPollInterval (the
	// transcript monitor's poll cadence, MONITOR_POLL_INTERVAL). The
	// restart-cohort sweep defers until a few intervals after boot so the
	// monitor's first poll can touch post-boot transcripts before the
	// sweep judges silence. <= 0 → default 2s (config's default).
	MonitorPollInterval time.Duration
}

// liveAgentStatusSQL is the set of agents.status values that mean "a pane
// is actually working this task". `stopped` is deliberately excluded
// (MAQ-18): task-scoped SpawnFresh pre-registers its row as 'stopped' and
// only flips it to 'running' once the pane exists
// (agentspawn.SpawnFresh), and the sidecar marks rows 'stopped' when a
// window vanishes mid-drive (sidecar.Manager). In both cases the pane is
// gone, so the row must never wedge a task. Persistent rows use the
// explicit `provisioning` boot state instead (MAQ-463: `stopped` there is
// user intent, and reconcile never revives it); this package only reasons
// about task-scoped rows, whose BOOT transient remains `stopped`.
const liveAgentStatusSQL = `'running','idle','working','spawning'`

// LiveAgentStatusSQL exposes the liveness predicate as a SQL list literal
// (`'running','idle','working','spawning'`). Callers that ask "would a
// restart decapitate someone?" MUST use this, not the uq_agents_task_live
// uniqueness predicate (`status != 'dead'`): that one also matches parked
// rows ('stopped'/'archived') — panes that are already gone — so a single
// zombie row wedges the deploy drain forever (deploy-on-merge stalls on
// "waiting for pipeline idle" with nothing actually running).
func LiveAgentStatusSQL() string { return liveAgentStatusSQL }

// staleClaimBoundSQL is how old a 'claimed' task must be — with no live
// task-scoped agent row — before ReapStaleClaims releases it back to
// 'ready'. The bound is what keeps the reaper away from fresh claims:
// DispatchOne commits 'claimed' BEFORE EnsureAgent inserts the agent row,
// and that task-scoped row itself starts life as 'stopped' for up to ~15s
// (SpawnFresh's ready-wait; persistent rows use `provisioning`, MAQ-463).
// Both windows are far shorter than this.
const staleClaimBoundSQL = `INTERVAL '5 minutes'`

// Run drives the task-scheduler loop until ctx is cancelled.
//
// Wake triggers: LISTEN task_events (from migration 004) with a
// PollInterval ticker fallback. Each wake drains every eligible task.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	if cfg.EnsureAgent == nil {
		return errors.New("taskscheduler: EnsureAgent required")
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.ParkGrace <= 0 {
		cfg.ParkGrace = DefaultParkGrace
		if v := os.Getenv(ParkGraceEnv); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d > 0 {
				cfg.ParkGrace = d
			}
		}
	}
	if cfg.MonitorPollInterval <= 0 {
		cfg.MonitorPollInterval = 2 * time.Second
	}

	// Freeze bounds + respawn cap (MAQ-31): shared with the pipeline's
	// dispatch watchdog — one env trio tunes every freeze arm.
	idleAfter, spawnGrace := pipeline.FreezeBoundsFromEnv()
	respawnCap := pipeline.FreezeRespawnCapFromEnv()

	// MAQ-31 AC 3: heal the crash-restart cohort ONCE per boot — but not
	// immediately. The sweep's transcript veto (spare a crash-surviving
	// pane that is mid-turn) can only observe post-boot growth after the
	// monitor's first poll, which lands ~one poll interval after `go
	// mon.Run` and only fires on offset advance. A sweep at +0s races (and
	// structurally always beats) the monitor: every pre-boot row still has
	// a pre-boot/NULL last_transcript_at, the veto is dead code, and a live
	// mid-turn pane is murdered on sight — the 04/10 newborn-kill class in
	// a new disguise. So the sweep waits out a small grace of a few monitor
	// polls and runs on the first wake past it: a true ghost heals at
	// +~30s instead of +0s (no functional loss); a streaming survivor's
	// post-boot touch lands inside the grace and vetoes the heal.
	started := time.Now()
	sweepGrace := 3 * cfg.MonitorPollInterval
	swept := false

	return db.NotifyLoop{
		ConnConfig: pool.Config().ConnConfig,
		Channels:   []string{"task_events"},
		Poll:       cfg.PollInterval,
		Drain: func(ctx context.Context) {
			if !swept && time.Since(started) >= sweepGrace {
				swept = true
				if healed, err := HealRestartCohort(ctx, pool, started, spawnGrace, cfg.SessionName, cfg.KillWindow); err != nil {
					log.Printf("taskscheduler: restart cohort sweep: %v", err)
				} else if healed > 0 {
					log.Printf("taskscheduler: restart cohort sweep healed %d frozen agent(s)", healed)
				}
			}
			if err := drain(ctx, pool, cfg); err != nil {
				log.Printf("taskscheduler: %v", err)
			}
			// MAQ-13 backstop: claimed tasks with no worktree_path and no live
			// agent are unspawnable forever (the scheduler only claims 'ready'
			// rows, so nothing revisits them). Park past grace, exactly once.
			if parked, perr := ParkUnspawnable(ctx, pool, cfg.ParkGrace, cfg.ParkFanout); perr != nil {
				log.Printf("taskscheduler: park unspawnable: %v", perr)
			} else if parked > 0 {
				log.Printf("taskscheduler: parked %d unspawnable claimed task(s) needs-human", parked)
			}
			// Self-heal: a claimed task whose agent has no inbox row (spawn
			// raced the enqueue, mailbox dropped it, crash mid-dispatch) would
			// otherwise sit idle forever. Re-enqueue on each wake.
			healed, herr := HealMissingInbox(ctx, pool)
			if herr != nil {
				log.Printf("taskscheduler: heal missing inbox: %v", herr)
			} else if healed > 0 {
				log.Printf("taskscheduler: healed %d task(s) with missing inbox prompt", healed)
			}
			// ADR-0008 F2: one-shot completion nudges for turn-ended implementor
			// rounds — BEFORE the freeze arm, which excludes nudged-fresh agents
			// from its candidates (the arms are disjoint by predicate; at the
			// boundary the nudge gets one tick to land before the retire).
			if nudged, nerr := NudgeTurnEndedClaims(ctx, pool, idleAfter, spawnGrace); nerr != nil {
				log.Printf("taskscheduler: nudge turn-ended claims: %v", nerr)
			} else if nudged > 0 {
				log.Printf("taskscheduler: nudged %d turn-ended implementor(s)", nudged)
			}
			// MAQ-31: retire implementor-phase freezes (claimed tasks whose live
			// agent row went silent past the freeze bounds) BEFORE the reaper —
			// the retire is what lets the reaper's all-rows-non-live check pass
			// on the next line, same wake. ADR-0008: silent successes (turn end
			// observed) retire without burning respawn budget; true freezes
			// keep the cap/park circuit.
			if retired, ferr := RetireFrozenClaims(ctx, pool, idleAfter, spawnGrace, respawnCap, cfg.SessionName, cfg.KillWindow, cfg.PaneExists, cfg.BranchUpToDate); ferr != nil {
				log.Printf("taskscheduler: retire frozen claims: %v", ferr)
			} else if retired > 0 {
				log.Printf("taskscheduler: retired %d frozen claim agent(s)", retired)
			}
			// Reaper: a claimed task whose agent row died mid-flight (pane
			// vanished, daemon restart raced the spawn) is released back to
			// 'ready' once the claim is stale — otherwise nothing will ever
			// pick it up again.
			reaped, rerr := ReapStaleClaims(ctx, pool)
			if rerr != nil {
				log.Printf("taskscheduler: reap stale claims: %v", rerr)
			} else if reaped > 0 {
				log.Printf("taskscheduler: reaped %d stale claim(s) back to ready", reaped)
			}
		},
	}.Run(ctx)
}

func drain(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	for {
		dispatched, err := DispatchOne(ctx, pool, cfg)
		if err != nil {
			return err
		}
		if !dispatched {
			// Nothing claimable this pass. If ready tasks were skipped
			// because a live agent still holds them, journal why (MAQ-18:
			// no silent skips).
			if _, err := LogBlockedReadyTasks(ctx, pool); err != nil {
				log.Printf("taskscheduler: blocked-task report: %v", err)
			}
			return nil
		}
	}
}

// LogBlockedReadyTasks journals every 'ready' task that is being skipped
// because a live agent row still holds it or because it is owner-addressed
// (delegated over A2A), one log line per reason. Returns the number of blocked
// tasks reported. This is the visible counterpart of the claim filter: before
// MAQ-18 a 'stopped' agent row silenced a task with zero trace in the logs.
func LogBlockedReadyTasks(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx, `
		SELECT t.id, a.id, a.status
		FROM tasks t
		JOIN agents a
		  ON a.task_id = t.id
		 AND a.status IN (`+liveAgentStatusSQL+`)
		WHERE t.status = 'ready'
		ORDER BY t.priority DESC, t.created_at, a.id
	`)
	if err != nil {
		return 0, fmt.Errorf("query blocked ready tasks: %w", err)
	}
	defer rows.Close()
	type blocked struct{ taskID, agentID, status string }
	var found []blocked
	for rows.Next() {
		var b blocked
		if err := rows.Scan(&b.taskID, &b.agentID, &b.status); err != nil {
			return 0, err
		}
		found = append(found, b)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close()
	for _, b := range found {
		log.Printf("taskscheduler: ready task %s skipped: held by live agent %s (status=%s)",
			b.taskID, b.agentID, b.status)
	}

	// Owner-addressed ready tasks are reserved for their A2A delegate hand-off:
	// spawning an implementor here would double-dispatch the same ask. Journal
	// the skip instead of leaving it silent.
	ownerRows, err := pool.Query(ctx, `
		SELECT id, owner_agent_id
		FROM tasks
		WHERE status = 'ready' AND NULLIF(owner_agent_id, '') IS NOT NULL
		ORDER BY priority DESC, created_at
	`)
	if err != nil {
		return len(found), fmt.Errorf("query owner-addressed ready tasks: %w", err)
	}
	defer ownerRows.Close()
	type ownerAddressed struct{ taskID, ownerID string }
	var owned []ownerAddressed
	for ownerRows.Next() {
		var o ownerAddressed
		if err := ownerRows.Scan(&o.taskID, &o.ownerID); err != nil {
			return len(found), err
		}
		owned = append(owned, o)
	}
	if err := ownerRows.Err(); err != nil {
		return len(found), err
	}
	ownerRows.Close()
	for _, o := range owned {
		log.Printf("taskscheduler: ready task %s skipped: owner-addressed to %s — delegation is the dispatch path",
			o.taskID, o.ownerID)
	}
	return len(found) + len(owned), nil
}

// ReapStaleClaims releases 'claimed' tasks whose task-scoped agent rows
// are ALL non-live (stopped/archived/dead) and whose claim is older than
// staleClaimBoundSQL — the mid-flight death case: implementor pane
// vanishes, the sidecar parks the row at 'stopped', and the task would
// otherwise sit 'claimed' forever with nobody working it. The claimed_at
// bound keeps the reaper away from fresh claims, whose task-scoped agent
// row does not exist yet (claimed is committed before EnsureAgent) or is
// still in SpawnFresh's 'stopped' pre-registration phase (persistent rows
// are never task-scoped). Agent rows themselves are left alone:
// DispatchOne's claim-TX release handles them when the task is re-claimed.
func ReapStaleClaims(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx, `
		UPDATE tasks t
		SET status = 'ready', claimed_by = NULL, claimed_at = NULL, owner_agent_id = NULL
		WHERE t.status = 'claimed'
		  AND t.claimed_at < NOW() - `+staleClaimBoundSQL+`
		  AND NOT EXISTS (
		        SELECT 1 FROM agents a
		        WHERE a.task_id = t.id AND a.status IN (`+liveAgentStatusSQL+`)
		      )
		RETURNING t.id
	`)
	if err != nil {
		return 0, fmt.Errorf("reap stale claims: %w", err)
	}
	defer rows.Close()
	var reaped []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		reaped = append(reaped, id)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range reaped {
		// MAQ-22: the guarded UPDATE above flips the row exactly once per
		// release, so the requeue-after-heal one-liner is exactly-once too.
		// Task-stamped (MAQ-37): the issue/PR links ride with the note.
		pipeline.NotifyTaskf(ctx, pool, id, "🔄 Re-armed — %s: requeued to ready — stale claim healed (the agent died mid-flight); a fresh implementor picks it up. No action needed.",
			pipeline.TaskTitle(ctx, pool, id))
	}
	return len(reaped), nil
}

// taskHasOpenPR reports whether a ready task already carries a live PR
// artifact. pr_state is authoritative: only an explicit 'open' counts.
// An empty/NULL state is NOT an open PR — the re-dispatch transitions
// (pre-review gate, no-artifact review/fixer delivery, undelivered approval
// intent) deliberately clear pr_state while leaving pr_url in place to
// request a fresh implementation, and those rows must reach EnsureAgent.
// A live merge_queue entry is handled separately: it implies the task is
// past review and belongs in ready_to_merge (MAQ-436).
func taskHasOpenPR(prURL, prState string) bool {
	if strings.TrimSpace(prURL) == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(prState), "open")
}

// openPRSuffix renders the URL as a log/observation suffix when known.
func openPRSuffix(prURL string) string {
	if u := strings.TrimSpace(prURL); u != "" {
		return " (" + u + ")"
	}
	return ""
}

// DispatchOne claims one ready task that has no live agent and routes it.
// A task whose only agent rows are 'stopped'/'archived'/'dead' IS
// claimable — those rows are released (flipped to 'dead') atomically with
// the claim so the uq_agents_task_live slot is free for the fresh spawn.
// Returns (true, nil) on dispatch, (false, nil) when nothing is ready.
func DispatchOne(ctx context.Context, pool *pgxpool.Pool, cfg Config) (bool, error) {
	var taskID string
	var roleFromMeta *string
	var worktree *string
	var prURL, prState, ticketIssue string
	var liveMerge bool

	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	err = tx.QueryRow(ctx, `
		SELECT id, metadata->>'role', worktree_path,
		       COALESCE(pr_url, ''), COALESCE(pr_state, ''),
		       COALESCE(metadata->>'ticket_issue_id', ''),
		       EXISTS (
		         SELECT 1 FROM merge_queue q
		         WHERE q.task_id = t.id AND q.status IN ('pending','merging'))
		FROM tasks t
		WHERE status = 'ready'
		  AND (t.owner_agent_id IS NULL OR t.owner_agent_id = '')
		  AND (t.spawn_backoff_until IS NULL OR t.spawn_backoff_until <= NOW())
		  AND NOT EXISTS (
		        SELECT 1 FROM agents a
		        WHERE a.task_id = t.id AND a.status IN (`+liveAgentStatusSQL+`)
		      )
		ORDER BY priority DESC, created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1
	`).Scan(&taskID, &roleFromMeta, &worktree, &prURL, &prState, &ticketIssue, &liveMerge)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim task: %w", err)
	}
	// MAQ-436: never resolver-spawn an implementor for a task whose
	// deliverable is already an OPEN PR or whose merge is already queued.
	// The task was re-armed (a requeue, a stale-claim reap, a silent-success
	// requeue, a board re-entry) but its branch is already in review/merge —
	// minting a fresh worker only fails on the existing PR or duplicates the
	// round. Route the exact state the artifact implies: a live merge_queue
	// entry is past review, so the task belongs in ready_to_merge for the
	// drainer; otherwise an open PR belongs in review. The observation
	// records why no worker was spawned.
	//
	// Only a task with a usable worktree can be routed to review/ready_to_merge:
	// both paths select on worktree_path, so deduping a worktree-less task would
	// strand it in a state no dispatcher picks up. Leave those to the MAQ-13
	// park below, which runs first by this guard.
	//
	// An OPEN PR only implies `review` for a ticket-mapped (pipeline) task:
	// every review consumer — review dispatch, liveness, the doctor's stalled
	// sweep — is pipeline-scoped. A non-pipeline task can legitimately reach
	// `ready` with pr_url/pr_state='open' (the guest completion channel stamps
	// the PR without a status flip, then a stale-claim reap requeues it), and
	// routing it to `review` would strand it where no pass selects it. Those
	// keep the legacy fresh-spawn path. A live merge_queue entry is not
	// ticket-scoped (the merge drainer selects on ready_to_merge), so it still
	// routes there.
	dedupOpenPR := ticketIssue != "" && taskHasOpenPR(prURL, prState)
	if (worktree != nil && *worktree != "") && (liveMerge || dedupOpenPR) {
		target := "review"
		note := fmt.Sprintf("resolver dedup: task already has an OPEN PR%s — no implementor spawned; routed to review (mark-review) so the dispatch pass follows up on the existing PR", openPRSuffix(prURL))
		if liveMerge {
			target = "ready_to_merge"
			note = fmt.Sprintf("resolver dedup: task already has a LIVE merge_queue entry%s — no implementor spawned; left in ready_to_merge so the merge drainer continues the queued merge", openPRSuffix(prURL))
		}
		if _, err := tx.Exec(ctx, `
			UPDATE tasks
			SET status = $2, done_at = NOW(), claimed_by = NULL, claimed_at = NULL
			WHERE id = $1 AND status = 'ready'
		`, taskID, target); err != nil {
			return false, fmt.Errorf("route dedup task to %s: %w", target, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, kind, content)
			VALUES ($1, 'observation', $2)
		`, taskID, note); err != nil {
			return false, fmt.Errorf("dedup note: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit dedup route: %w", err)
		}
		log.Printf("taskscheduler: ready task %s%s — implementor not spawned; routed to %s", taskID, openPRSuffix(prURL), target)
		return true, nil
	}
	// Structural dead end (MAQ-13): no worktree_path means EnsureAgent can
	// never spawn (it refuses worktree-less tasks by design), so claiming
	// would only start a ready→claimed→ready log loop. Park needs-human
	// inside the claim tx instead — the guarded transition makes it exactly
	// once — and ping the Pipeline topic once. Task-linked note (MAQ-24):
	// a reply to it lands in the operator's context.
	if worktree == nil || *worktree == "" {
		if _, err := tx.Exec(ctx, `UPDATE tasks SET status='pending_approval' WHERE id=$1`, taskID); err != nil {
			return false, fmt.Errorf("park no-worktree: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO task_context (task_id, kind, content) VALUES ($1, 'verdict', $2)`,
			taskID, parkNoWorktreeNote); err != nil {
			return false, fmt.Errorf("park no-worktree note: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("commit park: %w", err)
		}
		log.Printf("taskscheduler: task %s parked needs-human: no worktree_path (implementor can never spawn)", taskID)
		pipeline.NotifyTaskf(ctx, pool, taskID, "🆘 Needs human — %s: no worktree_path — cannot spawn an implementor. Parked needs-human. Provision the worktree, set tasks.worktree_path, flip the task back to 'ready'.",
			pipeline.TaskTitle(ctx, pool, taskID))
		if cfg.ParkFanout != nil {
			cfg.ParkFanout(ctx, taskID, "No worktree_path — cannot spawn an implementor. Provision the worktree, set tasks.worktree_path, flip the task back to 'ready'.")
		}
		return true, nil
	}

	// Release stale agent rows from previous attempts. A 'stopped' or
	// 'archived' row still occupies the uq_agents_task_live slot, so
	// without this EnsureAgent's fresh insert would bounce off the index
	// and the prompt would be enqueued to a pane that no longer exists.
	// Running inside the claim TX keeps release + claim atomic.
	if _, err := tx.Exec(ctx, `
		UPDATE agents SET status = 'dead', last_seen = NOW()
		WHERE task_id = $1 AND status IN ('stopped','archived')
	`, taskID); err != nil {
		return false, fmt.Errorf("release stale agents: %w", err)
	}
	role := "implementor"
	if roleFromMeta != nil && *roleFromMeta != "" {
		role = *roleFromMeta
	}

	// Flip the task state BEFORE committing the claim TX so concurrent
	// schedulers see it as 'claimed' immediately. EnsureAgent runs after
	// the commit — if it fails, the task is reverted to 'ready' below,
	// and ReapStaleClaims covers the crash-in-between case.
	if _, err := tx.Exec(ctx, `
		UPDATE tasks
		SET status = 'claimed', claimed_at = NOW()
		WHERE id = $1
	`, taskID); err != nil {
		return false, fmt.Errorf("flip claimed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit claim: %w", err)
	}

	agentID, err := cfg.EnsureAgent(ctx, role, taskID)
	if err != nil && !errors.Is(err, orchestrator.ErrAgentAlreadyLive) {
		// MAQ-291: the host-capacity gate refused the boot before any VM
		// resource was touched. Capacity is transient by nature (the next
		// round may have reclaimed disk/RAM), so this is the retryable
		// branch: book the attempt on the MAQ-339 backoff ladder instead of
		// parking or letting the task wedge. CapacityError unwraps to
		// sandbox.ErrNoCapacity through the orchestrator/agentspawn wrappers.
		if errors.Is(err, sandbox.ErrNoCapacity) {
			if berr := recordSpawnFailure(ctx, pool, cfg, taskID, err); berr != nil {
				return true, fmt.Errorf("capacity backoff %s: %v (underlying: %v)", taskID, berr, err)
			}
			return true, nil
		}
		// MAQ-299: a genuinely dead runner (ErrRunnerNotReady — two full
		// ready-waits after one retry, no pane process, no session) must NOT
		// take the revert-to-ready path: that loop is exactly what minted
		// -r4/-r5/-r7/-r8 on fake pi deaths. Park needs-human instead; a
		// human (or an operator fixing the runner config) requeues.
		if errors.Is(err, agentspawn.ErrRunnerNotReady) {
			if perr := parkSpawnNotReady(ctx, pool, cfg, taskID, parkRunnerNotReadyNote, err); perr != nil {
				return true, fmt.Errorf("park spawn-not-ready %s: %v (underlying: %v)", taskID, perr, err)
			}
			return true, nil
		}
		// MAQ-294: a task that already burned its leg budget (legs dying on
		// spawn/readiness, no artifact) never gets another mint. Same park as
		// the dead-runner path: unrecoverable without a human decision.
		if errors.Is(err, orchestrator.ErrSpawnChurn) {
			if perr := parkSpawnFailure(ctx, pool, cfg, taskID, parkSpawnChurnNote, err,
				"spawn churn cord tripped — the task burned its dead-leg budget inside the window. Parked needs-human instead of minting another -rN leg. Inspect the spawn/readiness failures, then `maquinista requeue`.",
				"Spawn churn cord tripped — the task burned its dead-leg budget. Parked needs-human; inspect the spawn/readiness failures, then requeue."); perr != nil {
				return true, fmt.Errorf("park spawn-churn %s: %v (underlying: %v)", taskID, perr, err)
			}
			return true, nil
		}
		// MAQ-346: an exhausted mint is immutable. Older builds capped the
		// scan at 99 ids; newer ones resolve max+1 in one query, but any
		// future hard mint failure must still never bounce back to ready —
		// that is the hot ready→claimed→ready loop that starved the queue.
		if isMintExhaustedErr(err) {
			if perr := parkSpawnFailure(ctx, pool, cfg, taskID, parkMintExhaustedNote, err,
				"agent-id mint exhausted — no free implementor id can be minted for this task, so retrying cannot succeed. Parked needs-human instead of hot-looping the ready queue. Inspect the agents history, then `maquinista requeue` once the id space is cleared.",
				"Agent-id mint exhausted — no free implementor id can be minted; parked needs-human instead of requeueing into a hot loop."); perr != nil {
				return true, fmt.Errorf("park mint-exhausted %s: %v (underlying: %v)", taskID, perr, err)
			}
			return true, nil
		}
		// MAQ-294 + MAQ-339: the failure consumes the attempt budget AND books
		// a backoff window. Requeueing without either is what let a dead spawn
		// loop forever: attempt pinned at 0/3 (no card, no exhaustion, no
		// verdict), and the 'ready' revert firing task_events so the scheduler
		// woke on its own write (MAQ-342: ~33.5k attempts / 7 min). After
		// spawnFailureParkThreshold the task parks needs-human instead.
		if berr := recordSpawnFailure(ctx, pool, cfg, taskID, err); berr != nil {
			return true, fmt.Errorf("spawn backoff %s: %v (underlying: %v)", taskID, berr, err)
		}
		return true, nil
	}
	// MAQ-22: the claim announces itself. The exactly-once guard is the
	// guarded claim above (FOR UPDATE SKIP LOCKED + 'ready'→'claimed'
	// flip): one winner per claim, one note. EnsureAgent returns a
	// non-empty id on both outcomes — a freshly minted pane, or the
	// already-live pane (ErrAgentAlreadyLive) that a racing spawn created
	// and this claim then routes a fresh /work-on-task to — so both paths
	// are genuine claims and both announce; the empty check below is
	// defensiveness against a future EnsureAgent change, not the guard.
	if agentID != "" {
		// MAQ-37: the claim names the role, never the minted worker id, and
		// is task-stamped so the issue/PR links + reply-to-task key ride
		// along.
		pipeline.NotifyTaskf(ctx, pool, taskID, "📋 Task claimed — %s: claimed by %s — /work-on-task dispatched.",
			pipeline.TaskTitle(ctx, pool, taskID), pipeline.RoleHuman(role, agentID))
	}

	// Enqueue the implementor's starting prompt + mark task.claimed_by.
	if err := enqueueWorkOnTask(ctx, pool, agentID, taskID); err != nil {
		return true, fmt.Errorf("enqueue inbox: %w", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET claimed_by=$2, spawn_failures=0, spawn_backoff_until=NULL WHERE id=$1`, taskID, "@"+agentID); err != nil {
		return true, fmt.Errorf("set claimed_by: %w", err)
	}
	return true, nil
}

// Spawn-failure backoff (MAQ-339). A spawn that fails before a worker exists
// is retried on a doubling ladder; after spawnFailureParkThreshold consecutive
// failures the task parks needs-human instead of churning. Values are vars so
// tests can compress the ladder without sleeping.
const spawnFailureParkThreshold = 5

var (
	spawnBackoffBase = 30 * time.Second
	spawnBackoffCap  = 15 * time.Minute
)

// recordSpawnFailure books one failed spawn attempt on a claimed task: it
// bumps tasks.spawn_failures, reverts the task to 'ready' behind an
// exponential backoff window (so the claim pass skips it), and — once the
// threshold is reached — parks it needs-human. The revert stays guarded on
// status='claimed' so an operator requeue or a parking elsewhere wins.
func recordSpawnFailure(ctx context.Context, pool *pgxpool.Pool, cfg Config, taskID string, cause error) error {
	var failures int
	err := pool.QueryRow(ctx, `
		UPDATE tasks
		SET spawn_failures       = spawn_failures + 1,
		    attempt              = attempt + 1,
		    spawn_backoff_until  = NOW() + LEAST($2::interval * POWER(2, spawn_failures), $3::interval),
		    status               = 'ready',
		    claimed_by           = NULL,
		    claimed_at           = NULL,
		    owner_agent_id       = NULL
		WHERE id = $1 AND status = 'claimed'
		RETURNING spawn_failures
	`, taskID, spawnBackoffBase, spawnBackoffCap).Scan(&failures)
	if errors.Is(err, pgx.ErrNoRows) {
		// Raced (requeued/parked by an operator) — nothing to book.
		return nil
	}
	if err != nil {
		return err
	}
	if failures < spawnFailureParkThreshold {
		log.Printf("taskscheduler: spawn of %s failed (%v); attempt %d/%d — backing off before the next claim",
			taskID, cause, failures, spawnFailureParkThreshold)
		return nil
	}
	return parkSpawnFailed(ctx, pool, cfg, taskID, failures, cause)
}

// parkSpawnFailed parks a task needs-human after spawnFailureParkThreshold
// consecutive spawn failures. Mirrors parkSpawnNotReady: guarded
// ready→pending_approval flip, verdict note, Pipeline ping, park fanout.
// Clearing the backoff keeps the operator's requeue immediately claimable.
func parkSpawnFailed(ctx context.Context, pool *pgxpool.Pool, cfg Config, taskID string, failures int, cause error) error {
	tag, err := pool.Exec(ctx, `
		UPDATE tasks SET status='pending_approval', spawn_backoff_until=NULL
		WHERE id=$1 AND status='ready'
	`, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Raced — the note would be an orphan.
		return nil
	}
	note := fmt.Sprintf("%d consecutive spawn failures (%v) — parked needs-human instead of re-claiming the task in a loop (MAQ-339). Fix the cause (agents id space, worktree, runner/model), then `maquinista requeue`.",
		failures, cause)
	if _, err := pool.Exec(ctx, `INSERT INTO task_context (task_id, kind, content) VALUES ($1, 'verdict', $2)`,
		taskID, note); err != nil {
		return err
	}
	log.Printf("taskscheduler: task %s parked needs-human after %d spawn failures: %v", taskID, failures, cause)
	pipeline.NotifyTaskf(ctx, pool, taskID, "🆘 Spawn failed — %s: failed %d times in a row (%v). Parked needs-human instead of looping. Fix the cause, then `maquinista requeue`.",
		pipeline.TaskTitle(ctx, pool, taskID), failures, cause)
	if cfg.ParkFanout != nil {
		cfg.ParkFanout(ctx, taskID, fmt.Sprintf("Spawn failed %d times in a row (%v). Parked needs-human; fix the cause, then requeue.", failures, cause))
	}
	return nil
}

// parkSpawnNotReady parks a claimed task needs-human after its implementor
// spawn died genuinely (MAQ-299): two full ready-waits, no pane process, no
// session store growth. The user requeues via `maquinista requeue` once the
// runner env is fixed.
func parkSpawnNotReady(ctx context.Context, pool *pgxpool.Pool, cfg Config, taskID, note string, cause error) error {
	return parkSpawnFailure(ctx, pool, cfg, taskID, note, cause,
		"implementor spawn failed — the runner never became ready (pane died twice, smart readiness MAQ-299). Parked needs-human instead of requeueing into the -rN churn. Check the runner env/model for this worktree, then `maquinista requeue`.",
		"Implementor spawn failed — runner never became ready after one retry. Parked needs-human; fix the runner env, then requeue.")
}

// parkSpawnFailure is the shared spawn-park form: guarded
// claimed→pending_approval flip, verdict note, Pipeline ping, park fanout.
// RowsAffected()==0 means the task raced to another status, so the note is
// skipped rather than left as an orphan. Returning (true, nil) from
// DispatchOne after a successful park lets the next tick pick a different
// ready task instead of re-claiming this one (no queue starvation).
func parkSpawnFailure(ctx context.Context, pool *pgxpool.Pool, cfg Config, taskID, note string, cause error, notifyText, fanoutSummary string) error {
	tag, err := pool.Exec(ctx, `UPDATE tasks SET status='pending_approval' WHERE id=$1 AND status='claimed'`, taskID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Raced (requeued/parked elsewhere) — the note would be an orphan.
		return nil
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_context (task_id, kind, content) VALUES ($1, 'verdict', $2)`,
		taskID, note); err != nil {
		return err
	}
	log.Printf("taskscheduler: task %s parked needs-human: %v", taskID, cause)
	pipeline.NotifyTaskf(ctx, pool, taskID, "🆘 Needs human — %s: %s", pipeline.TaskTitle(ctx, pool, taskID), notifyText)
	if cfg.ParkFanout != nil {
		cfg.ParkFanout(ctx, taskID, fanoutSummary)
	}
	return nil
}

// HealMissingInbox is the heal path from the 1.4-style "crash mid-dispatch"
// case: the task was already 'claimed' and the agent row exists, but no
// inbox row is present. A follow-up tick enqueues the missing message so
// nothing gets stuck.
func HealMissingInbox(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	rows, err := pool.Query(ctx, `
		SELECT t.id, a.id AS agent_id
		FROM tasks t
		JOIN agents a ON a.task_id = t.id AND a.status <> 'dead'
		WHERE t.status = 'claimed'
		  AND NOT EXISTS (
		        SELECT 1 FROM agent_inbox i
		        WHERE i.agent_id = a.id
		          AND i.origin_channel = 'task'
		          AND i.external_msg_id = 'task:' || t.id
		      )
	`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	healed := 0
	type pair struct{ taskID, agentID string }
	var pending []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.taskID, &p.agentID); err != nil {
			return healed, err
		}
		pending = append(pending, p)
	}
	for _, p := range pending {
		if err := enqueueWorkOnTask(ctx, pool, p.agentID, p.taskID); err != nil {
			return healed, err
		}
		healed++
	}
	return healed, nil
}

func enqueueWorkOnTask(ctx context.Context, pool *pgxpool.Pool, agentID, taskID string) error {
	prompt := fmt.Sprintf("/work-on-task %s", taskID)
	// envelope — the host resolution path is the operator's pi skill + a
	// maquinista CLI + DATABASE_URL, none of which exist inside a sandbox
	// VM (credential wall). Live-found on the box proof: the guest read the
	// repo's AGENTS.md for context and improvised a task. The brief rides
	// the prompt instead — title + body, verbatim, plus the guest-specific
	// completion env (the task id for the done verb). Host agents keep the
	// thin envelope and their skill flow.
	var runner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(runner_type, '') FROM agents WHERE id = $1`, agentID).Scan(&runner); err == nil && runner == "vm" {
		var title, body *string
		if err := pool.QueryRow(ctx,
			`SELECT title, body FROM tasks WHERE id = $1`, taskID).Scan(&title, &body); err == nil {
			b := new(strings.Builder)
			titleStr := ""
			if title != nil {
				titleStr = *title
			}
			fmt.Fprintf(b, "Work on task %s: %s.\n\n", taskID, titleStr)
			if body != nil && *body != "" {
				b.WriteString(*body)
				b.WriteString("\n\n")
			}
			fmt.Fprintf(b, "(You are the task's implementor running inside a sandbox VM: $MAQUINISTA_TASK_ID carries this task id for the completion verbs, $MAQUINISTA_GIT_REMOTE/$MAQUINISTA_GIT_BRANCH the push seam.)\n\n")
			b.WriteString(proofcontract.ContractText)
			prompt = b.String()
		}
	}
	content, _ := json.Marshal(map[string]any{
		"type":    "task",
		"task_id": taskID,
		"prompt":  prompt,
	})
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Upsert, not enqueue: the (origin_channel, external_msg_id) key is
	// stable per task, so a previous attempt's processed row would make a
	// plain insert collapse to a no-op (ON CONFLICT DO NOTHING) and the new
	// agent would never receive its prompt. Repoint + reset for redelivery.
	if _, err := mailbox.UpsertInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:       agentID,
		FromKind:      "system",
		FromID:        "task-scheduler",
		OriginChannel: "task",
		ExternalMsgID: "task:" + taskID,
		Content:       content,
	}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
