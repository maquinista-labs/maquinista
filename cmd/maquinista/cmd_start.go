package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/hook"
	"github.com/maquinista-labs/maquinista/internal/agent"
	"github.com/maquinista-labs/maquinista/internal/agentspawn"
	"github.com/maquinista-labs/maquinista/internal/bot"
	"github.com/maquinista-labs/maquinista/internal/completion"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dispatcher"
	"github.com/maquinista-labs/maquinista/internal/doctor"
	"github.com/maquinista-labs/maquinista/internal/egress"
	"github.com/maquinista-labs/maquinista/internal/gh"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/heal"
	"github.com/maquinista-labs/maquinista/internal/inboxecho"
	"github.com/maquinista-labs/maquinista/internal/jobreg"
	"github.com/maquinista-labs/maquinista/internal/listener"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
	"github.com/maquinista-labs/maquinista/internal/monitor"
	"github.com/maquinista-labs/maquinista/internal/nativejobs"
	"github.com/maquinista-labs/maquinista/internal/orchestrator"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/relay"
	"github.com/maquinista-labs/maquinista/internal/runner"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker"
	"github.com/maquinista-labs/maquinista/internal/sandbox/gitrelay"
	sandboxtmux "github.com/maquinista-labs/maquinista/internal/sandbox/tmux"
	"github.com/maquinista-labs/maquinista/internal/scheduler"
	"github.com/maquinista-labs/maquinista/internal/sidecar"
	"github.com/maquinista-labs/maquinista/internal/state"
	"github.com/maquinista-labs/maquinista/internal/taskscheduler"
	"github.com/maquinista-labs/maquinista/internal/transcriptcapture"
	"github.com/maquinista-labs/maquinista/internal/tmux"
	"github.com/spf13/cobra"
)

// Per plans/active/detached-processes.md, the orchestrator daemon
// lives under `maquinista orchestrator start` (see
// cmd_orchestrator.go). Top-level `start` boots the orchestrator
// detached. The dashboard is no longer a local daemon: since MAQ-89
// the UI runs as the stateless maquinista-ui slice on brisakube.

var (
	// start --runner flag (default runner for all agents)
	startRunner string
	// start --agent / --agent-cwd flags (default agent auto-spawn)
	startAgentCWD string
	// start --orchestrate flags
	startOrchestrate   bool
	startOrchProject   string
	startOrchMaxAgents int
	startOrchRunner    string
	startOrchWorktrees bool
)

var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the orchestrator daemon (detached)",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTopLevelStart(cmd.Context())
	},
}

func init() {
	startCmd.Flags().StringVar(&cfgPath, "env", "", "path to .env config file")
	startCmd.Flags().StringVar(&startRunner, "runner", "", fmt.Sprintf("default orchestrator runner (%s)", runner.NamesJoined()))
	startCmd.Flags().StringVar(&startAgentCWD, "agent-cwd", "", "working dir inherited by newly-spawned topic agents (overrides cfg.DefaultAgentCWD; defaults to $PWD)")
	startCmd.Flags().BoolVar(&startOrchestrate, "orchestrate", false, "run orchestrator engine alongside bot")
	startCmd.Flags().StringVar(&startOrchProject, "orchestrate-project", "", "project for orchestrator engine")
	startCmd.Flags().IntVar(&startOrchMaxAgents, "orchestrate-max-agents", 3, "max agents for orchestrator engine")
	startCmd.Flags().StringVar(&startOrchRunner, "orchestrate-runner", "claude", "runner for orchestrator engine")
	startCmd.Flags().BoolVar(&startOrchWorktrees, "orchestrate-worktrees", false, "use worktrees for orchestrator engine agents")
}

// runTopLevelStart boots the orchestrator daemon detached. The UI is
// deployed independently on brisakube (MAQ-88/MAQ-89); operators open it
// with the Telegram /dashboard command or MAQUINISTA_DASHBOARD_URL.
func runTopLevelStart(ctx context.Context) error {
	// Force detach — top-level start's contract is "return the shell".
	// `orchestrator start --foreground` is the in-process equivalent.
	orchestratorStartForeground = false

	if err := runOrchestratorStart(ctx); err != nil {
		return fmt.Errorf("orchestrator: %w", err)
	}
	return nil
}

