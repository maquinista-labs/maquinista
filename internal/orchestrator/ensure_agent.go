package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// AgentSpawner is the narrow interface EnsureAgent uses to materialize a
// live pty. Tests inject a no-op spawner so the function is exercisable
// without tmux. Production code injects orchestratorSpawner, which calls
// agent.Spawn / agent.SpawnWithWorktree + starts a sidecar goroutine.
type AgentSpawner interface {
	Spawn(ctx context.Context, agentID, workingDir, role string) error
}

// AgentSpawnerFunc adapts a function to AgentSpawner.
type AgentSpawnerFunc func(ctx context.Context, agentID, workingDir, role string) error

// Spawn implements AgentSpawner.
func (f AgentSpawnerFunc) Spawn(ctx context.Context, agentID, workingDir, role string) error {
	return f(ctx, agentID, workingDir, role)
}

// EnsureAgentParams bundles the inputs to EnsureAgent.
type EnsureAgentParams struct {
	Pool    *pgxpool.Pool
	Spawner AgentSpawner
	Role    string
	TaskID  string
	// ObserverChannel / UserID / ThreadID / ChatID identify the topic that
	// triggered this task so it gets an observer binding on the new agent.
	// Any may be zero — the binding is skipped when ThreadID == "".
	ObserverUserID   string
	ObserverThreadID string
	ObserverChatID   *int64
}

