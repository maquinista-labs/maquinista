package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/agent"
	"github.com/maquinista-labs/maquinista/internal/agentspawn"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
	"github.com/maquinista-labs/maquinista/internal/memory"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/state"
	"github.com/maquinista-labs/maquinista/internal/transcriptcapture"
)

// respawnBreakerLimit is the number of consecutive failed reconcile respawns
// after which the row is parked dead instead of being retried every 5s
// (MAQ-463). Success resets the counter; an explicit resume clears it too.
const respawnBreakerLimit = 5

// reconcileAgentPanes walks every persistent agent (role='user',
// task_id IS NULL, status live) and ensures each has a running tmux
// window. After a `./maquinista stop` / `start` cycle the tmux session
// itself is gone; this function brings the panes back.
//
// When agents.session_id is set (populated by the Claude SessionStart
// hook or the OpenCode source's discovery pass), the runner is
// launched with its native "resume this session" flag so the
// conversation history survives the restart. Fresh rows with empty
// session_id get the normal soul-injected boot.
//
// Runs in the foreground — the caller waits for all known agents to
// come up before the bot starts accepting messages. Each respawn
// blocks up to 15s waiting for the TUI to be ready; errors are logged
// and the next agent proceeds.
func reconcileAgentPanes(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, botState *state.State, defaultCWD string, prov sandbox.Provider) (int, error) {
	if pool == nil {
		return 0, nil
	}
	// MAQ-448: migration 064 seeds the coordinator with an empty workspace
	// root. Fill it before policy checks or respawns see the fail-closed row.
	if err := ensureCoordinatorWorkspace(ctx, pool, defaultCWD); err != nil {
		log.Printf("reconcile: coordinator workspace seed: %v (continuing)", err)
	}
	// Respawn persistent user agents whose pane is absent. stop_requested
	// filters out agents the operator explicitly `agent kill`-ed — those
	// stay parked. `stopped` is deliberately NOT selected (MAQ-463): it is
	// user intent, not a crash to heal. Rows reconcile owns are either live
	// states or the explicit `provisioning` state used by dashboard spawn,
	// `agent add`, and the daemon-restart park (agent.KillAll). status
	// 'archived'/'dead' are permanent terminal states — skipped.
	rows, err := pool.Query(ctx, `
		SELECT id, COALESCE(cwd,''), COALESCE(instance_ref,''), COALESCE(runner_type,''),
		       COALESCE(session_id,''),
		       COALESCE(workspace_scope,'shared'),
		       COALESCE(workspace_repo_root,'')
		FROM agents
		WHERE role = 'user'
		  AND task_id IS NULL
		  AND stop_requested = FALSE
		  AND (
		        status IN ('running','idle','working','provisioning')
		        -- 'spawning' rows whose last_seen is stale mean the spawn process
		        -- died mid-flight; treat them like 'provisioning' so reconcile
		        -- can recover. Fresh 'spawning' rows (last_seen < 60s ago) are
		        -- skipped — another goroutine is actively creating the window.
		        OR (status = 'spawning' AND last_seen < NOW() - INTERVAL '60 seconds')
		      )
		ORDER BY started_at ASC
	`)
	if err != nil {
		return 0, fmt.Errorf("list live agents: %w", err)
	}
	defer rows.Close()

	type agentRow struct {
		ID, CWD, InstanceRef, RunnerType, SessionID, WorkspaceScope, RepoRoot string
	}
	var agents []agentRow
	for rows.Next() {
		var a agentRow
		if err := rows.Scan(&a.ID, &a.CWD, &a.InstanceRef, &a.RunnerType, &a.SessionID, &a.WorkspaceScope, &a.RepoRoot); err != nil {
			return 0, err
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// Resume-guard: two live pi agents must never resume the same
	// transcript — pi sessions are single-writer, and a shared file makes
	// the monitor relay one reply to every topic holding it. Duplicate
	// session_ids (corrupted bindings) all boot fresh instead: each pane
	// creates its own transcript and the monitor's binding pass re-pairs
	// them deterministically afterwards.
	sessionClaims := map[string]int{}
	for _, a := range agents {
		if a.RunnerType == "pi" && a.SessionID != "" {
			sessionClaims[a.SessionID]++
		}
	}
	dupSessions := map[string]bool{}
	for id, n := range sessionClaims {
		if n > 1 {
			dupSessions[id] = true
		}
	}

	// MAQ-290: hibernated sessions have no live FC process by design. The
	// reconcile probe below would see "dead" and respawn them fresh,
	// destroying the snapshot + disk and undoing the RAM saving on every
	// 5 s tick. Keep them parked; the sidecar's first inbox drive resumes
	// them on demand, and the botState mapping below keeps the VM
	// transcript source covering the handle after a daemon restart.
	hibernated := map[string]bool{}
	if h, ok := prov.(sandbox.Hibernator); ok {
		if ids, herr := h.Hibernated(); herr != nil {
			log.Printf("reconcile: list hibernated VMs: %v", herr)
		} else {
			for _, id := range ids {
				hibernated[id] = true
			}
		}
	}

	respawned := 0
	for _, a := range agents {
		// Resolve the canonical instance_ref once: the backend discriminator
		// says which liveness probe to use. Legacy bare handles (a row written
		// by an old branch before the migration backfill) keep the historical
		// shape inference, but no path reads tmux_window as a provider handle.
		backend, instanceID, ok := sandbox.SplitInstanceRef(a.InstanceRef)
		if !ok && a.InstanceRef != "" {
			if sandbox.IsTmuxHandle(a.InstanceRef) {
				backend, instanceID, ok = "tmux", a.InstanceRef, true
			} else {
				backend, instanceID, ok = "firecracker", a.InstanceRef, true
			}
		}
		if hibernated[a.ID] {
			// Restore only the monitor's handle→runner mapping; do NOT spawn
			// or resume. adoptLiveAgent's status promotion is a no-op for a
			// running row, so this purely re-wires the vm source.
			if ok && instanceID != "" {
				adoptLiveAgent(ctx, cfg, pool, botState, prov, a.ID, instanceID)
			}
			continue
		}
		// Already live? The DB-tracked instance_ref may be stale after a
		// daemon restart — the tmux session was torn down, so the id we
		// remembered won't resolve. tmuxWindowExists guards against that.
		//
		// VM-backed agents (firecracker) have NO tmux pane by design. Ask the
		// provider instead: Attach answers liveness from the registry or the
		// run-dir VM socket (and re-adopts instances that survived a daemon
		// restart). The ref's backend decides; the fleet backend stays a
		// spawn-time default for mixed fleets (MAQ-288).
		live := ok && backend == "tmux" && instanceID != "" && tmuxWindowExists(cfg.TmuxSessionName, instanceID)
		if !live && ok && backend != "tmux" && instanceID != "" && prov.Backend() == "firecracker" {
			if inst, aerr := prov.Attach(cfg.TmuxSessionName, instanceID); aerr == nil && inst != nil && inst.Alive() {
				adoptLiveAgent(ctx, cfg, pool, botState, prov, a.ID, instanceID)
				continue
			}
		}
		if live {
			adoptLiveAgent(ctx, cfg, pool, botState, prov, a.ID, instanceID)
			continue
		}
		if dupSessions[a.SessionID] {
			log.Printf("reconcile: %s drops duplicate pi session %s (booting fresh)", a.ID, a.SessionID)
			a.SessionID = ""
			if _, err := pool.Exec(ctx, `UPDATE agents SET session_id='' WHERE id=$1`, a.ID); err != nil {
				log.Printf("reconcile: clear duplicate session_id for %s: %v", a.ID, err)
			}
		}
		if err := respawnAgent(ctx, cfg, pool, botState, defaultCWD, a.ID, a.CWD, a.RunnerType, a.SessionID, a.WorkspaceScope, a.RepoRoot, prov); err != nil {
			log.Printf("reconcile: respawn %s: %v", a.ID, err)
			recordRespawnFailure(ctx, pool, a.ID, err)
			continue
		}
		respawned++
	}
	return respawned, nil
}

// adoptLiveAgent completes adoption of a live pane for a parked row: the
// status promotion (see promoteAdoptedAgent) plus the window-runner wiring
// the monitor needs. Firecracker sessions are discovered by the vm
// transcript source, which owns windows mapped to the "vm" runner — mapping
// them to the agent's runner type (the tmux convention) would make every
// source skip the session and no transcript would ever reach the outbox.
func adoptLiveAgent(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, botState *state.State, prov sandbox.Provider, agentID, windowID string) {
	promoteAdoptedAgent(ctx, pool, agentID)
	if botState == nil {
		return
	}
	runnerName := cfg.DefaultRunner
	if prov.Backend() == "firecracker" && !sandbox.IsTmuxHandle(windowID) {
		// MAQ-288: shape-guarded, not backend-guarded — a tmux-native
		// pane adopted under a firecracker global backend must keep the
		// agent's runner mapping, or every tmux transcript source skips
		// the window and replies are never observed.
		runnerName = "vm"
	}
	botState.SetWindowRunner(windowID, runnerName)
	_ = botState.Save(filepath.Join(cfg.MaquinistaDir, "state.json"))
}

// promoteAdoptedAgent marks a provisioning/spawning agent live again once its
// pane is proven up. The reconcile query never selects `stopped` rows
// (MAQ-463: stop is user intent), so neither does this promotion — leave a
// stopped row stopped even if some other path proved a substrate instance
// alive; explicit resume owns that transition. The attach-alive path used to
// leave an eligible row parked — the sidecar manager only boots sidecars for
// running/idle/working agents, so the adopted instance served nobody until a
// human flipped the status (observed 04/12 with the firecracker E2E stack: VM
// alive, agent unreachable). Mirrors the respawn path's status write,
// restricted to rows that are actually parked so already-running agents keep
// their catch-up epoch untouched.
func promoteAdoptedAgent(ctx context.Context, pool *pgxpool.Pool, agentID string) {
	upCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ct, err := pool.Exec(upCtx, `
		UPDATE agents
		SET status = 'running', last_seen = NOW(), started_at = NOW(),
		    respawn_failures = 0, respawn_failed_at = NULL
		WHERE id = $1 AND status IN ('provisioning','spawning')
	`, agentID)
	if err != nil {
		log.Printf("reconcile: promote adopted agent %s: %v", agentID, err)
	} else if ct.RowsAffected() > 0 {
		log.Printf("reconcile: %s pane proven live (adopted); status -> running", agentID)
	}
}

// respawnAgent recreates a tmux window for a known agent row. Reuses
// the agents row's cwd / runner_type / session_id when set, falling
// back to the daemon default for missing values.
//
// When workspaceScope is "agent" or "task" and workspaceRepoRoot is
// populated, the tmux window opens in the resolved worktree dir and
// the worktree is created on demand if missing (restart path).
func respawnAgent(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, botState *state.State, defaultCWD, agentID, cwd, runnerType, sessionID, workspaceScope, workspaceRepoRoot string, prov sandbox.Provider) error {
	if cwd == "" {
		cwd = defaultCWD
	}
	if cwd == "" {
		return errors.New("no cwd and no defaultCWD")
	}

	// Resolve the workspace layout. For scope=shared this is a no-op;
	// for scope=agent we create (or reuse) a worktree under the
	// project's repo root. scope=task agents don't go through this
	// reconcile path — they're orchestrator-owned — but we handle the
	// case defensively.
	scope := agent.WorkspaceScope(workspaceScope)
	if scope == "" {
		scope = agent.ScopeShared
	}
	if scope != agent.ScopeShared {
		repoRoot := workspaceRepoRoot
		if repoRoot == "" {
			// Legacy rows without workspace_repo_root: derive from cwd
			// best-effort. Log once so the operator sees the deprecation.
			if root, rerr := git.RepoRoot(cwd); rerr == nil {
				repoRoot = root
				log.Printf("reconcile: %s has scope=%s but no workspace_repo_root; inferred %s from cwd", agentID, scope, repoRoot)
			} else {
				return fmt.Errorf("scope=%s requires workspace_repo_root (row has cwd=%s, not a git repo: %v)", scope, cwd, rerr)
			}
		}
		layout, err := agent.ResolveLayout(scope, repoRoot, agentID, "")
		if err != nil {
			return fmt.Errorf("resolving workspace layout: %w", err)
		}
		// Create the worktree on first start. If the directory already
		// exists and is a worktree, reuse it — preserves in-flight work
		// across daemon restarts.
		if layout.WorktreeDir != "" {
			if _, statErr := os.Stat(layout.WorktreeDir); os.IsNotExist(statErr) {
				if werr := git.WorktreeAdd(layout.RepoRoot, layout.WorktreeDir, layout.Branch); werr != nil {
					return fmt.Errorf("creating worktree %s: %w", layout.WorktreeDir, werr)
				}
				log.Printf("reconcile: %s created worktree %s on branch %s", agentID, layout.WorktreeDir, layout.Branch)
			} else if statErr != nil {
				return fmt.Errorf("stat worktree %s: %w", layout.WorktreeDir, statErr)
			}
		}
		cwd = layout.WindowCWD()
	}

	// Temporarily override the daemon's default runner so
	// resolveRunnerCommand / EnvOverrides / SpawnFunc all pick this
	// agent's runner. Restored when we're done.
	//
	// "vm" is NOT a guest runner profile: it's the monitor's window-runner
	// marker (firecracker windows are owned by the vm transcript source,
	// see adoptLiveAgent). Some agents rows carry runner_type='vm' from
	// the P4 e2e spawn path; feeding it to env["RUNNER_TYPE"] made the
	// firecracker spawn fail forever with `unknown runner "vm"` and the
	// VM never booted on a cold restart (P4-8 drive, 05/12). The guest
	// still runs the daemon's default runner in that case.
	savedRunner := cfg.DefaultRunner
	if runnerType != "" && runnerType != "vm" {
		cfg.DefaultRunner = runnerType
	}
	defer func() { cfg.DefaultRunner = savedRunner }()

	// Ensure the tmux session exists, then open the window with the
	// resume-aware command line.
	//
	// P1 seam (plans/draft/sandbox-deployment.md rev 2): the session and
	// window now go through sandbox.Provider. P4: the provider is built
	// once by the daemon (cmd_start.sandboxProvider) and threaded here so
	// VM-backed agents respawn into real Firecracker instances instead of
	// silently falling back to tmux.
	if err := prov.EnsureSession(cfg.TmuxSessionName); err != nil {
		return fmt.Errorf("ensure sandbox session: %w", err)
	}

	// hasSoul controls --system-prompt injection; we hit the soul table
	// to know whether the agent has identity. On resume (sessionID set),
	// resolveRunnerCommand skips --system-prompt anyway, so this only
	// matters for fresh-boot fallback when sessionID is empty.
	hasSoul := false
	var one int
	if err := pool.QueryRow(ctx, `SELECT 1 FROM agent_souls WHERE agent_id=$1`, agentID).Scan(&one); err == nil {
		hasSoul = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("reconcile: soul check for %s: %v (continuing)", agentID, err)
	}

	runnerCmd, env := agentspawn.ResolveRunnerCmd(cfg, agentID, cwd, hasSoul, sessionID, prov.Backend())
	if prov.Backend() == "firecracker" {
		// P4 orchestrator-driven VMs: the guest runs the static runner
		// profile (internal/sandbox/runner) resolved from env["RUNNER_TYPE"]
		// inside the rootfs — host-shaped command lines (soul render
		// subshells, host paths, --resume flags) are meaningless inside the
		// microVM. cmd="" also makes Spawn start the transcript mirror that
		// VMSource tails into agent_outbox. NB: the agent row's cwd must be
		// a guest path (e.g. /work) when the backend is firecracker.
		runnerCmd = ""
		// Pre-boot stage-in on respawn (MAQ-301): the fresh disk copy lost
		// the dead VM's /work, so a guest-capable pipeline role respawns
		// WITH a fresh stage snapshot of its task worktree — same artifacts,
		// same loud failure (a respawned reviewer facing an empty /work
		// would fabricate a verdict). Rows without a task binding (tier-3
		// topics, jobs) keep the bare guest boot: nothing to stage.
		role, wt, err := taskWorktreeFor(ctx, pool, agentID)
		if err != nil {
			return fmt.Errorf("resolve stage source for %s: %w", agentID, err)
		}
		if role != "" && agentspawn.GuestCapableRoles[role] {
			stager, ok := prov.(sandbox.Stager)
			if !ok {
				return fmt.Errorf("reconcile: backend %q lacks sandbox.Stager — cannot stage the task worktree for guest-capable %s (respawn fails loud, ADR-0021)", prov.Backend(), agentID)
			}
			if wt == "" {
				return fmt.Errorf("reconcile: guest-capable %s (role %s) has no task worktree to stage — refusing an empty-/work respawn", agentID, role)
			}
			// MAQ-304: mirror the fresh-spawn flow exactly — write-back roles
			// arm the git relay FIRST (fatal: a respawned implementor without
			// the seam is a half-capable VM) and stage with the role so the
			// artifact family matches (RO replay bundle vs RW real-SHA pack).
			remote := ""
			if agentspawn.GuestWritebackRoles(role) {
				r, _, aerr := agentspawn.ArmGitRelay(ctx, pool, agentID, wt)
				if aerr != nil {
					return fmt.Errorf("reconcile: write-back %s (role %s) requires the git relay armed: %w", agentID, role, aerr)
				}
				remote = r
			}
			var taskID string
			_ = pool.QueryRow(ctx, `SELECT COALESCE(task_id,'') FROM agents WHERE id=$1`, agentID).Scan(&taskID)
			manifest := agentspawn.GuestEnvironmentManifest(ctx, pool, cfg.SandboxAssetsDir, agentID, taskID, role)
			if err := agentspawn.StageWorktreeIntoWithManifest(stager, agentID, wt, role, remote, manifest); err != nil {
				return err
			}
		}
		// MAQ-501/MAQ-492: a respawn bypasses spawnFreshVM, so re-seed the
		// full guest egress profile here too — universal pi.dev plus the
		// role-specific extras (merger api.github.com, Go module proxy for
		// implementor/fixer/merger) and the baked model rule. Existing
		// agents spawned before this deploy get them on their first respawn;
		// ON CONFLICT DO NOTHING preserves rows already present.
		if err := agentspawn.SeedGuestEgressProfile(ctx, pool, agentID, role, ""); err != nil {
			return fmt.Errorf("reconcile: %s egress profile seed: %w", agentID, err)
		}
	}
	inst, err := agentspawn.SpawnSized(ctx, pool, prov, cfg.TmuxSessionName, agentID, cwd, runnerCmd, env)
	if err != nil {
		return fmt.Errorf("sandbox spawn %s: %w", agentID, err)
	}
	windowID := inst.ID()
	label := "fresh"
	if sessionID != "" {
		label = "resume=" + sessionID
	}
	log.Printf("reconcile: respawned %s at %s:%s (backend=%s, cwd=%s, runner=%q, %s)",
		agentID, cfg.TmuxSessionName, windowID, prov.Backend(), cwd, runnerCmd, label)

	// Wait for the runner TUI so the inbox consumer's first send-keys
	// lands on a live prompt. Same timeout we use in tier-3 spawn.
	// VM agents skip this: readiness is only observable at PTY I/O time
	// (ADR-0010) and the VM boots asynchronously — a gone instance
	// surfaces on the first drive and fails the inbox row with retry.
	if prov.Backend() == "firecracker" {
		log.Printf("reconcile: %s booting in VM (readiness checked at first drive)", agentID)
	} else if err := agentspawn.WaitForReady(cfg.TmuxSessionName, windowID, runnerType, cwd, 15*time.Second); err != nil {
		log.Printf("reconcile: %s not ready within timeout: %v", agentID, err)
		// If the pane is already gone and we were resuming a session, the
		// session ID is stale. Kill the dead window, clear session_id and
		// retry once with a fresh start so the agent comes up without
		// blocking the whole reconcile loop.
		if sessionID != "" && !tmuxWindowExists(cfg.TmuxSessionName, windowID) {
			log.Printf("reconcile: %s resume failed (stale session %s), retrying fresh", agentID, sessionID)
			inst.Kill()
			clearCtx, clearCancel := context.WithTimeout(ctx, 3*time.Second)
			_, _ = pool.Exec(clearCtx, `UPDATE agents SET session_id = '' WHERE id = $1`, agentID)
			clearCancel()
			return respawnAgent(ctx, cfg, pool, botState, defaultCWD, agentID, cwd, runnerType, "", workspaceScope, workspaceRepoRoot, prov)
		}
	}

	// On resume, inject a catch-up system turn with any memory/block
	// changes accumulated while the daemon was offline. This keeps the
	// resumed session in sync with DB edits (memory_remember calls,
	// soul edits, operator imports) that happened between stop and start.
	if sessionID != "" {
		if cerr := injectResumeCatchup(ctx, pool, agentID); cerr != nil {
			log.Printf("reconcile: catch-up inject for %s: %v (continuing)", agentID, cerr)
		}
	}

	// Publish the new tmux_window and mark the pane live. This is the one
	// status write reconcile owns: the pane was just proven up, and leaving
	// it non-live here blinds the monitor until a human flips it (observed
	// 01/10). Operator intent is respected upstream — stopped rows are never
	// selected and rows with stop_requested=TRUE never reach this function.
	// started_at refreshes the pane epoch for binding/discovery logic.
	upCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := pool.Exec(upCtx, `
		UPDATE agents
		SET instance_ref = $2,
		    tmux_window = CASE WHEN $3 = 'tmux' THEN $4 ELSE '' END,
		    last_seen = NOW(),
		    status = 'running', started_at = NOW(),
		    respawn_failures = 0, respawn_failed_at = NULL
		WHERE id = $1
	`, agentID, sandbox.FormatInstanceRef(prov.Backend(), windowID), prov.Backend(), windowID); err != nil {
		return fmt.Errorf("update agents: %w", err)
	}

	if botState != nil {
		runnerName := cfg.DefaultRunner
		if prov.Backend() == "firecracker" && !sandbox.IsTmuxHandle(windowID) {
			// VM sessions are discovered by the vm transcript source,
			// which owns windows mapped to "vm" — not the agent runner.
			// Shape-guarded like adoptLiveAgent (MAQ-288): a "@N" window
			// id is always a tmux pane, whatever the fleet backend says.
			runnerName = "vm"
		}
		botState.SetWindowRunner(windowID, runnerName)
		botState.SetWindowDisplayName(windowID, agentID)
		_ = botState.Save(filepath.Join(cfg.MaquinistaDir, "state.json"))
	}
	return nil
}

// recordRespawnFailure is the per-agent churn breaker (MAQ-463). The
// increment and the terminal transition are one atomic UPDATE so overlapping
// reconcile passes cannot both trip it; only the pass that actually flips the
// row to dead emits the alert. Once dead the row leaves the reconcile query,
// so attempt six cannot happen without an explicit heal/resume. Rows that
// became terminal or operator-stopped while the attempt was in flight are
// left alone — a failed spawn must never overwrite user intent with `dead`.
func recordRespawnFailure(ctx context.Context, pool *pgxpool.Pool, agentID string, cause error) {
	upCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var failures int
	var status string
	err := pool.QueryRow(upCtx, `
		UPDATE agents
		SET respawn_failures = respawn_failures + 1,
		    respawn_failed_at = NOW(),
		    status = CASE WHEN respawn_failures + 1 >= $2 THEN 'dead' ELSE status END
		WHERE id = $1
		  AND status NOT IN ('dead','stopped','archived')
		  AND stop_requested = FALSE
		RETURNING respawn_failures, status
	`, agentID, respawnBreakerLimit).Scan(&failures, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return // already terminal / stopped — nothing to count or alert
	}
	if err != nil {
		log.Printf("reconcile: record respawn failure for %s: %v", agentID, err)
		return
	}
	if status != "dead" || failures < respawnBreakerLimit {
		return
	}
	log.Printf("reconcile: respawn breaker tripped for %s after %d consecutive failures — marked dead, attempts stopped (last error: %v)",
		agentID, failures, cause)
	notifyCtx, notifyCancel := context.WithTimeout(ctx, 5*time.Second)
	defer notifyCancel()
	pipeline.Notifyf(notifyCtx, pool,
		"🆘 Agent respawn breaker tripped — %s: %d consecutive reconcile respawns failed; the row is now `dead` and will not be retried. Last error: %v. Heal the spawn path, then resume the agent explicitly (`maquinista agent spawn %s`).",
		agentID, failures, cause, agentID)
}

// injectResumeCatchup reads the agent's started_at timestamp, builds a
// diff of memory/block changes since then, and — if there are any —
// enqueues a system inbox row so the resumed session catches up. Then
// updates started_at=NOW() so the next resume window starts fresh.
func injectResumeCatchup(ctx context.Context, pool *pgxpool.Pool, agentID string) error {
	var startedAt time.Time
	if err := pool.QueryRow(ctx, `SELECT started_at FROM agents WHERE id=$1`, agentID).Scan(&startedAt); err != nil {
		return fmt.Errorf("read started_at: %w", err)
	}

	payload, err := memory.BuildCatchup(ctx, pool, agentID, startedAt)
	if err != nil {
		return fmt.Errorf("build catchup: %w", err)
	}
	if !payload.HasDelta {
		return nil
	}

	content, _ := json.Marshal(map[string]string{"type": "text", "text": payload.Text})
	extMsgID := fmt.Sprintf("catchup:%s:%d", agentID, startedAt.Unix())

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, _, err := mailbox.EnqueueInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:       agentID,
		FromKind:      "system",
		FromID:        "resume-catchup",
		OriginChannel: "a2a:catchup",
		ExternalMsgID: extMsgID,
		Content:       content,
	}); err != nil {
		return fmt.Errorf("enqueue catchup: %w", err)
	}

	// Advance started_at so the next resume catches up from now.
	if _, err := tx.Exec(ctx, `UPDATE agents SET started_at=NOW() WHERE id=$1`, agentID); err != nil {
		return fmt.Errorf("advance started_at: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	log.Printf("reconcile: injected memory catch-up for %s (%d bytes)", agentID, len(payload.Text))
	return nil
}

// taskWorktreeFor resolves the stage source for one agent row: its role and
// its task's worktree path ("" when the row has no task binding — tier-3
// topics, jobs — nothing to stage for those). Missing task rows surface as
// an error: a guest-capable pipeline role whose task vanished must not
// respawn silently into an empty /work (MAQ-301).
func taskWorktreeFor(ctx context.Context, pool *pgxpool.Pool, agentID string) (role, worktree string, err error) {
	var taskID *string
	var wt *string
	if err := pool.QueryRow(ctx,
		`SELECT role, task_id FROM agents WHERE id = $1`, agentID,
	).Scan(&role, &taskID); err != nil {
		return "", "", fmt.Errorf("read agent row: %w", err)
	}
	if taskID == nil {
		return role, "", nil
	}
	if err := pool.QueryRow(ctx,
		`SELECT worktree_path FROM tasks WHERE id = $1`, *taskID,
	).Scan(&wt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return role, "", fmt.Errorf("task %s vanished under guest-capable agent %s — refusing to respawn without a stage source", *taskID, agentID)
		}
		return "", "", fmt.Errorf("read task row: %w", err)
	}
	return role, stringOrEmpty(wt), nil
}

func stringOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// sweepRetiredVMLegs (MAQ-335) destroys every booted firecracker leg whose
// agent row is gone, terminal (dead/archived), or operator-killed
// (stop_requested). Retire marks the row dead, but the leg's microVM kept
// booting — the retire kill only ever spoke tmux, and a kill-window
// against a VM instance id is a silent no-op — so every watchdog respawn
// of the same task added one more VM while the old one held its RAM and
// sandbox-run dir forever. This pass reaps the whole leak class at the
// substrate level: legs retired before the retire path learned to tear
// VMs down, rows `maquinista stop` deletes outright, and anything the
// in-memory registry lost across a daemon restart. Plain 'stopped' rows
// are never touched: that status is user intent (MAQ-463), not a restart
// park. The daemon-stop park is `provisioning`, and an explicit resume
// flips stopped to provisioning before reconcile boots it. Best-effort and idempotent:
// Destroy on a no-longer-booted id is a no-op, so the sweep races the
// retire path's own teardown safely.
//
// A leg is joined to its row by agents.id, never by agents.tmux_window
// (MAQ-339). The provider instance id is the agent id on every backend
// (agentspawn passes p.AgentID to Spawn), while tmux_window is a
// tmux-backend concept that the Firecracker path leaves empty. Keying the
// sweep on tmux_window missed every VM row and tore down newborn legs as
// "row gone", causing an infinite respawn churn.
func sweepRetiredVMLegs(ctx context.Context, pool *pgxpool.Pool, prov sandbox.Provider) {
	sweepRetiredVMLegsWithCapture(ctx, pool, prov, nil)
}

// sweepRetiredVMLegsWithCapture is sweepRetiredVMLegs with the ADR-0032
// transition hook: every leg about to be destroyed (or discarded) is captured
// host-side FIRST, so the VM-destroy cannot beat the throttled monitor sweep.
// capture may be nil (flag off / tests).
func sweepRetiredVMLegsWithCapture(ctx context.Context, pool *pgxpool.Pool, prov sandbox.Provider, capture func(agentID, reason string)) {
	d, ok := prov.(sandbox.Destroyer)
	if !ok {
		return // backend without VM legs (tmux)
	}
	legs, err := d.LiveLegs()
	if err != nil {
		log.Printf("reconcile: VM sweep: enumerate booted legs: %v", err)
		return
	}
	// MAQ-290: hibernated legs are not "live" (no process), but they hold a
	// disk + snapshot. Terminal rows must collect them too, or every
	// suspended session that is later retired leaks its disk forever.
	hib := map[string]bool{}
	if h, ok := prov.(sandbox.Hibernator); ok {
		if ids, herr := h.Hibernated(); herr != nil {
			log.Printf("reconcile: VM sweep: enumerate hibernated legs: %v", herr)
		} else {
			for _, id := range ids {
				hib[id] = true
				if !containsString(legs, id) {
					legs = append(legs, id)
				}
			}
		}
	}
	if len(legs) == 0 {
		return
	}
	rows, err := pool.Query(ctx, `
		SELECT id, status, stop_requested
		FROM agents WHERE id = ANY($1)
	`, legs)
	if err != nil {
		log.Printf("reconcile: VM sweep: read agent rows: %v", err)
		return
	}
	defer rows.Close()
	type legRow struct {
		status        string
		stopRequested bool
	}
	byID := make(map[string]legRow, len(legs))
	for rows.Next() {
		var id string
		var r legRow
		if err := rows.Scan(&id, &r.status, &r.stopRequested); err != nil {
			log.Printf("reconcile: VM sweep: scan agent rows: %v", err)
			return
		}
		byID[id] = r
	}
	if err := rows.Err(); err != nil {
		log.Printf("reconcile: VM sweep: read agent rows: %v", err)
		return
	}
	for _, leg := range legs {
		r, ok := byID[leg]
		if ok && !r.stopRequested && r.status != "dead" && r.status != "archived" {
			continue // a live (or spawnable) row owns this leg
		}
		reason := "row gone"
		captureReason := "archive"
		if ok {
			reason = "row " + r.status
			if r.stopRequested {
				reason += ", stop_requested"
			}
			captureReason = transcriptcapture.Reason(transcriptcapture.Agent{
				Status: r.status, StopRequested: r.stopRequested,
			})
		}
		if capture != nil {
			capture(leg, captureReason)
		}
		if hib[leg] {
			// Terminal row + restorable snapshot: collect BOTH the snapshot
			// and the disk (Discard), not just stop a nonexistent process.
			if h, ok := prov.(sandbox.Hibernator); ok {
				if err := h.Discard(leg); err != nil {
					log.Printf("reconcile: VM sweep: discard hibernated %s (%s): %v", leg, reason, err)
					continue
				}
				log.Printf("reconcile: VM sweep: discarded hibernated leg %s (%s)", leg, reason)
				continue
			}
		}
		if err := d.Destroy(leg); err != nil {
			log.Printf("reconcile: VM sweep: destroy %s (%s): %v", leg, reason, err)
			continue
		}
		log.Printf("reconcile: VM sweep: destroyed leaked leg %s (%s)", leg, reason)
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