// runOrchestratorSupervised is the bot + monitor + mailbox +
// optional-orchestrator engine body. It used to live in a function
// called runStart(); post-D.3 it's invoked from
// daemonize.Run's foreground branch via runOrchestratorStart. The
// ctx is pre-wired with SIGINT/SIGTERM handling by daemonize.
func runOrchestratorSupervised(ctx context.Context) error {
	// Ensure the Claude Code SessionStart hook is registered.
	if err := hook.EnsureInstalled(); err != nil {
		log.Printf("Warning: failed to ensure hook is installed: %v", err)
	}

	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}

	// Override default runner if flag is set.
	if startRunner != "" {
		cfg.DefaultRunner = startRunner
	}

	b, err := bot.New(cfg)
	if err != nil {
		return fmt.Errorf("creating bot: %w", err)
	}

	// Set the default runner for agent spawning. An unknown name — or the
	// built-in default pi being absent from this install — degrades to an
	// installed runner instead of spawning panes that cannot boot. The resolved
	// name is written back so reconcile and tier-3 spawn agree with the bot.
	if r, note := runner.ResolveDefault(cfg.DefaultRunner, cfg.DefaultRunnerExplicit); r != nil {
		if note != "" {
			log.Printf("Warning: %s", note)
		}
		cfg.DefaultRunner = r.Name()
		b.SetDefaultRunner(r)
		log.Printf("Default runner: %s", cfg.DefaultRunner)
	} else {
		log.Printf("Warning: %s", note)
	}

	// One-time cleanup: the legacy session_map.json and the soul prompts/
	// directory are both retired (Phase A of json-state-migration.md, and
	// §0 compliance for agent souls). The file/dir no longer exists on
	// fresh installs; this removes stragglers for existing installs. Safe
	// to ignore "does not exist" errors.
	_ = os.Remove(filepath.Join(cfg.MaquinistaDir, "session_map.json"))
	_ = os.Remove(filepath.Join(cfg.MaquinistaDir, "session_map.json.lock"))
	_ = os.RemoveAll(filepath.Join(cfg.MaquinistaDir, "prompts"))

	msPath := filepath.Join(cfg.MaquinistaDir, "monitor_state.json")
	ms, err := state.LoadMonitorState(msPath)
	if err != nil {
		log.Printf("Warning: loading monitor state: %v (starting fresh)", err)
		ms = state.NewMonitorState()
	}
	b.SetMonitorState(ms)

	// Establish the DB pool BEFORE the sandbox provider: the firecracker
	// egress factory captures the pool at construction (RulesForAgent at
	// egress time). A pool built only after this point left p.Egress nil
	// for the whole daemon lifetime — adopted VMs silently had no egress
	// (observed 04/12: pi drives died with "Connection error." while the
	// daemon logged nothing).
	if pool == nil && cfg.DatabaseURL != "" {
		if p, dbErr := db.Connect(cfg.DatabaseURL); dbErr != nil {
			log.Printf("monitor: cannot connect DB: %v", dbErr)
		} else {
			pool = p
		}
	}

	// P4: resolve the sandbox provider ONCE for the daemon, before any
	// reconcile. An explicit firecracker backend must not silently degrade
	// to tmux — if the VM provider cannot be built, fail the daemon loudly:
	// every VM-backed agent would otherwise respawn as a host tmux pane
	// whose transcript mirror and PTY semantics diverge from what the P4
	// turn pipeline expects.
	prov, provErr := sandboxProvider(cfg, pool)
	if provErr != nil {
		return fmt.Errorf("sandbox backend %q unavailable: %w", cfg.SandboxBackend, provErr)
	}
	log.Printf("sandbox backend: %s", prov.Backend())
	// MAQ-289: the pipeline/job spawn legs need the sandbox provider too, but
	// the ticket-bridge block below shadows `prov` with the ticket provider —
	// capture the sandbox one under its own name before any of that.
	sandboxProv := prov

	// MAQ-432: daemon-owned recurring jobs (primary cadence). External crons
	// become graceful fallback via the native_job_heartbeat table.
	var daemonJobs []nativejobs.Job

	liveBindings := b.ReconcileState()
	log.Printf("Startup: %d live bindings recovered", liveBindings)

	// Phase B of json-state-migration: let state.State route its read/write
	// paths through Postgres when a pool is available. Without this, the
	// DB-backed implementations fall through to the in-memory JSON maps.
	if pool != nil {
		b.State().SetPool(pool)
		// state.json is retired once the DB is the system of record. Clean
		// up stragglers from pre-Phase-B installs so operators stop
		// inspecting a stale file that no longer reflects reality.
		_ = os.Remove(filepath.Join(cfg.MaquinistaDir, "state.json"))

		// MAQ-38: sweep stale window bindings BEFORE any pane respawns.
		// tmux window ids (@N) restart with the tmux server, so after a
		// crash the pre-crash agents rows claim the same @N values fresh
		// panes are about to draw — and every window-scoped consumer
		// (monitor outbox attribution, transcript-liveness touches,
		// freeze-arm pane kills) then hits a dead-row/live-row collision.
		// Observed 2026-10-07: post-crash rounds streamed into panes whose
		// outbox rows landed under stale pre-crash ids while the live rows
		// starved on both freshness channels — the watchdog false-froze
		// every round to the respawn cap. The sweep clears the stale
		// bindings and reports live-row collisions ONCE, loud, instead of
		// letting the churn repeat silently.
		sweepCtx, sweepCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if res, err := agent.SweepStaleWindowBindings(sweepCtx, pool, cfg.TmuxSessionName, tmux.ListWindows, cfg.SandboxBackend); err != nil {
			log.Printf("reconcile: window-binding sweep failed: %v (continuing)", err)
		} else {
			if res.Cleared > 0 {
				log.Printf("reconcile: window-binding sweep cleared %d stale binding(s)", res.Cleared)
			}
			if res.Mismatched > 0 {
				log.Printf("reconcile: window-binding sweep: %d LIVE row(s) held collided window ids: %s",
					res.Mismatched, strings.Join(res.MismatchRows, "; "))
				pipeline.Notifyf(sweepCtx, pool,
					"🧹 Boot repair — tmux window-id collision after restart: %d live agent row(s) claimed window ids now owned by other panes; their outbox attribution and watchdog freshness were feeding the wrong rows. Bindings cleared, agents respawn clean:\n%s",
					res.Mismatched, strings.Join(res.MismatchRows, "\n"))
			}
		}
		sweepCancel()

		// Respawn live agents that survived a previous `maquinista stop`.
		// Uses --resume <session_id> when the hook has recorded one so
		// Claude's context carries across restarts.
		if cwd, cwdErr := resolveStartCWD(cfg); cwdErr == nil {
			respawnCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			if n, err := reconcileAgentPanes(respawnCtx, cfg, pool, b.State(), cwd, prov); err != nil {
				log.Printf("reconcile: %v", err)
			} else if n > 0 {
				log.Printf("reconcile: respawned %d agent pane(s) after restart", n)
			}
			cancel()
			// MAQ-335: reap VM legs whose agent row died while the daemon was
			// away — the boot-time half of the leak sweep.
			sweepRetiredVMLegsWithCapture(context.Background(), pool, prov, func(agentID, reason string) {
				_ = transcriptcapture.CaptureAgent(context.Background(), cfg, pool, agentID, reason)
			})
		}

		// ADR-0018 D5: the doctor. A live agents row whose session_id stayed
		// empty is the hook-never-fired failure class (P0 A2A 06/12: hours of
		// silent stall, no outbox, no errors). Boot sweep after reconcile —
		// respawned rows get started_at=NOW(), so the grace window masks the
		// hook's startup seconds — then a periodic sweep. Findings file
		// ADR-0017 operator cards and announce on the Pipeline topic; never
		// auto-repaired here (the doctor flags, a human re-spawns/binds).
		dcfg := doctor.ConfigFromEnv()
		// MAQ-284: the sweep's hook/env premise is tmux-specific; the parsed
		// config (defaults applied) is the authority on the backend.
		dcfg.SandboxBackend = cfg.SandboxBackend
		// MAQ-293: same authority for the orphan sweep's run dir — the
		// firecracker arm of the loop collects dead VM runDirs under it.
		dcfg.SandboxRunDir = cfg.SandboxRunDir
		// MAQ-273: the tier-1 deterministic heal seam — known findings are
		// fixed in place before any card is filed (nil registry = every
		// finding cards). Same instance serves boot + periodic sweeps.
		dcfg.Registry = heal.DefaultRegistry(pool)
		if tcfg := pipeline.FromEnv(); tcfg.Enabled() && (tcfg.Provider == "" || tcfg.Provider == "linear") {
			dcfg.Filer = pipeline.LinearCardFiler{
				Client: pipeline.NewLinearClient(tcfg.APIKey),
				TeamID: tcfg.TeamID,
			}
		}
		if _, err := doctor.SweepOnce(ctx, pool, dcfg); err != nil {
			log.Printf("doctor: boot sweep: %v", err)
		}
		// MAQ-432: the doctor's stalled-task watchdog is a daemon-owned native
		// job (one heartbeat row + one goroutine), absorbing the external
		// vigia crons. The boot sweep above still runs synchronously before
		// the job's first tick.
		daemonJobs = append(daemonJobs, nativejobs.Job{
			Name:     nativejobs.StalledWatchdogJobName,
			Interval: dcfg.Interval,
			Run: func(runCtx context.Context) error {
				_, err := doctor.SweepOnce(runCtx, pool, dcfg)
				return err
			},
		})
		log.Printf("doctor: started (sweep every %s, spawn grace %s, orphan grace %s, no-pr grace %s, stall grace %s, tier-1 registry %s, budget %d)",
			dcfg.Interval, dcfg.Grace, dcfg.EffectiveOrphanGrace(), dcfg.EffectiveReadyNoPRGrace(), dcfg.EffectiveStallGrace(), heal.RegistryOn(dcfg.Registry), dcfg.EffectiveMaxAutoHeals())
	}

	claudeSrc := monitor.NewClaudeSource(cfg, pool, b.State(), ms)
	monitor.RegisterSource("claude", claudeSrc)

	opencodeSrc := monitor.NewOpenCodeSource(cfg, pool, b.State(), ms)
	monitor.RegisterSource("opencode", opencodeSrc)

	openclaudeSrc := monitor.NewOpenClaudeSource(cfg, pool, b.State(), ms)
	monitor.RegisterSource("openclaude", openclaudeSrc)

	piSrc := monitor.NewPiSource(cfg, pool, b.State(), ms)
	monitor.RegisterSource("pi", piSrc)

	// P1 (ADR-0014): brisar-bridge agents stream synthetic transcripts
	// (system/user/assistant per turn) from BRISAR_TRANSCRIPT_DIR; the
	// source is deterministic (bound by agents.id) and additive — with no
	// brisar agents in the registry it discovers nothing.
	bridgeSrc := monitor.NewBridgeSource(cfg, pool, b.State(), ms)
	monitor.RegisterSource("brisar-bridge", bridgeSrc)

	// Mirror every captured response into agent_outbox so the dashboard and
	// relay can consume them. Previously guarded by MAILBOX_OUTBOUND; now
	// unconditional when a DB pool is available — the outbox is the primary
	// delivery path for dashboard agents.
	if pool == nil && cfg.DatabaseURL != "" {
		if p, dbErr := db.Connect(cfg.DatabaseURL); dbErr != nil {
			log.Printf("mailbox.outbound: cannot connect DB: %v", dbErr)
		} else {
			pool = p
		}
	}
	activeInboxMap := &mailbox.ActiveInboxMap{}

	sink := monitor.NewMultiSink()
	if pool != nil {
		sink.Add(monitor.NewOutboxSink(pool, activeInboxMap))
		sink.Add(monitor.NewToolEventSink(pool))
		log.Println("mailbox.outbound: writing responses to agent_outbox")
	} else {
		log.Println("mailbox.outbound: no DB pool — outbox writes disabled")
	}

	mon := monitor.New(cfg, b.State(), ms, sink, pool)
	// ADR-0032: the same host-side capture call backs the monitor sweep and
	// the terminal-transition hooks (pipeline freeze/egress retires, gateway
	// stop/archive, sidecar stop). Flag-off makes every call a no-op.
	pipeline.SetTranscriptCapture(func(ctx context.Context, agentID, reason string) error {
		return transcriptcapture.CaptureAgent(ctx, cfg, pool, agentID, reason)
	})
	mon.AddSource(claudeSrc)
	mon.AddSource(opencodeSrc)
	mon.AddSource(openclaudeSrc)
	mon.AddSource(piSrc)
	mon.AddSource(bridgeSrc)
	// P4-7: firecracker agents stream guest transcripts through the
	// provider's per-VM mirror (<RunDir>/<agentID>/transcript) instead of
	// host session files; the VM source parses them in the runner's own
	// format (claude or pi — sniffed from the file header).
	if cfg.SandboxBackend == "firecracker" {
		// MAQ-443 boot reconciliation runs inside Monitor.Run before the first
		// poll (the VM source triggers it), so the watermark is repaired before
		// any further mirror bytes are consumed.
		vmSrc := registerVMTranscriptSource(cfg.SandboxRunDir, ms)
		// The same instance serves both bot pane lookups and transcript
		// polling, so the mirror-format cache is shared.
		mon.AddSource(vmSrc)
	}
	mon.PlanHandler = b.HandlePlanFromMonitor

	sp := bot.NewStatusPoller(b, mon, pool)

	go mon.Run(ctx)
	go sp.Run(ctx)

	// Per-agent sidecar manager: each live agent gets its own goroutine that
	// claims inbox rows and drives them into the agent's PTY independently.
	// Replaces the single runMailboxConsumer goroutine that drained all agents
	// serially (plans/active/per-agent-sidecar.md Phase 1).
	if pool == nil && cfg.DatabaseURL != "" {
		if p, dbErr := db.Connect(cfg.DatabaseURL); dbErr != nil {
			log.Printf("mailbox: cannot connect DB: %v", dbErr)
		} else {
			pool = p
		}
	}
	// P4-7 + MAQ-336: box convention — the pi provider keys live in their
	// provider-native vars in the daemon env. Map each to the egress
	// credential ref the proxy resolves (MAQUINISTA_EGRESS_CRED_<REF>)
	// unless the operator already set the egress form explicitly. env → env
	// only, never logged. openrouter is the baked default guest provider
	// (mkrootfs), so a missing OPENROUTER entry 403-starves EVERY guest leg
	// at its first model call — the MAQ-335 stall class.
	if cfg.SandboxBackend == "firecracker" {
		bridgeProviderEgressCreds()
	}
	var sidecarMgr *sidecar.Manager
	if pool != nil {
		b.SetPool(pool)
		// P1 seam: prov was already resolved before the boot reconcile —
		// this block only wires it into the sidecar manager. (P4: no
		// second sandboxProvider call, and no tmux fallback for an
		// explicit firecracker backend.)
		sidecarMgr = sidecar.NewManager(pool, cfg.TmuxSessionName, activeInboxMap.Set, prov)
		sidecarMgr.CaptureTranscript = func(ctx context.Context, agentID, reason string) error {
			return transcriptcapture.CaptureAgent(ctx, cfg, pool, agentID, reason)
		}
		if n, err := sidecarMgr.Boot(ctx); err != nil {
			log.Printf("sidecar manager: boot error: %v", err)
		} else {
			log.Printf("sidecar manager: booted with %d agent sidecar(s)", n)
		}
		go runSidecarSync(ctx, sidecarMgr)

		// Declarative jobreg reconcile: upsert every YAML under
		// config/schedules + config/hooks, soft-disable rows whose
		// YAML is gone. Missing dirs are fine (silent no-op).
		if err := jobreg.Reconcile(ctx, pool, "config/schedules", "config/hooks"); err != nil {
			log.Printf("jobreg reconcile: %v", err)
		}

		// Inject the tier-3 spawn callback into the bot. Per
		// plans/archive/per-topic-agent-pivot.md the daemon no longer spawns a
		// shared default agent at startup; agents are spawned per topic
		// on first message via routing.Resolve → SpawnFunc.
		if cwd, cwdErr := resolveStartCWD(cfg); cwdErr != nil {
			log.Printf("spawn_topic_agent: cwd resolve failed: %v (tier-3 spawn will error)", cwdErr)
		} else {
			b.SetTopicAgentSpawner(newTopicAgentSpawner(cfg, pool, b.State(), cwd))
		}

		// Periodic dashboard agent reconcile: spawn panes for agents
		// created via dashboard (status='provisioning', tmux_window='').
		// `stopped` rows are user intent and are deliberately skipped.
		// Sidecar lifecycle (spawn AND retire) is owned by runSidecarSync,
		// independent of pane provisioning.
		if cwd, cwdErr := resolveStartCWD(cfg); cwdErr == nil {
			go runDashboardAgentReconcile(ctx, cfg, pool, b.State(), cwd, prov)
			log.Println("dashboard: periodic agent reconcile started")
		}

		// MAQ-290: snapshot idle Firecracker sessions to disk so dormant
		// agents stop holding guest RAM; the sidecar resumes them on the
		// first inbox drive. Tmux/no-Hibernator providers no-op.
		go runVMHibernation(ctx, cfg, pool, prov)

		// Scheduler: fires scheduled_jobs, injecting into existing agents or
		// spawning fresh agents based on soul_template_id.
		go func() {
			schedCfg := scheduler.DefaultConfig()
			if cwd, cwdErr := resolveStartCWD(cfg); cwdErr == nil && sidecarMgr != nil {
				finalCWD := cwd
				var finalSidecar agentspawn.AgentSpawner = sidecarMgr
				schedCfg.SpawnFunc = func(ctx context.Context, job scheduler.FiredJob) error {
					return dispatchJobSpawn(ctx, pool, cfg, finalSidecar, finalCWD, sandboxProv, job)
				}
			}
			if err := scheduler.Run(ctx, pool, schedCfg); err != nil && ctx.Err() == nil {
				log.Printf("scheduler: %v", err)
			}
		}()
		log.Println("scheduler: started")

		// Telegram topic provisioner: creates forum topics for user agents
		// that were spawned via the dashboard and have no owner binding yet.
		// Runs in the background; no-ops when AllowedGroups is empty.
		go b.RunTopicProvisioner(ctx, pool)

		// Relay: fans out agent_outbox rows to channel_deliveries.
		relayWorkerID := fmt.Sprintf("relay-%s", uuid.New().String()[:8])
		go func() {
			if err := relay.Run(ctx, pool, relayWorkerID); err != nil && ctx.Err() == nil {
				log.Printf("relay: %v", err)
			}
		}()
		log.Println("relay: started")

		// Dispatcher: sends channel_deliveries rows to Telegram.
		dispatchClient := &dispatcher.BotAPIClient{API: b.API()}
		dispatchCfg := dispatcher.DefaultConfig()
		dispatchCfg.Shadow = false
		go func() {
			if err := dispatcher.Run(ctx, pool, dispatchClient, dispatchCfg); err != nil && ctx.Err() == nil {
				log.Printf("dispatcher: %v", err)
			}
		}()
		log.Println("dispatcher: started")

		// Origin-thread projector (ADR-0027 decision 5 / MAQ-442): task
		// lifecycle events also land in the chat thread that asked for the
		// task. The Pipeline topic keeps its existing audit copy; this leg
		// only writes explicit origin channel_deliveries.
		go func() {
			if err := pipeline.RunOriginProjector(ctx, pool, pipeline.DefaultOriginProjectorConfig()); err != nil && ctx.Err() == nil {
				log.Printf("origin projector: %v", err)
			}
		}()
		log.Println("origin projector: started")

		// Work-plane outbox drainer (MAQ-320): executes the open_pr
		// intents applyVerdict enqueues in the same tx as the
		// ready_to_merge transition — adopt-first, at-least-once, so a
		// crash between the two legs can never leave a ghost card.
		go func() {
			if err := pipeline.RunOutboxDrain(ctx, pool, gh.New(), pipeline.DefaultOutboxConfig()); err != nil && ctx.Err() == nil {
				log.Printf("outbox drain: %v", err)
			}
		}()
		log.Println("outbox drain: started")

		// Inbox echo fanout: fans non-Telegram inbox rows to inbox_echoes
		// so dashboard (and future Slack/Discord) messages are mirrored
		// back to the agent's Telegram topic as "👤 sender: text".
		echoWorkerID := fmt.Sprintf("inboxecho-%s", uuid.New().String()[:8])
		go func() {
			if err := inboxecho.Run(ctx, pool, echoWorkerID); err != nil && ctx.Err() == nil {
				log.Printf("inbox_echo fanout: %v", err)
			}
		}()
		go func() {
			if err := inboxecho.RunDispatch(ctx, pool, dispatchClient, inboxecho.DefaultDispatchConfig()); err != nil && ctx.Err() == nil {
				log.Printf("inbox_echo dispatch: %v", err)
			}
		}()
		log.Println("inbox_echo: started")
	} else {
		log.Println("mailbox: DB pool unavailable — inbox routing will error")
	}

	// Start orchestrator if requested.
	if startOrchestrate {
		if pool == nil && cfg.DatabaseURL != "" {
			var dbErr error
			pool, dbErr = db.Connect(cfg.DatabaseURL)
			if dbErr != nil {
				log.Printf("Warning: failed to connect DB for orchestrator: %v", dbErr)
			}
		}
		if pool != nil {
			b.SetPool(pool)
		}
		if pool == nil {
			log.Println("Warning: --orchestrate requires DATABASE_URL for DB pool")
			startOrchestrate = false
		}
	}
	if startOrchestrate {
		orchProject := startOrchProject
		if orchProject == "" {
			orchProject = os.Getenv("MAQUINISTA_PROJECT")
		}
		if orchProject == "" {
			log.Println("Warning: --orchestrate requires --orchestrate-project or MAQUINISTA_PROJECT")
		} else {
			r, rErr := runner.Get(startOrchRunner)
			if rErr != nil {
				log.Printf("Warning: unknown orchestrator runner %q: %v", startOrchRunner, rErr)
			} else {
				claudeMD, mdErr := findClaudeMD()
				if mdErr != nil {
					log.Printf("Warning: cannot find CLAUDE.md for orchestrator: %v", mdErr)
				} else {
					if err := tmux.EnsureSession(cfg.TmuxSessionName); err != nil {
						log.Printf("Warning: ensuring tmux session for orchestrator: %v", err)
					}

					el := listener.New(cfg.DatabaseURL)
					go el.Start(ctx)
					notifyCh := orchestrator.NotifyBridge(ctx, el.TaskEvents)

					orchCfg := orchestrator.Config{
						Pool:         pool,
						Runner:       r,
						TmuxSession:  cfg.TmuxSessionName,
						ProjectID:    orchProject,
						MaxAgents:    startOrchMaxAgents,
						PollInterval: 10 * time.Second,
						UseWorktrees: startOrchWorktrees,
						ClaudeMDPath: claudeMD,
						DatabaseURL:  cfg.DatabaseURL,
						NotifyCh:     notifyCh,
						NotifyFunc: func(message string) {
							log.Printf("Orchestrator: %s", message)
						},
					}

					go func() {
						if err := orchestrator.Run(ctx, orchCfg); err != nil {
							log.Printf("Orchestrator error: %v", err)
						}
					}()
					log.Printf("Orchestrator started: project=%s maxAgents=%d runner=%s",
						orchProject, startOrchMaxAgents, startOrchRunner)
				}
			}
		}
	}

	// Ticket bridge (ADR-0005/0006, ADR-0034 D5): ticket-system issues
	// labeled "pipeline" become task rows the task-scheduler claims; sync
	// mirrors task state back to the board. Provider-neutral — the same
	// goroutines run for linear and native. Native needs only the project id
	// (MAQUINISTA_TICKETS_TEAM_ID); linear keeps its key + team contract.
	//
	// The pipeline goroutines need a pool even when the orchestrator engine
	// is off — deployments run without --orchestrate, and the pool creation
	// above only happens under that flag. Without this, the whole block
	// silently skipped on such deployments (barceloneta, 02/10: task sat
	// 'ready' forever, no bridge/dispatch/scheduler logs).
	if pool == nil && cfg.DatabaseURL != "" {
		p, dbErr := db.Connect(cfg.DatabaseURL)
		if dbErr != nil {
			log.Printf("Warning: failed to connect DB for pipeline: %v", dbErr)
		} else {
			pool = p
		}
	}

	// One ticket provider instance for the whole daemon: bridge/sync/
	// reconciler, decision/comment loops, park fan-out, merge drain and the
	// Telegram approve verbs all share it (ADR-0006: one factory decision).
	tCfg := pipeline.FromEnv()
	if err := tCfg.Validate(); err != nil {
		return err
	}
	credential := "no"
	if tCfg.ExternalCredential() {
		credential = "yes"
	}
	log.Printf("pipeline: ticket provider=%s team/project=%q project=%q external-credential=%s enabled=%t",
		tCfg.ProviderName(), tCfg.TeamID, tCfg.Project, credential, tCfg.Enabled())
	var ticketProv pipeline.TicketProvider
	if tCfg.Enabled() {
		if pool == nil {
			if tCfg.ProviderName() == "native" {
				return fmt.Errorf("pipeline: ticket provider %q requires DATABASE_URL (the native board lives in the engine's Postgres)", tCfg.ProviderName())
			}
			log.Printf("pipeline: ticket provider %s enabled but no database pool — board sync disabled", tCfg.ProviderName())
		} else {
			p, perr := pipeline.NewProvider(tCfg.Provider, tCfg.APIKey, pool)
			if perr != nil {
				log.Printf("pipeline: %v", perr)
			} else {
				ticketProv = p
			}
		}
	}
	// MAQ-333: the Approvals-topic card poster — the park fan-out's third
	// leg. One handler serves every park site (dispatch loop, merge arms,
	// scheduler parks); posting is best-effort inside.
	approvalCards := bot.NewApprovalHandler(b)
	if pool != nil {
		// MAQ-11 approve verbs: Telegram /approve + Pipeline-topic
		// `approve <ref>` route into the shared pipeline.ApproveRef arm
		// (gh-mode merge on ready_to_merge; no-op otherwise). The provider
		// is optional — a failed NewProvider only degrades board sync.
		approveFn := func(ctx context.Context, taskRef, actor, decision string) (bool, string, error) {
			mCfg := pipeline.MergeConfigFromEnv()
			mCfg.Gh = gh.New()
			mCfg.Card = approvalCards // MAQ-333: approve-driven merge parks still card the topic
			action := pipeline.ApproveAcceptHead
			if decision == "reround" {
				action = pipeline.ApproveAnotherRound
			}
			out, err := pipeline.ApproveRefWithOptions(ctx, pool, mCfg, ticketProv, tCfg.TeamID, taskRef,
				fmt.Sprintf("approved via Telegram by %s", actor), pipeline.ApproveOptions{
					Action: action,
					Actor:  actor,
				})
			if err != nil {
				return false, "", err
			}
			return out.Ran || out.Accepted || out.Reround || out.Forced, out.Status, nil
		}
		b.SetApproveDecisionFunc(approveFn)
		b.SetApproveFunc(func(ctx context.Context, taskRef, actor string) (bool, string, error) {
			return approveFn(ctx, taskRef, actor, "")
		})
		// MAQ-432: Telegram /reject + in-topic reject route into the same
		// guarded pipeline.RejectRef arm (pending_approval → rejected).
		b.SetRejectFunc(func(ctx context.Context, taskRef, actor, reason string) (bool, string, error) {
			out, err := pipeline.RejectRef(ctx, pool, taskRef, reason, actor)
			if err != nil {
				return false, "", err
			}
			return out.Rejected, out.Status, nil
		})

		// MAQ-24 reply comments: a plain reply to a pipeline notification in
		// the Pipeline topic lands as a PR comment on the task's open PR.
		// NewAmbient (MAQ-323): the relay quotes a human's words, and the
		// reviewer machinery weighs comments by author — so unlike every
		// machine comment (verdicts, pickups, merge-up notes, which post as
		// the bot identity when PIPELINE_GH_BOT_TOKEN is set) this one must
		// keep the ambient human identity or it would vanish from every
		// round prompt and stop re-opening rounds.
		b.SetPipelineReplyFunc(func(ctx context.Context, taskID, text string) (int, string, error) {
			return pipeline.PostPRComment(ctx, pool, gh.NewAmbient(), taskID, text)
		})
	}
	// MAQ-432: the decision loop (comment polling + pending-approval aging
	// reminder) is daemon-native even on ticket-less deployments — the aging
	// reminder only needs the pool, and gh merge mode also parks tasks in
	// pending_approval. Register it outside the bridge block; the ticket
	// provider is optional (nil skips the comment leg).
	// ADR-0023: capacity is the motor's own live-leg enumeration, the same
	// source vm_hibernate enforces against. A backend without Destroyer
	// (tmux) leaves this nil and the promotion pass falls back to the
	// daemon's agents table — never ps/ssh or a board read.
	if ll, ok := sandboxProv.(pipeline.LegLister); ok {
		tCfg.LiveLegs = ll
	}
	// ADR-0032: every pipeline retire that tears down a pane/VM captures the
	// host-side transcript first (the monitor sweep remains the backstop).
	captureLeg := transcriptCaptureForLeg(pool, cfg)
	decisionProv := ticketProv
	if tCfg.Enabled() && pool != nil {
		// Ticket provider (ADR-0006): board sync, comment approvals and the
		// MAQ-34 park fan-out share the daemon's single instance created
		// above (client construction only — no I/O here). A failed
		// NewProvider degrades those surfaces, never the pipeline itself.
		prov := ticketProv
		// Review dispatch (EX-03): spawn zero-author reviewers for pipeline
		// tasks in 'review', parse verdicts, transition tasks. Needs no
		// provider — runs even if NewProvider failed above (the MAQ-34
		// park fan-out degrades to the PR surface only).
		go func() {
			spawner := pipelineReviewerSpawner{
				pool: pool, cfg: cfg, sidecars: sidecarMgr, prov: sandboxProv,
				// Fresh VM spawns must own their window in the monitor's
				// runner map ("vm") or the transcript mirror is never read
				// (MAQ-301 box proof; reconcile adoption covers restarts
				// only). Same shape guard as adoptLiveAgent.
				registerWindow: func(windowID string) {
					if sandboxProv != nil && sandboxProv.Backend() == "firecracker" && !sandbox.IsTmuxHandle(windowID) {
						b.State().SetWindowRunner(windowID, "vm")
						_ = b.State().Save(filepath.Join(cfg.MaquinistaDir, "state.json"))
					}
				},
			}
			dcfg := pipeline.DispatchConfigFromEnv(cfg.TmuxSessionName)
			dcfg.Gh = gh.New()        // MAQ-16: verdict comments + human-comment reads on PRs
			dcfg.Prov = prov          // MAQ-34: park fan-out comments the mapped issue
			dcfg.Card = approvalCards // MAQ-333: park fan-out cards the Approvals topic
			// MAQ-335: the kill seam is substrate-aware — a retired VM leg's
			// teardown goes through the provider's Destroyer, tmux panes die
			// as before.
			pipeline.RunDispatch(ctx, pool, dcfg, spawner, killLegFuncWithCapture(sandboxProv, captureLeg))
		}()

		// Task-scheduler (EX-07): drains 'ready' tasks (created by the
		// ticket bridge above) into task-bound implementor panes via
		// ensureTaskWorker. Same liveness scope as the bridge/dispatch.
		go func() {
			if err := taskscheduler.Run(ctx, pool, taskscheduler.Config{
				EnsureAgent: ensureTaskWorker(pool, cfg, sidecarMgr, sandboxProv),
				// MAQ-31 freeze arms: pane cleanup on auto-retires.
				// MAQ-335: substrate-aware — VM legs tear down via Destroyer.
				SessionName: cfg.TmuxSessionName,
				KillWindow:  killLegFuncWithCapture(sandboxProv, captureLeg),
				// MAQ-38 AC 2: freeze-retire notes state whether a pane
				// existed for the retired id (name-based probe — panes are
				// created -n <agentID>, and agent ids are never reused).
				PaneExists: tmux.WindowNameExists,
				// ADR-0008: silent-success freeze retires consult the
				// artifacts question (open PR + branch current) before
				// requeueing vs straight-to-review. Conservative probe:
				// git errors read as "not up to date" and never misroute
				// a half-done branch.
				BranchUpToDate: func(worktree string) bool {
					return git.BranchUpToDate(worktree, "main")
				},
				// MAQ-34: needs-human parks fan out to the PR + ticket issue
				// (same gh + provider instances as the dispatch loop); MAQ-333
				// adds the Approvals-topic card as the third leg.
				ParkFanout: func(ctx context.Context, taskID, summary string) {
					pipeline.NotifyParkFanout(ctx, pool, gh.New(), prov, approvalCards, taskID, summary)
				},
				// Restart-cohort sweep grace derives from the monitor's
				// cadence: the sweep must not run before the monitor's first
				// poll, or the boot-relative transcript veto is dead code.
				MonitorPollInterval: time.Duration(cfg.MonitorPollInterval * float64(time.Second)),
			}); err != nil && ctx.Err() == nil {
				log.Printf("task-scheduler: %v", err)
			}
		}()
		log.Println("task-scheduler: started")

		if prov != nil {
			go func() {
				if err := pipeline.RunBridge(ctx, pool, prov, tCfg); err != nil && ctx.Err() == nil {
					log.Printf("pipeline: bridge: %v", err)
				}
			}()
			go func() {
				if err := pipeline.RunSync(ctx, pool, prov, tCfg.TeamID, 10*time.Second); err != nil && ctx.Err() == nil {
					log.Printf("pipeline: sync: %v", err)
				}
			}()
			// G8/MAQ-483: reconcile ghost In Progress cards and merged-but-open
			// cards against the engine's tasks rows. State moves only, announced;
			// never a body rewrite.
			go func() {
				if err := pipeline.RunBoardReconciler(ctx, pool, prov, tCfg.TeamID, 0); err != nil && ctx.Err() == nil {
					log.Printf("pipeline: board reconciler: %v", err)
				}
			}()
			log.Printf("pipeline: ticket bridge started (%s)", tCfg.Provider)
		}

		// GitHub comment commands (MAQ-12): `maquinista <verb>` comments on
		// PR conversations — approve ships first, resolving the task from
		// the PR alone (id-less). gh merge mode only: the verbs drive the
		// PR merge flow. Polling via gh (no webhooks), 30–60s cadence.
		if mCfg := pipeline.MergeConfigFromEnv(); mCfg.Mode == pipeline.MergeModeGH {
			runner := gh.New() // stateless: one runner serves both merge and comment surfaces
			mCfg.Gh = runner
			mCfg.Card = approvalCards // MAQ-333: merge-park fan-outs card the Approvals topic
			// MAQ-92 force-approve retire seam: a live fixer's pane is torn
			// down after the guarded task flip, substrate-aware.
			mCfg.SessionName = cfg.TmuxSessionName
			mCfg.KillWindow = killLegFuncWithCapture(sandboxProv, captureLeg)
			// Daemon-native merge executor (MAQ-21): the orchestrator drains
			// merge_queue in-process, oldest entry first, through the same
			// guarded ProcessMergeGH arms — merge-watcher.service and its
			// script retire; no second executor may poll beside it. Inert
			// without auto-merge (the approve verb owns those merges).
			go pipeline.RunMergeDrain(ctx, pool, mCfg, prov, tCfg.TeamID)
			go pipeline.RunCommentCommands(ctx, pipeline.CommentDeps{
				Pool:   pool,
				Source: runner,
				Gh:     runner, // MAQ-30: pickup marker on comment-triggered fixer rounds
				Auth:   pipeline.GhCommandsConfigFromEnv(),
				Merge:  mCfg,
				Prov:   prov,
				TeamID: tCfg.TeamID,
				Spawn: pipelineReviewerSpawner{
					pool: pool, cfg: cfg, sidecars: sidecarMgr, prov: sandboxProv,
					// Fresh VM spawns must own their window in the monitor's
					// runner map ("vm") or the transcript mirror is never read
					// (MAQ-301 box proof; reconcile adoption covers restarts
					// only). Same shape guard as adoptLiveAgent.
					registerWindow: func(windowID string) {
						if sandboxProv != nil && sandboxProv.Backend() == "firecracker" && !sandbox.IsTmuxHandle(windowID) {
							b.State().SetWindowRunner(windowID, "vm")
							_ = b.State().Save(filepath.Join(cfg.MaquinistaDir, "state.json"))
						}
					},
				},
			})
			log.Println("pipeline: merge drain + GitHub comment commands started (gh mode)")
		}
	}

	if pool != nil {
		// Human-decision loop (MAQ-432, absorbing the playa maq-decisao-humana
		// cron): poll ticket comments for approve/reject/reround decisions,
		// then remind pending_approval tasks that wait past the aging window.
		// Runs as a native job with its own heartbeat; the external cron is
		// fallback only. decisionProv may be nil (ticket-less deployment or a
		// failed provider): DecisionPollOnce then skips the comment leg and
		// still runs the aging reminder, so this duty never depends on the
		// ticket bridge being enabled.
		decisionCfg := pipeline.CommentApprover{
			Approvers: tCfg.Approvers,
			Approve: func(ctx context.Context, taskID, actor string) (*pipeline.ApproveOutcome, error) {
				mCfg := pipeline.MergeConfigFromEnv()
				mCfg.Gh = gh.New()
				return pipeline.ApproveRefWithOptions(ctx, pool, mCfg, decisionProv, tCfg.TeamID, taskID,
					fmt.Sprintf("approved via ticket comment by %s", actor), pipeline.ApproveOptions{
						Action: pipeline.ApproveAcceptHead,
						Actor:  actor,
					})
			},
			ApproveDecision: func(ctx context.Context, taskID, actor, decision string) (*pipeline.ApproveOutcome, error) {
				mCfg := pipeline.MergeConfigFromEnv()
				mCfg.Gh = gh.New()
				action := pipeline.ApproveAcceptHead
				if decision == "reround" {
					action = pipeline.ApproveAnotherRound
				}
				return pipeline.ApproveRefWithOptions(ctx, pool, mCfg, decisionProv, tCfg.TeamID, taskID,
					fmt.Sprintf("%s via ticket comment by %s", decision, actor), pipeline.ApproveOptions{
						Action: action,
						Actor:  actor,
					})
			},
			Reject: func(ctx context.Context, taskID, actor, reason string) (*pipeline.RejectOutcome, error) {
				return pipeline.RejectRef(ctx, pool, taskID, reason, actor)
			},
		}
		decisionAging := pipeline.DecisionAgingFromEnv()
		daemonJobs = append(daemonJobs, nativejobs.Job{
			Name:     nativejobs.DecisionJobName,
			Interval: pipeline.DecisionPollIntervalFromEnv(),
			Run: func(runCtx context.Context) error {
				res, err := pipeline.DecisionPollOnce(runCtx, pool, decisionProv, tCfg.TeamID, decisionCfg, decisionAging)
				if err != nil {
					return err
				}
				if res.Processed > 0 || res.Reminded > 0 {
					log.Printf("pipeline: decision poll: processed %d decision comment(s), reminded %d waiting task(s)",
						res.Processed, res.Reminded)
				}
				return nil
			},
		})
		if decisionProv != nil {
			log.Printf("pipeline: decision poll started (ticket provider %s)", tCfg.Provider)
		} else {
			log.Printf("pipeline: decision poll started (no ticket provider — aging reminder only)")
		}
	}

	// MAQ-432: start the daemon-owned recurring jobs (human-decision poll +
	// stalled-task watchdog). Native is the primary cadence; with
	// MAQUINISTA_NATIVE_CRONS=off the external fallback crons can take over,
	// and ShouldFallback/ heartbeat staleness tells them when to act.
	if pool != nil && len(daemonJobs) > 0 {
		if !nativejobs.Enabled() {
			log.Printf("nativejobs: disabled via %s=off — external fallback crons own cadence", nativejobs.NativeCronsEnv)
		} else {
			go func() {
				if err := nativejobs.Run(ctx, pool, daemonJobs); err != nil && ctx.Err() == nil {
					log.Printf("nativejobs: %v", err)
				}
			}()
			log.Printf("nativejobs: started %d daemon-owned recurring job(s) (primary cadence; external crons are fallback via heartbeat)", len(daemonJobs))
		}
	}

	// ADR-0015 external-client HTTP gateway: opt-in via
	// MAQUINISTA_GATEWAY_LISTEN; off by default (a new always-on
	// surface is started deliberately, not incidentally). Started after the
	// pipeline wiring so dashboard task actions share the daemon's provider +
	// gh approve/force-approve arms.
	if pool != nil {
		runGatewayInProcess(ctx, pool, cfg.GatewayListen,
			operatorActionDeps(pool, "dashboard", approvalCards, cfg.TmuxSessionName, killLegFuncWithCapture(sandboxProv, captureLeg)))
	}

	if cfg.TelegramPolling {
		err = b.Run(ctx)
	} else {
		// Dispatcher-only mode (MAQUINISTA_TELEGRAM_POLLING=off): the bot
		// leg skips getUpdates so a second isolated daemon may share the
		// same bot token's poll (P4 orchestrator E2E runs beside prod).
		// Relay + dispatcher above still deliver outbox rows to Telegram.
		// ctx is signal-wired by daemonize; park until shutdown.
		log.Println("telegram: polling disabled (MAQUINISTA_TELEGRAM_POLLING=off) — dispatcher-only mode")
		<-ctx.Done()
		err = nil
	}

	log.Println("Saving state...")
	if saveErr := ms.ForceSave(msPath); saveErr != nil {
		log.Printf("Error saving monitor state: %v", saveErr)
	}

	return err
}