// EnsureAgent implements §D.3. Returns the minted agent ID on success.
//
// Behavior:
//  1. Reads tasks.worktree_path; error if missing (don't leak a half-spawned pane).
//  2. Mints @impl-<task_id>, bumping the alias suffix (-r2, -r3, …) on collision.
//  3. Inserts the agents row with (task_id, role, status='working', stop_requested=FALSE).
//     The uq_agents_task_live partial index enforces at most one live agent per task.
//  4. Calls Spawner.Spawn for the pty + sidecar; rolls back on spawner failure.
//  5. Writes an observer topic_agent_bindings row so the originating topic sees the agent.
func EnsureAgent(ctx context.Context, p EnsureAgentParams) (string, error) {
	if p.Role == "" {
		return "", errors.New("ensure_agent: role required")
	}
	if p.TaskID == "" {
		return "", errors.New("ensure_agent: task_id required")
	}

	// Look up the task + worktree path.
	var worktree *string
	err := p.Pool.QueryRow(ctx, `SELECT worktree_path FROM tasks WHERE id = $1`, p.TaskID).Scan(&worktree)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("ensure_agent: task %q not found", p.TaskID)
	}
	if err != nil {
		return "", fmt.Errorf("ensure_agent: read task: %w", err)
	}
	if worktree == nil || *worktree == "" {
		return "", fmt.Errorf("ensure_agent: task %q has no worktree_path", p.TaskID)
	}
	// Fail loudly if the worktree directory doesn't exist — matches the
	// task's "don't leak a half-spawned pane" requirement.
	if _, statErr := os.Stat(*worktree); statErr != nil {
		return "", fmt.Errorf("ensure_agent: worktree %q unusable: %w", *worktree, statErr)
	}

	// Churn cord: refuse to mint when this task already burned its leg budget.
	// A spawn/readiness failure leaves a dead agents row and no artifact; the
	// scheduler used to requeue and mint -r(N+1) every tick, forever.
	if dead, err := countRecentDeadLegs(ctx, p.Pool, p.TaskID, p.Role); err != nil {
		return "", fmt.Errorf("ensure_agent: count churn legs: %w", err)
	} else if dead >= spawnChurnMaxLegs {
		return "", fmt.Errorf("%w: %d dead %s legs for task %s inside %s",
			ErrSpawnChurn, dead, p.Role, p.TaskID, spawnChurnWindow)
	}

	// Mint a unique agent id. Retries use -r2, -r3 etc.
	agentID, err := mintAgentID(ctx, p.Pool, p.Role, p.TaskID)
	if err != nil {
		return "", err
	}

	// Insert agents row. The uq_agents_task_live index (migration 011)
	// guarantees no sibling 'working' row for the same task exists.
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("ensure_agent: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx, `
		INSERT INTO agents
			(id, tmux_session, tmux_window, task_id, status, stop_requested, role, started_at, last_seen)
		VALUES ($1, 'maquinista', $1, $2, 'working', FALSE, $3, NOW(), NOW())
	`, agentID, p.TaskID, p.Role)
	if err != nil {
		// Concurrent caller won the unique-live slot — surface cleanly so
		// the caller can fetch + reuse the already-live agent.
		if strings.Contains(err.Error(), "uq_agents_task_live") {
			existing, lookupErr := lookupLiveAgent(ctx, p.Pool, p.TaskID)
			if lookupErr == nil && existing != "" {
				return existing, errAgentAlreadyLive
			}
		}
		return "", fmt.Errorf("ensure_agent: insert agents: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("ensure_agent: commit agents: %w", err)
	}

	// Spawn the pty + sidecar.
	if err := p.Spawner.Spawn(ctx, agentID, *worktree, p.Role); err != nil {
		// Mark the agents row dead so the unique-live index doesn't block retries.
		_ = db.UpdateAgentStatus(p.Pool, agentID, "dead")
		return "", fmt.Errorf("ensure_agent: spawner: %w", err)
	}

	// Observer binding for the originating topic.
	if p.ObserverThreadID != "" {
		var topicNum int64
		fmt.Sscanf(p.ObserverThreadID, "%d", &topicNum)
		_, err := p.Pool.Exec(ctx, `
			INSERT INTO topic_agent_bindings
				(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
			VALUES ($1, $2, 'observer', $3, $4, $5)
			ON CONFLICT DO NOTHING
		`, topicNum, agentID, p.ObserverUserID, p.ObserverThreadID, p.ObserverChatID)
		if err != nil {
			// Non-fatal: the agent is live; log but return success.
			return agentID, fmt.Errorf("observer binding: %w", err)
		}
	}

	return agentID, nil
}

// ErrAgentAlreadyLive is returned when a concurrent caller won the
// unique-live slot. EnsureAgent returns the already-live agent id plus
// this sentinel so the caller can choose to reuse it.
var ErrAgentAlreadyLive = errAgentAlreadyLive

var errAgentAlreadyLive = errors.New("ensure_agent: another agent is already live for this task")

// ErrSpawnChurn reports that this task has burned its leg budget: too many
// agents rows for it died inside spawnChurnWindow. Callers park the task for
// a human instead of requeueing, which is what turned a failing spawn into an
// unbounded -rN loop (MAQ-294 recycled r2..r13 in 12 minutes; MAQ-342 reached
// 99 legs). The mint ceiling removal (PR #139) stopped the log storm but left
// the churn unbounded, so the cord lives here, in front of the mint.
var ErrSpawnChurn = errors.New("ensure_agent: spawn churn")

const (
	// spawnChurnWindow is how far back dead legs are counted.
	spawnChurnWindow = 10 * time.Minute
	// spawnChurnMaxLegs is the number of dead legs a single task+role may
	// leave in that window before EnsureAgent refuses to mint another one.
	spawnChurnMaxLegs = 5
)

func lookupLiveAgent(ctx context.Context, pool *pgxpool.Pool, taskID string) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `
		SELECT id FROM agents
		WHERE task_id=$1 AND status!='dead'
		ORDER BY started_at DESC
		LIMIT 1
	`, taskID).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, nil
}

// countRecentDeadLegs counts this task+role's legs that died inside
// spawnChurnWindow. Live and stopped rows do not count: the cord is about
// legs that never produced work, not about normal rotations.
func countRecentDeadLegs(ctx context.Context, pool *pgxpool.Pool, taskID, role string) (int, error) {
	var n int
	err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agents
		WHERE task_id = $1 AND role = $2 AND status = 'dead'
		  AND started_at > NOW() - make_interval(secs => $3)
	`, taskID, role, spawnChurnWindow.Seconds()).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// mintAgentID picks the first @<alias>-<task_id>[-rN] variant not already
// present in the agents table. Uses a role-derived prefix ("impl" for
// implementor, otherwise the role itself truncated to 8 chars).
//
// The suffix is resolved in a single query: agents rows are historical
// evidence and are never deleted, so a task that burned legs in a retry loop
// can easily own base + r2..r99. A fixed ceiling turns that history into a
// permanent dispatch wedge (MAQ-344: MAQ-342's 99 dead rows made every
// EnsureAgent fail with "exhausted retries" and hot-loop the scheduler).
// Treating the base as suffix 1 and -rN rows as suffix N, `max+1` is the next
// free id without scanning or capping. When the base is still free it wins
// (first free id), even if higher -rN rows survived an earlier episode.
func mintAgentID(ctx context.Context, pool *pgxpool.Pool, role, taskID string) (string, error) {
	prefix := "impl"
	if role != "implementor" {
		prefix = role
		if len(prefix) > 8 {
			prefix = prefix[:8]
		}
	}
	base := fmt.Sprintf("%s-%s", prefix, taskID)

	var maxSuffix int
	var baseExists bool
	if err := pool.QueryRow(ctx, `
		SELECT
		    COALESCE(MAX(CASE
		        WHEN id = $1 THEN 1
		        WHEN id ~ '-r[0-9]+$' THEN regexp_replace(id, '^.*-r', '')::int
		    END), 0),
		    COUNT(*) FILTER (WHERE id = $1) > 0
		FROM agents
		WHERE id = $1 OR id LIKE $2
	`, base, base+"-r%").Scan(&maxSuffix, &baseExists); err != nil {
		return "", err
	}
	if !baseExists {
		return base, nil
	}
	return fmt.Sprintf("%s-r%d", base, maxSuffix+1), nil
}
