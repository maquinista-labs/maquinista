package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/agentspawn"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/memory"
	"github.com/maquinista-labs/maquinista/internal/routing"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/soul"
	"github.com/maquinista-labs/maquinista/internal/state"
	"github.com/maquinista-labs/maquinista/internal/tmux"
)

// resolveStartCWD picks the working directory new topic agents inherit.
// Precedence: --agent-cwd flag, cfg.DefaultAgentCWD, process working
// directory (os.Getwd), user home. Mirrors the retired ensureDefaultAgent
// heuristic so Claude's workspace-trust prompt doesn't fire on first spawn.
func resolveStartCWD(cfg *config.Config) (string, error) {
	if cwd := strings.TrimSpace(startAgentCWD); cwd != "" {
		return cwd, nil
	}
	if cfg.DefaultAgentCWD != "" {
		return cfg.DefaultAgentCWD, nil
	}
	if wd, err := os.Getwd(); err == nil {
		return wd, nil
	}
	if h, err := os.UserHomeDir(); err == nil {
		return h, nil
	}
	return "", errors.New("could not resolve a working directory for spawn_topic_agent")
}

// newTopicAgentSpawner returns a routing.SpawnFunc closure that creates a
// fresh per-topic agent: new agents row (id = t-<chat>-<thread>), new tmux
// window, new runner process. Wired into the bot's routing ladder tier 3
// per plans/archive/per-topic-agent-pivot.md.
//
// Safe to call concurrently: the upsert on agents.id collapses same-topic
// races; tmux window creation is idempotent via EnsureSession + unique
// window name.
//
// cwd: defaults to the directory from which `maquinista start` was invoked
// (same heuristic the retired ensureDefaultAgent used). Avoids Claude's
// workspace-trust prompt on first spawn.
func newTopicAgentSpawner(cfg *config.Config, pool *pgxpool.Pool, botState *state.State, defaultCWD string) func(ctx context.Context, userID, threadID string, chatID *int64) (string, error) {
	return func(ctx context.Context, userID, threadID string, chatID *int64) (string, error) {
		if chatID == nil {
			return "", errors.New("spawn_topic_agent: chat_id is required for t-<chat>-<thread> id")
		}
		agentID := fmt.Sprintf("t-%d-%s", *chatID, threadID)

		// MAQ-45 per-user repo binding: resolve the user's repo constraint
		// before touching any state. Restricted users (USER_REPOS) root
		// fresh agents in their first listed repo; reusing this topic's
		// existing agent additionally requires that agent to sit inside
		// their repos — a cross-user reuse is a routing rejection (fails
		// closed), not a trust assumption. Whoever spawned the topic's
		// agent first fixes the topic's repo.
		userNum, uerr := strconv.ParseInt(userID, 10, 64)
		if uerr != nil {
			return "", fmt.Errorf("spawn_topic_agent: bad user id %q: %w", userID, uerr)
		}
		allowedRepos, restricted := cfg.ReposFor(userNum)
		if restricted && len(allowedRepos) == 0 {
			return "", fmt.Errorf("spawn_topic_agent: user %s has an empty repo binding", userID)
		}

		// If the row exists and its tmux window is live, reuse it — same
		// topic, same agent. Matches "resume on re-send" semantics.
		var status, existingRef string
		err := pool.QueryRow(ctx, `
			SELECT status, COALESCE(instance_ref,'') FROM agents WHERE id=$1
		`, agentID).Scan(&status, &existingRef)
		existingWindow := existingRef
		if _, resolvedID, ok := sandbox.SplitInstanceRef(existingRef); ok {
			existingWindow = resolvedID
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("checking existing agent: %w", err)
		}
		existingRoot := ""
		if err == nil {
			access, aerr := routing.AgentAccessFor(ctx, pool, agentID)
			if aerr != nil {
				return "", fmt.Errorf("spawn_topic_agent: agent repo lookup: %w", aerr)
			}
			if access == nil {
				return "", fmt.Errorf("spawn_topic_agent: agent %s disappeared during spawn", agentID)
			}
			// MAQ-448: an owner may always reuse their own role='user' agent,
			// even if its workspace root is unresolved. Foreign agents still
			// go through the fail-closed repo binding.
			if restricted && !access.OwnedByUser(userID) && !cfg.MayAccessRepo(userNum, access.RepoRoot) {
				return "", fmt.Errorf("spawn_topic_agent: user %s: %w", userID, routing.ErrRepoForbidden)
			}
			existingRoot = access.RepoRoot
		}
		if err == nil && isLiveStatus(status) && tmuxWindowExists(cfg.TmuxSessionName, existingWindow) {
			log.Printf("spawn_topic_agent: %s already live at %s:%s; reusing",
				agentID, cfg.TmuxSessionName, existingWindow)
			// Keep state.json in sync with the live row.
			if botState != nil {
				botState.SetWindowRunner(existingWindow, cfg.DefaultRunner)
				botState.SetWindowDisplayName(existingWindow, agentID)
				_ = botState.Save(filepath.Join(cfg.MaquinistaDir, "state.json"))
			}
			return agentID, nil
		}
		// Race guard: another goroutine is already spawning this agent
		// (status='spawning', tmux_window still empty). Return the existing
		// agentID so the message gets enqueued — the in-progress spawn will
		// assign the window. Without this, a second rapid message would
		// create a second tmux pane and the two spawns race to write
		// tmux_window, leaving state.json pointing at the wrong window.
		if err == nil && status == "spawning" {
			log.Printf("spawn_topic_agent: %s is already spawning; reusing", agentID)
			return agentID, nil
		}
		if err == nil {
			log.Printf("spawn_topic_agent: %s row says %s; respawning pane", agentID, status)
			if _, uerr := pool.Exec(ctx, `
				UPDATE agents SET status='stopped', stop_requested=TRUE, last_seen=NOW()
				WHERE id=$1
			`, agentID); uerr != nil {
				log.Printf("spawn_topic_agent: mark-stopped: %v", uerr)
			}
		}

		cwd := defaultCWD
		if cwd == "" {
			return "", errors.New("spawn_topic_agent: no defaultCWD resolved")
		}
		if restricted {
			// MAQ-45: fresh spawn roots in the user's first allowed repo; a
			// respawn keeps the existing (already policy-verified) repo so
			// the recorded workspace_repo_root stays truthful.
			if existingRoot != "" {
				cwd = existingRoot
			} else {
				cwd = allowedRepos[0]
			}
		}

		// Per-user concurrent session cap (MAQ-46): before bringing a new
		// pane up, reject when the user already runs the configured maximum
		// of live agents. Checked after the reuse/spawning fast paths above,
		// so messaging an existing topic is never blocked — only new panes.
		// The incoming agentID is excluded from the count so respawning a
		// stopped topic never counts itself.
		if cerr := routing.CheckSessionCap(ctx, pool, userID, agentID, cfg.MaxAgentsPerUser); cerr != nil {
			log.Printf("spawn_topic_agent: cap rejected %s for user %s: %v", agentID, userID, cerr)
			return "", cerr
		}

		if err := tmux.EnsureSession(cfg.TmuxSessionName); err != nil {
			return "", fmt.Errorf("ensuring tmux session: %w", err)
		}

		// Pre-register an agents row with status='spawning' so any concurrent
		// spawn (rapid second message before W1 is ready) sees the marker and
		// returns early instead of creating a second tmux pane. We flip to
		// 'running' with the real tmux_window after the pane is up.
		if _, err := pool.Exec(ctx, `
			INSERT INTO agents
				(id, tmux_session, tmux_window, role, status, runner_type,
				 session_id, cwd, window_name,
				 started_at, last_seen, stop_requested)
			VALUES ($1, $2, '', 'user', 'spawning', $3, NULL, $4, $1, NOW(), NOW(), FALSE)
			ON CONFLICT (id) DO UPDATE SET
				tmux_session   = EXCLUDED.tmux_session,
				runner_type    = EXCLUDED.runner_type,
				cwd            = EXCLUDED.cwd,
				window_name    = EXCLUDED.window_name,
				status         = 'spawning',
				stop_requested = FALSE
		`, agentID, cfg.TmuxSessionName, cfg.DefaultRunner, cwd); err != nil {
			return "", fmt.Errorf("pre-registering topic agent row: %w", err)
		}

		// Pre-bind to the incoming thread immediately so the provisioner
		// doesn't race to create a duplicate Telegram topic during the
		// TUI warm-up window (WaitForReady can take up to 15 s, matching
		// the provisioner's tick interval).
		var threadNum int64
		fmt.Sscanf(threadID, "%d", &threadNum)
		if _, bindErr := pool.Exec(ctx, `
			INSERT INTO topic_agent_bindings
				(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
			VALUES ($1, $2, 'owner', $3, $4, $5)
			ON CONFLICT (user_id, thread_id) WHERE binding_type='owner' DO NOTHING
		`, threadNum, agentID, userID, threadID, chatID); bindErr != nil {
			log.Printf("spawn_topic_agent: pre-bind %s: %v (continuing)", agentID, bindErr)
		}

		// Create soul (default template), seed memory blocks. Both live in
		// Postgres only — no prompt file on disk. The runner launch
		// command pulls the rendered soul via `maquinista soul render <id>`
		// at spawn time via shell substitution ($()), so the DB stays the
		// single source of truth per §0 of maquinista-v2.md.
		if err := soul.CreateFromTemplate(ctx, pool, agentID, "", soul.Overrides{}); err != nil {
			log.Printf("spawn_topic_agent: soul create for %s: %v (continuing)", agentID, err)
		}
		var seedPersona string
		hasSoul := false
		if s, lerr := soul.Load(ctx, pool, agentID); lerr == nil && s != nil {
			seedPersona = s.CoreTruths
			hasSoul = true
		}
		if err := memory.SeedDefaultBlocks(ctx, pool, agentID, seedPersona); err != nil {
			log.Printf("spawn_topic_agent: seed memory blocks for %s: %v (continuing)", agentID, err)
		}

		// If an existing agents row carries a runner session_id, we're
		// respawning the same topic's pane after a stop/start cycle —
		// hand it to the runner as the resume token so context carries
		// across restarts.
		var resumeSessionID string
		_ = pool.QueryRow(ctx,
			`SELECT COALESCE(session_id,'') FROM agents WHERE id=$1`,
			agentID,
		).Scan(&resumeSessionID)

		// This path mints tmux-native panes directly (MAQ-288) regardless of the
		// fleet backend — the TARGET substrate decides the env, so the pane keeps
		// DB credentials even under a firecracker fleet.
		runnerCmd, env := agentspawn.ResolveRunnerCmd(cfg, agentID, cwd, hasSoul, resumeSessionID, "tmux")

		windowID, err := tmux.NewWindow(cfg.TmuxSessionName, agentID, cwd, runnerCmd, env)
		if err != nil {
			return "", fmt.Errorf("spawning topic agent window: %w", err)
		}
		log.Printf("spawn_topic_agent: spawned %s at %s:%s (cwd=%s, runner=%s, soul=%v)",
			agentID, cfg.TmuxSessionName, windowID, cwd, runnerCmd, hasSoul)

		// Block until the runner's TUI is ready to accept keystrokes. MAQ-299:
		// pass the runner + cwd so the smart probe (pane process, pi session
		// store) rescues live-but-slow panes instead of logging a fake death.
		if err := agentspawn.WaitForReady(cfg.TmuxSessionName, windowID, cfg.DefaultRunner, cwd, 15*time.Second); err != nil {
			log.Printf("spawn_topic_agent: %s not ready within timeout: %v (first message may need manual Enter)",
				agentID, err)
		}

		// Flip the agents row to running and publish the canonical ref (the
		// tmux-specific binding stays for tmux consumers).
		if _, err := pool.Exec(ctx, `
			UPDATE agents
			SET tmux_window = $2, instance_ref = $3, status = 'running', last_seen = NOW(),
			    respawn_failures = 0, respawn_failed_at = NULL
			WHERE id = $1
		`, agentID, windowID, sandbox.FormatInstanceRef("tmux", windowID)); err != nil {
			return "", fmt.Errorf("finalizing topic agent row: %w", err)
		}

		if botState != nil {
			botState.SetWindowRunner(windowID, cfg.DefaultRunner)
			botState.SetWindowDisplayName(windowID, agentID)
			if serr := botState.Save(filepath.Join(cfg.MaquinistaDir, "state.json")); serr != nil {
				log.Printf("spawn_topic_agent: state.Save: %v", serr)
			}
		}
		return agentID, nil
	}
}

// isLiveStatus matches an agent status against the "pane should be up"
// set. Lifted from the retired ensureDefaultAgent.
func isLiveStatus(s string) bool {
	switch s {
	case "running", "working", "idle":
		return true
	}
	return false
}

// tmuxWindowExists returns true when session:windowID resolves to a real
// tmux window. Empty windowID short-circuits to false.
func tmuxWindowExists(session, windowID string) bool {
	if windowID == "" {
		return false
	}
	windows, err := tmux.ListWindows(session)
	if err != nil {
		return false
	}
	for _, w := range windows {
		if w.ID == windowID {
			return true
		}
	}
	return false
}