// runSidecarSync reconciles the per-agent sidecar set every 5 s. It owns both
// halves of the lifecycle — spawning newly-online agents and retiring sidecars
// whose agent left the live set (which closes their LISTEN connections). It is
// independent of pane provisioning so connection cleanup never depends on a
// successful dashboard reconcile tick.
func runSidecarSync(ctx context.Context, mgr *sidecar.Manager) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Println("sidecar manager: sync loop stopped")
			return
		case <-ticker.C:
			if _, err := mgr.Sync(ctx); err != nil {
				log.Printf("sidecar manager: sync error: %v", err)
			}
		}
	}
}

// runDashboardAgentReconcile periodically scans for agents the reconcile
// pass owns (status='provisioning', tmux_window='') and provisions their
// panes. `stopped` rows are user intent and are never respawned here.
// Sidecar lifecycle is owned by runSidecarSync. Runs as a background
// goroutine; terminates on ctx cancel.
func runDashboardAgentReconcile(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, botState *state.State, defaultCWD string, prov sandbox.Provider) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Println("dashboard: agent reconcile stopped")
			return
		case <-ticker.C:
			if n, err := reconcileAgentPanes(ctx, cfg, pool, botState, defaultCWD, prov); err != nil {
				log.Printf("dashboard: reconcile error: %v", err)
			} else if n > 0 {
				log.Printf("dashboard: provisioned %d new agent pane(s)", n)
			}
			// MAQ-335: reap VM legs whose row died since the last tick —
			// the periodic half of the leak sweep (covers retires that
			// raced the boot sweep and stop-deleted rows between boots).
			sweepRetiredVMLegsWithCapture(ctx, pool, prov, func(agentID, reason string) {
				_ = transcriptcapture.CaptureAgent(ctx, cfg, pool, agentID, reason)
			})
		}
	}
}

// registerVMTranscriptSource wires the VM source under the "vm" runner name
// firecracker windows carry in state.json, then returns it for AddSource.
// The status poller and interactive handler resolve a window's pane profile
// through GetSource(window runner); without this alias every VM pane falls
// back to ClaudeProfile and a pi approval wait goes unnoticed.
func registerVMTranscriptSource(runDir string, ms *state.MonitorState) *monitor.VMSource {
	src := monitor.NewVMSource(runDir, ms)
	monitor.RegisterSource("vm", src)
	return src
}

// sandboxProvider resolves cfg.SandboxBackend to a sandbox provider (P4-7).
// The firecracker backend builds the real VM provider with the egress proxy
// factory (per-agent allowlist from the DB + credentials from the daemon
// env); every other backend resolves through the tmux registry (unknown ⇒
// error, the caller falls back to plain tmux).
func sandboxProvider(cfg *config.Config, pool *pgxpool.Pool) (sandbox.Provider, error) {
	if cfg.SandboxBackend != "firecracker" {
		return sandboxtmux.For(cfg.SandboxBackend)
	}
	fcCfg := firecracker.DefaultConfig(cfg.SandboxAssetsDir, cfg.SandboxRunDir)
	p := firecracker.NewProvider(fcCfg, nil) // nil ⇒ the real Firecracker launcher
	if pool != nil {
		p.Egress = egressFactory(pool)
		// MAQ-303: the guest→host completion channel — the VM done verb.
		// One handler for the fleet: envelopes are (task, agent, seq)
		// deduped and land in the guarded done transition host-side.
		p.Completion = completion.NewHandler(pool, gh.New()).HandleLine
	}
	return p, nil
}

// providerEgressBridges maps provider-native pi key vars to the egress
// credential refs they feed (see bridgeProviderEgressCreds).
var providerEgressBridges = [][2]string{
	{"ZAI_API_KEY", "ZAI"},
	{"OPENROUTER_API_KEY", "OPENROUTER"},
}

// bridgeProviderEgressCreds maps provider-native pi key vars (ZAI_API_KEY,
// OPENROUTER_API_KEY) to the egress credential refs the proxy resolves
// (MAQUINISTA_EGRESS_CRED_<REF>) in the daemon env. P4-7 covered z.ai only;
// openrouter is the baked DEFAULT guest provider (mkrootfs), and the gap
// starved every VM leg after today's systemd cutover: the operator's key
// lived in the shell/tmux env, the unit env + .env had neither form, and
// each guest leg's first model call came back 403 no_credential (MAQ-335).
// Existing egress-form vars always win — the operator may have set them
// explicitly.
func bridgeProviderEgressCreds() {
	for _, b := range providerEgressBridges {
		key, ref := b[0], b[1]
		egress := "MAQUINISTA_EGRESS_CRED_" + ref
		if os.Getenv(egress) != "" {
			continue
		}
		if k := os.Getenv(key); k != "" {
			_ = os.Setenv(egress, "bearer:"+k)
		}
	}
}

// egressFactory binds the P4-6 egress machinery to firecracker spawns. An
// agent whose allowlist is empty — or whose rule lookup fails — gets nil:
// no proxy and no proxy env, so guest children fail loudly instead of
// silently egressing.
//
// MAQ-302: agents with a git.relay rule row (inserted at VM spawn by
// agentspawn) also get the credentialed git relay mounted as a LocalRoute on
// their proxy — the guest clones/pushes plain http://git.relay/... and the
// host-side handler does the TLS + token against GitHub. The relay is
// scoped to the agent's task repo (resolved from its worktree origin):
// no slug, no route — a scoped relay that can serve anything would make the
// host-held PAT an open proxy.
func egressFactory(pool *pgxpool.Pool) firecracker.EgressFactory {
	store := egress.NewPGStore(pool)
	creds := egress.NewEnvCredentialSource()
	logger := log.New(os.Stderr, "egress ", log.LstdFlags)
	relayLog := log.New(os.Stderr, "gitrelay ", log.LstdFlags)
	// One shared credential source + startup loudness: a missing
	// MAQUINISTA_EGRESS_CRED_GITHUB is a BOOT log line, not a surprise the
	// first git clone discovers (fail-loud gate, no silent empty-auth).
	probe := gitrelay.MustNew(gitrelay.Config{Creds: creds, Logger: relayLog})
	if err := probe.CheckCredential(context.Background()); err != nil {
		log.Printf("gitrelay: WARNING — guest git is refused until %s is set (form: basic:x-access-token:<PAT>)",
			"MAQUINISTA_EGRESS_CRED_"+strings.ToUpper(gitrelay.DefaultCredRef))
	}
	// Same fail-loud gate for the guest MODEL path (MAQ-336): openrouter is
	// the baked default guest provider (mkrootfs), so a missing credential
	// here refuses EVERY guest leg's first model call and starves it into
	// the freeze watchdog — the silent MAQ-335 stall class. One WARNING per
	// provider at boot beats a 30-minutes-per-leg freeze loop discovering it.
	for _, ref := range []string{"OPENROUTER", "ZAI"} {
		if os.Getenv("MAQUINISTA_EGRESS_CRED_"+ref) == "" {
			log.Printf("egress: WARNING — MAQUINISTA_EGRESS_CRED_%s is not set: guest legs on the %s model provider are refused (no_credential) at their first model call and starve into the freeze watchdog", ref, strings.ToLower(ref))
		}
	}
	return func(agentID string) *egress.Proxy {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rules, err := store.RulesForAgent(ctx, agentID)
		if err != nil {
			log.Printf("egress: rules lookup failed for %s: %v (spawn without egress)", agentID, err)
			return nil
		}
		if len(rules) == 0 {
			return nil
		}
		px := egress.NewProxy(agentID, store, creds, logger)
		if h := agentGitRelay(ctx, pool, agentID, creds, relayLog); h != nil {
			px.LocalRoutes = map[string]http.Handler{gitrelay.Host: h}
		}
		return px
	}
}

// agentGitRelay resolves the agent's task-repo slug (its worktree origin, on
// the host) and returns a relay scoped to it. Any failure = nil + loud log:
// unscoped git relay access is never the fallback. The token itself is
// resolved per request by the relay (CheckCredential loudness happened at
// factory construction); here only the SCOPE is resolved.
func agentGitRelay(ctx context.Context, pool *pgxpool.Pool, agentID string, creds egress.CredentialSource, logger *log.Logger) http.Handler {
	var root, cwd string
	var taskWt *string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(workspace_repo_root, ''), COALESCE(cwd, ''), t.worktree_path
		FROM agents a LEFT JOIN tasks t ON t.id = a.task_id
		WHERE a.id = $1`, agentID).Scan(&root, &cwd, &taskWt); err != nil {
		log.Printf("gitrelay: agent row %s: %v — no git.relay route (fail closed)", agentID, err)
		return nil
	}
	slug := ""
	// MAQ-304: guest pipeline agents carry cwd=/work — a guest path the
	// HOST cannot read — so the task's worktree is the authoritative slug
	// source for them (checked before the guest cwd, after any workspace
	// root). Without this leg the egress factory built no route for every
	// guest implementor/fixer/merger: rule row present, relay dark, the
	// guest push dying at the dial.
	for _, dir := range []string{root, stringOrEmpty(taskWt), cwd} {
		if dir == "" {
			continue
		}
		s, err := gitrelay.OriginSlug(ctx, dir)
		if err == nil {
			slug = s
			break
		}
	}
	if slug == "" {
		log.Printf("gitrelay: agent %s: no origin slug under %q/%q/task worktree — git.relay rule present but no route (fail closed)", agentID, root, cwd)
		return nil
	}
	r, err := gitrelay.New(gitrelay.Config{
		Creds:        creds,
		AllowedRepos: map[string]bool{slug: true},
		Logger:       logger,
	})
	if err != nil {
		log.Printf("gitrelay: agent %s: %v — no git.relay route", agentID, err)
		return nil
	}
	log.Printf("gitrelay: agent %s routed to %s via %s (scoped)", agentID, gitrelay.RemoteURL(slug), gitrelay.Host)
	return r
}
