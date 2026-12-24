// Package doctor implements ADR-0018 D5: live agents whose session_id
// stayed empty are a silent black hole — the runner hook (hook/hook.go)
// upserts agents.session_id only when AGENT_ID + DATABASE_URL reach the
// pane's env. Every sanctioned spawn path injects them
// (internal/agentspawn/agentspawn.go, internal/agent/agent.go,
// internal/bot/minuano_commands.go), but a spawn that drops the env
// produces a running row the monitor can never pair with a transcript:
// zero outbox rows, zero errors anywhere (P0 A2A incident 06/12/2026 —
// hours of stall, discovered only by manual SQL).
//
// The empty-session signature is judged per runner family. Hook runners
// (claude/openclaude — runner.HasSessionHook) register session_id in a
// SessionStart hook that fires at pane startup regardless of prompts, so
// empty past grace still means env injection dropped. Hookless runners
// (pi, opencode) bind via transcript scan and create their transcript
// lazily — pi only on its first prompt — so a pane waiting for its prompt
// is HEALTHY and the signature alone proves nothing: carding it was the
// false-positive class behind the 07/12 healer storm (MAQ-269…MAQ-281 —
// every card claimed as a healer task, every healer pane re-carded three
// minutes later). Hookless rows are therefore carded only with delivery
// evidence from agent_inbox: a row whose delivery attempts exhausted
// (status='dead') means the prompt never arrived — a sidecar/daemon
// stall that re-spawning reproduces; a processed row with no transcript
// means the runner took the keys and never started a session.
//
// The doctor never repairs spawns (that is state surgery on someone
// else's leg); it makes the failure visible: boot sweep + periodic sweep
// file one ADR-0017 operator card per affected agent and announce it on
// the Pipeline topic. Cards dedup on (kind, COALESCE(handle, agent_id))
// while open — the partial unique index on operator_cards IS the dedup —
// and auto-resolve when the condition heals (session_id fills) or the row
// leaves the live set.
//
// The sweep is TMUX-BACKED ONLY (MAQ-284): its whole premise — env reaches
// the pane, so the runner CAN register a session — does not hold under the
// firecracker backend. There AGENT_ID/DATABASE_URL are deliberately
// withheld (P4: DB credentials never cross into a VM), so even hook
// runners could never fire, and transcripts stay on the VM disk until the
// guest mirror flows them out. A live row with an empty session_id is then
// the mirror pipeline being down — infra — not a mis-spawned pane: no
// sanctioned path could have injected env, re-spawning reproduces the same
// state, and manual binding is banned. Carding such rows files a false
// alarm whose prescribed fix cannot work, and every heal card mints a
// healer task on the same backend whose fresh pane re-cards: the 07/12
// storm (cards MAQ-268…MAQ-287 filed ~every 5 min, zero done, reviewer
// r85→r88 churn) burned exactly this recursion while the deployment's
// global backend flag said firecracker. Backend-aware callers therefore
// run the sweep only for tmux-mode deployments, the same way
// SweepStaleWindowBindings no-ops for firecracker; ConfigFromEnv carries
// the backend so the daemon gets the gate for free.
//
// Since MAQ-273 the sweep is also tier-1: before filing, each finding is
// matched against the deterministic heal registry (internal/heal). A known
// finding is fixed in place — requeue the undelivered prompt rows — logged
// as evidence in the daemon log, and files NO card; the per-finding
// attempt counter (heal_attempts, migration 050) walks persistently
// recurring findings to exactly one escalation card whose metadata embeds
// the attempt history, so the spawned healer starts from evidence instead
// of blind retry 0. Unknown findings (no registry entry) skip tier-1 and
// file immediately — the seam never blocks tier-2. The seam is on only
// when Config.Registry is set (cmd_start wires heal.DefaultRegistry);
// a nil registry is the pre-MAQ-273 behavior, every finding cards.
//
// Since MAQ-293 the loop also carries the backend's OTHER arm: under the
// firecracker backend it sweeps the provider's run dir for orphans —
// per-VM dirs whose firecracker process died outside the provider's
// lifecycle (daemon SIGKILL, host crash, hand-killed FC), each stranding
// a ≥400MB disk.img the no-orphan Stop() path never got to remove. The
// two arms are premise-exclusive by design: the empty-session premise is
// tmux-only (above), the orphan premise is firecracker-only, so each arm
// runs where its premise holds — the session sweep no-ops under
// firecracker, the orphan sweep no-ops under tmux (nothing there owns
// runDirs). Collection is logged, never carded: removing the artifacts
// IS the fix, and there is nothing left for an operator to act on.
//
// Two storm guards complete the detection (MAQ-269), both earned by the
// same 07/12 event:
//
//  1. healers are never flagged — the healer is the response path;
//     flagging one spawns another (the storm loop). The tier-1 attempt
//     budget bounds fixes per finding, but each stalled healer row is a
//     NEW dedup key, so without the role exemption a chain of stalled
//     healers would still mint one card after another. A stuck healer
//     is the watchdog's + attempt-cap's problem, not a new card.
//  2. outbox vitality gate — the card's premise is "zero outbox rows,
//     zero errors anywhere"; a row that HAS produced agent_outbox rows
//     is not silent, its monitor pairing is merely lagging. Carding a
//     talking agent prescribes a re-spawn that would kill a working
//     pane.
//
// (The third guard the storm suggested — a wider blanket grace for
// hookless runners — is superseded by the delivery-evidence
// classification below: evidence beats any time window.)
package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/heal"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/runner"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker"
)

// sweepOrphans is the MAQ-293 seam: the firecracker run-dir collector the
// firecracker arm delegates to. A package var so tests swap it without
// /proc or filesystem staging; production uses firecracker.SweepOrphans.
var sweepOrphans = firecracker.SweepOrphans

// Kind marks cards this doctor files. The operator_cards table carries
// cards from several producers (ADR-0017 watcher legs land later); the
// session detection/filing queries filter on this kind so the doctor never
// claims a foreign card. The MAQ-477 agent-gone janitor is deliberately
// kind-agnostic: liveness of the subject agent is a generic premise.
const Kind = "doctor_unregistered_session"

// liveStatusSQL is the canonical live set (same as
// internal/taskscheduler liveAgentStatusSQL): a row outside it is not
// running, and a dead row's empty session is not a live failure.
const liveStatusSQL = `'running','idle','working','spawning'`

// DefaultGrace covers a hooked runner's startup window: a freshly
// spawned pane fires its SessionStart hook within seconds; flagging
// before that would file false cards on every healthy spawn.
const DefaultGrace = 3 * time.Minute

// DefaultOrphanGrace covers the firecracker launcher's boot window
// (MAQ-293): between MkdirAll and cmd.Start() it copies the per-VM disk
// (hundreds of MB), so a just-booting VM owns a runDir no process is
// bound to yet. The dir mtime must be older than this before the orphan
// sweep may collect it.
const DefaultOrphanGrace = 5 * time.Minute

// DefaultSweepInterval — the incident class this closes was measured in
// hours of silence; five minutes bounds the blind window comfortably.
const DefaultSweepInterval = 5 * time.Minute

const (
	GraceEnv = "MAQUINISTA_DOCTOR_GRACE"
	SweepEnv = "MAQUINISTA_DOCTOR_SWEEP"
	// MaxAutoHealsEnv bounds the tier-1 budget per finding kind (MAQ-273):
	// attempts past it escalate to the heal queue.
	MaxAutoHealsEnv = "MAQUINISTA_DOCTOR_MAX_AUTO_HEALS"
	// OrphanGraceEnv overrides the firecracker orphan grace (MAQ-293).
	OrphanGraceEnv = "MAQUINISTA_DOCTOR_ORPHAN_GRACE"
	// NoPRGraceEnv overrides the state-vs-artifact NOPR grace (MAQ-321):
	// how long a ready_to_merge task may sit without a pr_url before the
	// card.
	NoPRGraceEnv = "MAQUINISTA_DOCTOR_NOPR_GRACE"
	// StallGraceEnv overrides the stalled-without-artifact grace (MAQ-321).
	StallGraceEnv = "MAQUINISTA_DOCTOR_STALL_GRACE"
)

// resolvedHealed / resolvedGone are the resolved_by stamps: the card's
// premise (live row, no session) stopped holding — no human closed it,
// the state moved under it.
const (
	resolvedHealed = "doctor:healed"
	resolvedGone   = "doctor:agent-gone"
)

// Filer files the board-side copy of an operator card (ADR-0017; since
// MAQ-221 the board copy is a machine-claimable heal card — `heal` label +
// Todo + priority — claimed by the bridge into healer tasks). Optional —
// without it cards live in operator_cards + the Pipeline topic only.
// pipeline.LinearCardFiler is the production implementation; tests use
// fakes.
type Filer interface {
	// FileCard creates the board issue and returns its reference.
	// Exactly-once is the CALLER's job: implementations must tolerate a
	// re-call after a lost response.
	FileCard(ctx context.Context, title, body string) (issueID, issueKey, issueURL string, err error)
	// CloseCard moves a filed card to Done (best-effort by
	// contract — callers log failures and move on).
	CloseCard(ctx context.Context, issueID string) error
}

// Config is the doctor's runtime contract.
type Config struct {
	// Grace skips rows younger than this — the startup window of runners
	// WITH a session hook. Hookless runners have no time window: they are
	// judged on agent_inbox delivery evidence (see classify), not age.
	Grace time.Duration
	// Interval is the periodic sweep cadence (Run only).
	Interval time.Duration
	// Filer is the optional board-side filing surface (nil = local only).
	Filer Filer
	// SandboxBackend is the deployment's sandbox backend
	// (MAQUINISTA_SANDBOX_BACKEND). "firecracker" disables the sweep: the
	// hook/env premise does not hold for VM-backed panes (P4 withholds
	// DATABASE_URL by design and transcripts reach the host via the guest
	// mirror, not the hook), so a card here would misdiagnose the failure
	// and its re-spawn advice could never heal it (MAQ-284). Same no-op
	// contract as agent.SweepStaleWindowBindings.
	SandboxBackend string
	// Registry is the tier-1 deterministic heal surface (MAQ-273):
	// findings it knows are fixed in place, no card filed; a finding still
	// detected after MaxAutoHeals attempts escalates to one card carrying
	// the attempt history. Nil = seam off (pre-MAQ-273 behavior: every
	// cardable finding files). cmd_start wires heal.DefaultRegistry(pool).
	Registry *heal.Registry
	// MaxAutoHeals is the per-finding-kind tier-1 budget
	// (MAQUINISTA_DOCTOR_MAX_AUTO_HEALS; default heal.DefaultMaxAttempts).
	MaxAutoHeals int
	// SandboxRunDir is the firecracker provider's run dir — the parent of
	// the per-VM dirs the orphan sweep collects (MAQ-293). cmd_start fills
	// it from the parsed config (the same authority as SandboxBackend);
	// empty disables the orphan sweep. Only read when SandboxBackend is
	// "firecracker" — under tmux nothing owns runDirs.
	SandboxRunDir string
	// OrphanGrace is how old a run dir's mtime must be before the orphan
	// sweep may collect it (MAQUINISTA_DOCTOR_ORPHAN_GRACE; default
	// DefaultOrphanGrace) — the just-booted-VM race guard.
	OrphanGrace time.Duration
	// ReadyNoPRGrace is how long a ready_to_merge task may sit without a
	// pr_url before the NOPR card (MAQUINISTA_DOCTOR_NOPR_GRACE; default
	// DefaultReadyNoPRGrace). The merge enqueue pass skips such tasks
	// silently — this is the mirrored alarm (MAQ-321).
	ReadyNoPRGrace time.Duration
	// StallGrace is how long a pipeline task may sit in review /
	// pending_approval with no pr_url and no live agent before the
	// stalled-without-artifact card (MAQUINISTA_DOCTOR_STALL_GRACE; default
	// DefaultStallGrace) — deliberately wider than the freeze watchdog's
	// spawn bound so the sweep never races a leg still working the task.
	StallGrace time.Duration
	// DiskWatchPath is the mount/path whose free space the doctor watches
	// (MAQ-298: /tmp, a small separate partition the merge gate used to
	// fill with clones + go-build work dirs). Empty disables the disk arm —
	// ConfigFromEnv supplies the default for production; hand-built test
	// configs opt in explicitly.
	DiskWatchPath string
	// ConnWarnThreshold warns when the daemon role holds more Postgres
	// connections than this (MAQUINISTA_DOCTOR_CONN_WARN; default
	// DefaultConnWarn). Long-lived LISTEN loops are outside the pool, so this
	// catches accumulation that pure pool sizing cannot.
	ConnWarnThreshold int
	// DiskFreeMin is the free-space floor that opens the low-disk card
	// (default DefaultDiskFreeMin = 500 MiB).
	DiskFreeMin int64
}

// EffectiveMaxAutoHeals applies the tier-1 budget default.
func (c Config) EffectiveMaxAutoHeals() int {
	if c.MaxAutoHeals > 0 {
		return c.MaxAutoHeals
	}
	return heal.DefaultMaxAttempts
}

// EffectiveOrphanGrace applies the orphan-grace default (MAQ-293).
func (c Config) EffectiveOrphanGrace() time.Duration {
	if c.OrphanGrace > 0 {
		return c.OrphanGrace
	}
	return DefaultOrphanGrace
}

// ConfigFromEnv reads the operator knobs; zero values become the defaults.
func ConfigFromEnv() Config {
	cfg := Config{
		Grace:          DefaultGrace,
		Interval:       DefaultSweepInterval,
		SandboxBackend: strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_BACKEND")),
		DiskWatchPath:  DefaultDiskWatchPath,
		DiskFreeMin:    DefaultDiskFreeMin,
	}
	if v := os.Getenv(GraceEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Grace = d
		} else {
			log.Printf("doctor: invalid %s %q — using %s", GraceEnv, v, cfg.Grace)
		}
	}
	if v := os.Getenv(SweepEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Interval = d
		} else {
			log.Printf("doctor: invalid %s %q — using %s", SweepEnv, v, cfg.Interval)
		}
	}
	if v := os.Getenv(MaxAutoHealsEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxAutoHeals = n
		} else {
			log.Printf("doctor: invalid %s %q — using %d", MaxAutoHealsEnv, v, heal.DefaultMaxAttempts)
		}
	}
	if v := os.Getenv(OrphanGraceEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.OrphanGrace = d
		} else {
			log.Printf("doctor: invalid %s %q — using %s", OrphanGraceEnv, v, cfg.EffectiveOrphanGrace())
		}
	}
	if v := os.Getenv(NoPRGraceEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.ReadyNoPRGrace = d
		} else {
			log.Printf("doctor: invalid %s %q — using %s", NoPRGraceEnv, v, cfg.EffectiveReadyNoPRGrace())
		}
	}
	if v := os.Getenv(ConnWarnEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.ConnWarnThreshold = n
		} else {
			log.Printf("doctor: invalid %s %q — using %d", ConnWarnEnv, v, DefaultConnWarn)
		}
	}
	if v := os.Getenv(StallGraceEnv); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.StallGrace = d
		} else {
			log.Printf("doctor: invalid %s %q — using %s", StallGraceEnv, v, cfg.EffectiveStallGrace())
		}
	}
	return cfg
}

// UnregisteredAgent is one live agents row with an empty session_id — the
// sweep's only input and the card's snapshot of what the operator needs
// to act.
type UnregisteredAgent struct {
	ID        string
	Handle    string
	Role      string
	Runner    string
	Session   string // tmux session
	Window    string // tmux window id (@N)
	WindowNm  string // window_name (human label)
	CWD       string
	StartedAt time.Time
}

// dedupKey is the card's identity while open: the handle when the row has
// one (the identity every human surface uses), else the raw id (pipeline
// workers carry no handle). Task spec: "dedup por handle enquanto vazio".
func (a UnregisteredAgent) dedupKey() string {
	if a.Handle != "" {
		return a.Handle
	}
	return a.ID
}

// cardClass is what the sweep concluded a live row with an empty
// session_id means. The premise differs per runner family — see the
// package comment for the storm this split closes.
type cardClass int

const (
	// classEnvFailure: hook runner, SessionStart hook never fired — the
	// spawn env (AGENT_ID/DATABASE_URL) never reached the pane.
	classEnvFailure cardClass = iota
	// classPromptUndelivered: hookless runner whose agent_inbox rows show
	// delivery attempts exhausted (status='dead') — the prompt never
	// reached the pane; a sidecar/daemon stall that re-spawning reproduces.
	classPromptUndelivered
	// classPromptedNoSession: hookless runner whose agent_inbox rows show
	// a delivered prompt (status='processed') but no transcript ever
	// appeared — the runner started and produced nothing (bad model,
	// missing API key, crash at first turn).
	classPromptedNoSession
	// classSkip: the row is not cardable. Three reasons share the class:
	// hookless runner with no delivery evidence (pending, mid-retry, or
	// nothing enqueued yet — the delivery machinery owns the wait; carding
	// here is the false-positive class that stormed the heal queue on
	// 07/12); a healer-role row (the healer is the response path — flagging
	// one mints another, the storm loop); or a row with outbox output (a
	// talking agent is not a silent black hole — carding one prescribes a
	// re-spawn that kills a working pane).
	classSkip
)

// classify decides what an empty-session row means for its runner.
// Unknown runner names fall back to the hook premise: the spawn path
// itself falls back to the claude command line when the registry lookup
// fails (agentspawn.ResolveRunnerCmd), so the env-injection card stays
// the honest default.
//
// Two storm guards run BEFORE the runner premise (MAQ-269):
// healer-role rows are never flagged (flagging the remedy mints another
// remedy — the storm loop; a stuck healer is the watchdog's problem),
// and a row that has produced agent_outbox rows is never flagged (the
// card's premise is a SILENT black hole; a talking row's monitor pairing
// is merely lagging).
func classify(a UnregisteredAgent, ev inboxEvidence) cardClass {
	if a.Role == "healer" {
		return classSkip
	}
	if ev.OutboxRows > 0 {
		return classSkip
	}
	r, err := runner.Get(a.Runner)
	if err != nil || r.HasSessionHook() {
		return classEnvFailure
	}
	switch {
	case ev.DeadRows > 0:
		return classPromptUndelivered
	case ev.ProcessedRows > 0:
		return classPromptedNoSession
	default:
		return classSkip
	}
}

// inboxEvidence is the agent_inbox record a hookless empty-session row is
// judged against: the prompt pipeline's own account of what happened to
// everything enqueued for this agent.
type inboxEvidence struct {
	DeadRows      int    // rows whose delivery attempts were exhausted
	ProcessedRows int    // rows delivered into the pane
	DeadAttempts  int    // attempts the worst dead row burned
	LastError     string // newest dead row's last_error ('' when none)
	OutboxRows    int    // rows the agent PRODUCED — outbox vitality (>0: not silent)
}

const evidenceSQL = `
	SELECT count(*) FILTER (WHERE status = 'dead'),
	       count(*) FILTER (WHERE status = 'processed'),
	       COALESCE(max(attempts) FILTER (WHERE status = 'dead'), 0),
	       COALESCE((SELECT last_error FROM agent_inbox
	                 WHERE agent_id = $1 AND status = 'dead'
	                   AND last_error IS NOT NULL
	                 ORDER BY enqueued_at DESC LIMIT 1), ''),
	       (SELECT count(*) FROM agent_outbox ob WHERE ob.agent_id = $1)
	FROM agent_inbox WHERE agent_id = $1`

// inboxEvidenceFor reads one agent's delivery evidence.
func inboxEvidenceFor(ctx context.Context, pool *pgxpool.Pool, agentID string) (inboxEvidence, error) {
	var ev inboxEvidence
	if err := pool.QueryRow(ctx, evidenceSQL, agentID).Scan(
		&ev.DeadRows, &ev.ProcessedRows, &ev.DeadAttempts, &ev.LastError, &ev.OutboxRows); err != nil {
		return ev, fmt.Errorf("doctor: inbox evidence %s: %w", agentID, err)
	}
	return ev, nil
}

// detectSQL: live rows past the grace window whose hook never fired.
const detectSQL = `
SELECT id, COALESCE(handle,''), role, runner_type,
       COALESCE(tmux_session,''), COALESCE(tmux_window,''), COALESCE(window_name,''),
       COALESCE(cwd,''), started_at
FROM agents
WHERE status IN (` + liveStatusSQL + `)
  AND (session_id IS NULL OR session_id = '')
  AND started_at < NOW() - $1::interval
ORDER BY started_at ASC`

// Result is one sweep's tally (for logs and tests).
type Result struct {
	Detected    int   // live rows with empty session past grace
	Opened      int   // cards newly filed this sweep
	Healed      int   // open cards auto-resolved (session filled)
	Gone        int   // open cards auto-resolved (row left the live set)
	Filed       int   // board issues newly created this sweep
	Skipped     int   // detected rows judged healthy-waiting (hookless, no delivery evidence)
	AutoHealed  int   // findings fixed in place by the tier-1 registry (MAQ-273) — no card filed
	Orphans     int   // firecracker orphan run dirs collected this sweep (MAQ-293)
	OrphanBytes int64 // apparent bytes the orphan sweep reclaimed
	// MAQ-321 state-vs-artifact arms (tasksweep.go) — run for every
	// backend, before the firecracker gate.
	TaskDetected int // inviable task states past their grace this sweep
	TaskOpened   int // task cards newly claimed this sweep
	TaskHealed   int // open task cards resolved (premise healed)
	TaskGone     int // open task cards resolved (task row deleted)
	// MAQ-298 low-disk arm.
	DiskOpened int // low-disk cards newly claimed this sweep
	DiskHealed int // low-disk cards auto-resolved (free space recovered)
	// MAQ-372 connection-accounting arm: daemon role connection count and
	// whether it crossed the operator warning threshold this sweep.
	Connections int
	ConnWarn    bool
}

// claimCard inserts the open card; the partial unique index
// operator_cards_open_dedup makes the INSERT the claim — the second
// insert of the same (kind, dedup_key) loses and returns created=false.
// meta embeds the tier-1 auto-heal history into operator_cards.metadata
// when the card escalates past the deterministic budget (MAQ-273).
func claimCard(ctx context.Context, pool *pgxpool.Pool, a UnregisteredAgent, detail string, meta autoHealMeta) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO operator_cards
			(kind, dedup_key, agent_id, agent_handle, tmux_session, tmux_window,
			 window_name, role, runner_type, cwd, detail, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (kind, dedup_key) WHERE status = 'open' DO NOTHING`,
		Kind, a.dedupKey(), a.ID, a.Handle, a.Session, a.Window,
		a.WindowNm, a.Role, a.Runner, a.CWD, detail, meta.json(),
	)
	if err != nil {
		return false, fmt.Errorf("doctor: claim card: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SweepOnce runs one detection pass: claim cards for newly detected rows,
// file board issues for cards that still lack one, and auto-resolve open
// cards whose premise healed. Announcements ride the Pipeline topic (the
// machine's Telegram voice) — an alert that exists only in this log is
// exactly the failure mode ADR-0017 bans.
//
// Firecracker deployments return immediately (empty Result): the hook/env
// premise the detection (and every card's prescribed fix) rests on does
// not hold for VM-backed panes — see the package comment for the MAQ-284
// storm this gate closes. The boot/periodic sweeps share this function,
// so one check covers both.
func SweepOnce(ctx context.Context, pool *pgxpool.Pool, cfg Config) (Result, error) {
	var res Result
	// MAQ-372 connection-accounting arm: always record the footprint; log a
	// breakdown when it crosses the warning threshold. Best-effort.
	if err := sweepConnections(ctx, pool, cfg, &res); err != nil {
		log.Printf("doctor: connection sweep: %v", err)
	}
	// MAQ-298 disk arm: warn before a small temp partition fills and the
	// merge gate dies with ENOSPC. Best-effort — a stat failure must not
	// block the other sweeps.
	if err := sweepDisk(ctx, pool, cfg, &res); err != nil {
		log.Printf("doctor: disk sweep: %v", err)
	}
	// MAQ-321 state-vs-artifact sweep — runs for EVERY backend, before the
	// firecracker gate: tasks and their PR artifacts are host-side state
	// (set-pr, the merge enqueue pass, the review dispatch all run on the
	// host), so the tmux-only premise that disables the session sweep
	// below has no bearing on task cards.
	if err := sweepTasks(ctx, pool, cfg, &res); err != nil {
		return res, err
	}
	if cfg.SandboxBackend == "firecracker" {
		// MAQ-293 firecracker arm: collect orphan run dirs, then return —
		// the session sweep below has no premise here (MAQ-284).
		if cfg.SandboxRunDir == "" {
			log.Printf("doctor: orphan sweep disabled — sandbox run dir unknown (Config.SandboxRunDir unset)")
		} else {
			collected, err := sweepOrphans(cfg.SandboxRunDir, cfg.EffectiveOrphanGrace())
			if err != nil {
				return res, err
			}
			for _, c := range collected {
				log.Printf("doctor: orphan sweep: collected %s from %s (%s reclaimed)",
					strings.Join(c.Files, ", "), c.Dir, humanBytes(c.Bytes))
				res.Orphans++
				res.OrphanBytes += c.Bytes
			}
			if res.Orphans > 0 {
				log.Printf("doctor: orphan sweep: %d orphan run dir(s) cleaned, %s reclaimed in total", res.Orphans, humanBytes(res.OrphanBytes))
			}
		}
		// MAQ-477 agent-bound janitor — every open card whose subject agent
		// left the live set is stale debt, whatever its kind. Agent liveness is
		// host-side state common to all backends, so it runs even where the
		// session sweep below has no premise.
		if err := resolveAgentBoundCards(ctx, pool, cfg, &res); err != nil {
			return res, err
		}
		log.Printf("doctor: sandbox backend firecracker — session binding is the VM mirror's job (monitor VMSource); D5 sweep disabled (a card here would misdiagnose P4 env-withholding as a lost spawn and re-spawning cannot heal it)")
		return res, nil
	}

	rows, err := pool.Query(ctx, detectSQL, cfg.Grace)
	if err != nil {
		return res, fmt.Errorf("doctor: detect: %w", err)
	}
	var detected []UnregisteredAgent
	for rows.Next() {
		var a UnregisteredAgent
		if err := rows.Scan(&a.ID, &a.Handle, &a.Role, &a.Runner,
			&a.Session, &a.Window, &a.WindowNm, &a.CWD, &a.StartedAt); err != nil {
			rows.Close()
			return res, fmt.Errorf("doctor: scan: %w", err)
		}
		detected = append(detected, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("doctor: rows: %w", err)
	}
	res.Detected = len(detected)

	// Claim: one open card per agent (dedup until the card resolves).
	// Hookless runners without delivery evidence are skipped — the pane is
	// legitimately waiting for its prompt, and carding it was the storm
	// class (see package comment).
	//
	// Before the card, the tier-1 seam (MAQ-273): match the finding
	// against the deterministic heal registry. A hit applies the fix in
	// place — outcome logged as evidence, NO card filed; the per-finding
	// attempt counter walks a persistently recurring finding to exactly
	// one escalation card whose metadata embeds the attempt history. A
	// miss (unknown finding) files immediately — tier-1 never blocks
	// tier-2. Nil registry = seam off.
	var opened []detectedCard
	for _, a := range detected {
		ev, err := inboxEvidenceFor(ctx, pool, a.ID)
		if err != nil {
			return res, err
		}
		class := classify(a, ev)
		if class == classSkip {
			res.Skipped++
			continue
		}
		kind := findingKind(class)

		finding := heal.Finding{
			Kind: kind, DedupKey: a.dedupKey(), AgentID: a.ID,
			Handle: a.Handle, Role: a.Role, Runner: a.Runner,
			Evidence: findingEvidence(ev),
		}

		var meta autoHealMeta
		if cfg.Registry != nil {
			if fix, ok := cfg.Registry.Match(kind); ok {
				// The counter is read before anything else: an episode past
				// the budget means this finding already escalated — apply
				// no further fixes (that churn is what the budget exists to
				// stop) and put the history on the card.
				attempts, history, err := heal.AttemptsFor(ctx, pool, kind, finding.DedupKey)
				if err != nil {
					return res, err
				}
				if attempts >= cfg.EffectiveMaxAutoHeals() {
					meta = autoHealMeta{Kind: kind, Fix: fix.ID(), Attempts: attempts, History: history}
					log.Printf("doctor: finding %s/%s past tier-1 budget (%d auto-heals) — escalating to the heal queue with history", kind, finding.DedupKey, attempts)
				} else {
					o, applyErr := fix.Apply(ctx, finding)
					if _, err := heal.RecordAttempt(ctx, pool, finding, fix.ID(), o, applyErr); err != nil {
						return res, err
					}
					res.AutoHealed++
					outcome := o.Detail
					if applyErr != nil {
						outcome = fmt.Sprintf("ERROR: %v", applyErr)
					}
					log.Printf("doctor: tier-1 auto-heal %s applied to finding %s/%s (attempt %d/%d): %s",
						fix.ID(), kind, finding.DedupKey, attempts+1, cfg.EffectiveMaxAutoHeals(), outcome)
					continue // tier-1 owns it this sweep — no card filed
				}
			}
		}

		created, err := claimCard(ctx, pool, a, cardBody(a, class, ev, meta), meta)
		if err != nil {
			return res, err
		}
		if created {
			opened = append(opened, detectedCard{agent: a, class: class, ev: ev, meta: meta})
			res.Opened++
			log.Printf("doctor: agent %q live with empty session_id (%s) — operator card opened (pane %s:%s)",
				a.dedupKey(), class.label(), a.Session, a.Window)
		}
	}

	// Episode hygiene (MAQ-273): a counter whose row stopped being
	// detected is a finished episode — delete it so a later recurrence of
	// the same finding starts fresh instead of escalating on inherited
	// attempts. The key is the ROW, not the class: a requeued row sitting
	// 'pending' classifies as healthy-waiting (skip) while the delivery
	// machinery owns the wait, and a persistent stall dead-letters it
	// again within the minute — erasing the count on skip would loop
	// tier-1 forever without ever escalating, the exact storm the budget
	// exists to stop.
	detectedKeys := map[string]bool{}
	for _, a := range detected {
		detectedKeys[a.dedupKey()] = true
	}
	for _, kind := range findingKinds {
		if n, err := heal.ResetQuiet(ctx, pool, kind, detectedKeys); err != nil {
			return res, err
		} else if n > 0 {
			log.Printf("doctor: tier-1 episodes closed for kind %s (%d counter row(s) reset — finding no longer detected)", kind, n)
		}
	}

	// File: every open card without a board issue — fresh opens and cards
	// whose filing failed on an earlier sweep (the row persists, the retry
	// rides the next sweep).
	if cfg.Filer != nil {
		if err := filePending(ctx, pool, cfg.Filer, opened, &res); err != nil {
			log.Printf("doctor: file pass: %v", err)
		}
	}

	// Announce fresh opens that ended the sweep without a board link (no
	// filer, or filing failed — the failure retries silently next sweep,
	// but the alert itself must ship now).
	filed, err := filedCardRefs(ctx, pool, opened)
	if err != nil {
		return res, err
	}
	for _, c := range opened {
		ref := filed[c.agent.dedupKey()]
		msg := "🚑 operator card" + cardKeyPrefix(ref.key) + cardAnnounce(c.agent, c.class, c.ev)
		if c.meta.Attempts > 0 {
			msg += fmt.Sprintf(" Tier-1 auto-heal (%s) ran %d time(s) without clearing the finding — the card carries the attempt history.", c.meta.Fix, c.meta.Attempts)
		}
		if ref.key != "" {
			msg += fmt.Sprintf(" Filed as %s: %s", ref.key, ref.url)
		}
		pipeline.Notify(ctx, pool, msg)
	}

	// Heal: premise gone — session registered (hook fired late, or the
	// operator bound manually) or the row left the live set. Auto-resolve
	// + best-effort board closure; a healed card lingering open would be
	// its own false alarm.
	if err := resolveHealed(ctx, pool, cfg, &res); err != nil {
		return res, err
	}
	// MAQ-477 agent-bound janitor: after the session sweep so a late-healed
	// session keeps its doctor:healed stamp, then every other agent-bound card
	// kind gets the same agent-gone transition.
	if err := resolveAgentBoundCards(ctx, pool, cfg, &res); err != nil {
		return res, err
	}
	return res, nil
}

// detectedCard pairs a freshly claimed card's agent with the class,
// delivery evidence and tier-1 metadata it was claimed under — the announce
// path needs all of it after the file pass may have stamped the board link.
type detectedCard struct {
	agent UnregisteredAgent
	class cardClass
	ev    inboxEvidence
	meta  autoHealMeta
}

// findingKinds are the tier-1 kinds this sweep produces (the registry's
// routing keys and the attempt counter's partition).
var findingKinds = []string{
	heal.FindingEnvFailure,
	heal.FindingPromptUndelivered,
	heal.FindingPromptedNoSession,
}

// findingKind maps the sweep's card class to its tier-1 finding kind.
func findingKind(c cardClass) string {
	switch c {
	case classPromptUndelivered:
		return heal.FindingPromptUndelivered
	case classPromptedNoSession:
		return heal.FindingPromptedNoSession
	default:
		return heal.FindingEnvFailure
	}
}

// findingEvidence packs the delivery evidence into the finding — a fix
// must derive every action from the finding's own evidence, never guess.
func findingEvidence(ev inboxEvidence) map[string]string {
	return map[string]string{
		"dead_rows":      strconv.Itoa(ev.DeadRows),
		"dead_attempts":  strconv.Itoa(ev.DeadAttempts),
		"processed_rows": strconv.Itoa(ev.ProcessedRows),
		"last_error":     ev.LastError,
		"outbox_rows":    strconv.Itoa(ev.OutboxRows),
	}
}

// autoHealMeta is the tier-1 history embedded in an escalation card's
// operator_cards.metadata (under the "auto_heal" key) and rendered into
// the card body — the spawned healer starts from this history instead of
// blind retry 0 (MAQ-273).
type autoHealMeta struct {
	Kind     string         `json:"kind"`
	Fix      string         `json:"fix,omitempty"`
	Attempts int            `json:"attempts"`
	History  []heal.Attempt `json:"history,omitempty"`
}

// json renders the metadata column value; a card that never saw tier-1
// stores {}.
func (m autoHealMeta) json() []byte {
	if m.Kind == "" && m.Attempts == 0 {
		return []byte("{}")
	}
	b, err := json.Marshal(map[string]autoHealMeta{"auto_heal": m})
	if err != nil {
		return []byte("{}")
	}
	return b
}

// filedRef pairs the announce loop with what the file pass wrote: per dedup
// key, the board issue key/url of cards opened AND filed this sweep.
type filedRef struct {
	key string
	url string
}

func filedCardRefs(ctx context.Context, pool *pgxpool.Pool, opened []detectedCard) (map[string]filedRef, error) {
	out := map[string]filedRef{}
	if len(opened) == 0 {
		return out, nil
	}
	for _, c := range opened {
		var key, url *string
		if err := pool.QueryRow(ctx, `
			SELECT issue_key, issue_url FROM operator_cards
			WHERE kind = $1 AND dedup_key = $2 AND status = 'open'`,
			Kind, c.agent.dedupKey()).Scan(&key, &url); err != nil {
			return nil, fmt.Errorf("doctor: re-read card: %w", err)
		}
		if key != nil {
			out[c.agent.dedupKey()] = filedRef{key: *key, url: deref(url)}
		}
	}
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// filePending files every open kind-card that lacks a board issue. Announce
// rules: a card opened this sweep is announced by SweepOnce's caller path
// (with the link when the file pass landed it); a card from an EARLIER
// sweep that only now got filed announces the link alone — the retry path
// must not stay silent either.
func filePending(ctx context.Context, pool *pgxpool.Pool, filer Filer, openedThisSweep []detectedCard, res *Result) error {
	rows, err := pool.Query(ctx, `
		SELECT id, dedup_key, agent_id, agent_handle, tmux_session, tmux_window, window_name, runner_type, detail
		FROM operator_cards
		WHERE kind = $1 AND status = 'open' AND issue_id IS NULL
		ORDER BY created_at ASC`, Kind)
	if err != nil {
		return fmt.Errorf("doctor: pending cards: %w", err)
	}
	type pending struct {
		id            int64
		dedupKey      string
		agentID       string
		handle        string
		session       string
		window        string
		windowName    string
		runner        string
		detail        string
		openedThisRun bool
	}
	var cards []pending
	for rows.Next() {
		var c pending
		if err := rows.Scan(&c.id, &c.dedupKey, &c.agentID, &c.handle, &c.session, &c.window, &c.windowName, &c.runner, &c.detail); err != nil {
			rows.Close()
			return fmt.Errorf("doctor: scan pending: %w", err)
		}
		cards = append(cards, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("doctor: rows pending: %w", err)
	}

	thisRun := map[string]bool{}
	for _, c := range openedThisSweep {
		thisRun[c.agent.dedupKey()] = true
	}

	for _, c := range cards {
		// The filing title re-derives the class from CURRENT evidence (the
		// card row stores the claim-time snapshot, not the class): a card
		// opened while delivery was failing and re-titled at filing when the
		// evidence says otherwise beats a stale headline on the board.
		a := UnregisteredAgent{
			ID: c.agentID, Handle: c.handle, Runner: c.runner,
			Session: c.session, Window: c.window, WindowNm: c.windowName,
		}
		ev, err := inboxEvidenceFor(ctx, pool, c.agentID)
		if err != nil {
			return err
		}
		title := cardTitle(a, classify(a, ev))
		issueID, issueKey, issueURL, err := filer.FileCard(ctx, title, c.detail)
		if err != nil {
			// Best-effort: the card row stays issue-less and retries next
			// sweep; the local alert already shipped at claim time.
			log.Printf("doctor: file card %q: %v (retries next sweep)", c.dedupKey, err)
			continue
		}
		if _, err := pool.Exec(ctx, `
			UPDATE operator_cards SET issue_id = $2, issue_key = $3, issue_url = $4
			WHERE id = $1`, c.id, issueID, issueKey, issueURL); err != nil {
			return fmt.Errorf("doctor: stamp card %q: %w", c.dedupKey, err)
		}
		res.Filed++
		log.Printf("doctor: card %q filed as %s (%s)", c.dedupKey, issueKey, issueURL)
		if !thisRun[c.dedupKey] {
			// Opened on an earlier sweep, filed only now — announce the
			// board copy; the open itself was already announced.
			pipeline.Notifyf(ctx, pool, "📎 Operator card filed — %s: agent %q (pane %s:%s) — %s",
				issueKey, c.dedupKey, c.session, c.window, issueURL)
		}
	}
	return nil
}

// resolveHealed closes open cards whose premise stopped holding, in two
// arms:
//   - healed: the agent's session_id registered (hook fired late, operator
//     bound manually) — the black hole closed itself;
//   - gone: the row left the live set (dead/stopped/archived) or vanished —
//     a dead row's empty session is not a live failure.
//
// Board closure is best-effort: the row is the system of record.
func resolveHealed(ctx context.Context, pool *pgxpool.Pool, cfg Config, res *Result) error {
	for _, arm := range []struct {
		why   string
		sql   string
		tally *int
	}{
		{
			why: resolvedHealed,
			sql: `
				UPDATE operator_cards oc
				SET    status = 'resolved', resolved_by = $2, resolved_at = NOW()
				FROM   agents a
				WHERE  oc.kind = $1 AND oc.status = 'open'
				  AND  a.id = oc.agent_id
				  AND  a.session_id IS NOT NULL AND a.session_id <> ''
				RETURNING oc.id, oc.agent_handle, oc.dedup_key, oc.issue_id`,
			tally: &res.Healed,
		},
		{
			why: resolvedGone,
			sql: `
				UPDATE operator_cards oc
				SET    status = 'resolved', resolved_by = $2, resolved_at = NOW()
				WHERE  oc.kind = $1 AND oc.status = 'open'
				  AND  NOT EXISTS (
				        SELECT 1 FROM agents a
				        WHERE a.id = oc.agent_id
				          AND a.status IN (` + liveStatusSQL + `))
				RETURNING oc.id, oc.agent_handle, oc.dedup_key, oc.issue_id`,
			tally: &res.Gone,
		},
	} {
		rows, err := pool.Query(ctx, arm.sql, Kind, arm.why)
		if err != nil {
			return fmt.Errorf("doctor: resolve %s: %w", arm.why, err)
		}
		type closed struct {
			id       int64
			handle   string
			dedupKey string
			issueID  *string
		}
		var closedRows []closed
		for rows.Next() {
			var c closed
			if err := rows.Scan(&c.id, &c.handle, &c.dedupKey, &c.issueID); err != nil {
				rows.Close()
				return fmt.Errorf("doctor: scan resolved: %w", err)
			}
			closedRows = append(closedRows, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("doctor: rows resolved: %w", err)
		}
		*arm.tally += len(closedRows)
		for _, c := range closedRows {
			log.Printf("doctor: card %q resolved (%s)", c.dedupKey, arm.why)
			who := "the agent"
			if c.handle != "" {
				who = fmt.Sprintf("agent %q", c.handle)
			}
			if arm.why == resolvedHealed {
				pipeline.Notifyf(ctx, pool, "✅ Operator card resolved — %s registered a runner session — the doctor card closed itself.", who)
			} else {
				pipeline.Notifyf(ctx, pool, "✅ Operator card resolved — %s left the live set — the doctor card closed itself.", who)
			}
			if cfg.Filer != nil && c.issueID != nil && *c.issueID != "" {
				if err := cfg.Filer.CloseCard(ctx, *c.issueID); err != nil {
					log.Printf("doctor: close board card %s: %v (card row already resolved; board copy stays open)", *c.issueID, err)
				} else {
					log.Printf("doctor: board card %s closed (%s)", *c.issueID, arm.why)
				}
			}
		}
	}
	return nil
}

// Run sweeps once, then on cfg.Interval until ctx dies. Tick errors are
// logged and the loop continues; the boot sweep is the caller's
// SweepOnce (same function) so startup failure surfaces before Run.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) {
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultSweepInterval
	}
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := SweepOnce(ctx, pool, cfg); err != nil {
				log.Printf("doctor: sweep: %v", err)
			}
		}
	}
}

// ---- card rendering --------------------------------------------------------

// label is the short human tag for the class, used in sweep logs.
func (c cardClass) label() string {
	switch c {
	case classPromptUndelivered:
		return "undelivered prompt"
	case classPromptedNoSession:
		return "no session after prompt"
	default:
		return "empty session_id"
	}
}

// pane renders the session:window pair, with a fallback for an unbound
// window (a live row can legitimately carry ” while the window opens).
func pane(session, window string) string {
	if window == "" {
		window = "(unbound)"
	}
	return session + ":" + window
}

// cardTitle renders the board headline. AC 3: the card names the agent and
// its pane. Hookless classes name the runner and the ACTUAL failure — the
// 07/12 storm shipped thirteen identically-titled env-injection cards
// whose diagnosis contradicted what happened (a stalled prompt pipeline).
func cardTitle(a UnregisteredAgent, class cardClass) string {
	p := pane(a.Session, a.Window)
	switch class {
	case classPromptUndelivered:
		return fmt.Sprintf("Doctor: %s agent live with undelivered prompt (pane %s)", a.Runner, p)
	case classPromptedNoSession:
		return fmt.Sprintf("Doctor: %s agent never started a session after its prompt (pane %s)", a.Runner, p)
	default:
		if a.Handle != "" {
			return fmt.Sprintf("Doctor: agent %q live with empty session_id (pane %s:%s)", a.Handle, a.Session, a.Window)
		}
		return fmt.Sprintf("Doctor: live agent with empty session_id (pane %s:%s)", a.Session, a.Window)
	}
}

// pipelineMintRe matches the pipeline worker id shape: <role>-<taskUUID>[-rN].
// healer is a first-class mint (MAQ-221 heal queue): taskscheduler spawns
// healers through the same SpawnFresh chain as every other worker, so
// leaving the role out made cards for pipeline-minted healers claim the
// row was "launched outside" the sanctioned paths (MAQ-286 shipped that
// misdiagnosis; the 07/12 storm carded healers with it).
var pipelineMintRe = regexp.MustCompile(`^(?:implementor|reviewer|fixer|merger|healer)-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(?:-r\d+)?$`)

// tier3Re matches the tier-3 topic agent id shape: t-<chatID>-<threadID>.
var tier3Re = regexp.MustCompile(`^t--?\d+-\d+$`)

// expectedSpawn infers the sanctioned spawn path that SHOULD have produced
// this row (AC 3: the card states the expected spawn path). The inference
// is best-effort by id shape — a manual pane launch matches nothing, which
// is itself the finding.
func expectedSpawn(a UnregisteredAgent) string {
	switch {
	case pipelineMintRe.MatchString(a.ID):
		return "pipeline worker spawn (internal/pipeline dispatch/heal queue → taskscheduler → agentspawn.SpawnFresh — AGENT_ID/DATABASE_URL injected)"
	case tier3Re.MatchString(a.ID):
		return "tier-3 topic spawn (cmd/maquinista/spawn_topic_agent.go — AGENT_ID/DATABASE_URL injected)"
	case a.Role == "user":
		return "agent CLI spawn (internal/agent/agent.go bootstrap exports) or Telegram tier-3 topic spawn (internal/bot/minuano_commands.go) — both inject AGENT_ID/DATABASE_URL"
	default:
		return "one of the sanctioned spawn paths (agentspawn.Spawn / agent CLI bootstrap / tier-3 topic spawn) — all inject AGENT_ID/DATABASE_URL; this row was launched outside them"
	}
}

// cardBody renders the operator card body (stored on the row, filed to the
// board). AC 3: handle, pane/window, expected spawn path — plus the class
// diagnosis and fix, since the card is a human action, not an alarm. An
// escalated card (meta.Attempts > 0, MAQ-273) also carries the tier-1
// auto-heal history: the healer starts from evidence, not blind retry 0.
func cardBody(a UnregisteredAgent, class cardClass, ev inboxEvidence, meta autoHealMeta) string {
	handle := a.Handle
	if handle == "" {
		handle = "(none)"
	}
	windowNm := a.WindowNm
	if windowNm == "" {
		windowNm = "(none)"
	}
	cwd := a.CWD
	if cwd == "" {
		cwd = "(unknown)"
	}

	var diagnosis, action string
	switch class {
	case classPromptUndelivered:
		last := ev.LastError
		if last == "" {
			last = "(no error recorded)"
		}
		diagnosis = fmt.Sprintf("A live agents row exists, but its prompt never arrived: the agent's `agent_inbox` rows record %d row(s) with delivery attempts exhausted (`status='dead'`, worst %d attempts, last error: %s). For a hookless runner like %s there is no SessionStart hook to fail — the monitor binds `agents.session_id` by scanning the runner's transcript store, and the transcript only exists once the first prompt reaches the pane. This is a stalled prompt pipeline (sidecar/daemon delivery failure), not env injection — and re-spawning the agent reproduces the stall (07/12: every re-spawn during the stall produced a fresh identical card, MAQ-269…MAQ-281).", ev.DeadRows, ev.DeadAttempts, last, a.Runner)
		action = "repair the daemon's prompt delivery (check the sidecar/daemon; a daemon restart restored delivery in the 07/12 incident) and let the prompt re-deliver. Re-spawning the agent alone is NOT the fix."
	case classPromptedNoSession:
		diagnosis = fmt.Sprintf("A live agents row exists whose prompt was delivered (`agent_inbox` shows %d processed row(s) — the sidecar typed it into the pane), but no transcript ever appeared in the runner's session store, so the monitor cannot bind `agents.session_id`. The runner started and produced nothing: bad model id, missing API key, or a crash at first turn.", ev.ProcessedRows)
		action = "inspect the pane content and the runner's session store (cwd-slug dir under the session root) for the startup error, and fix the runner config. Re-spawning without fixing the config reproduces the failure."
	default:
		diagnosis = "A live agents row exists, but `agents.session_id` is empty: the runner hook (`hook/hook.go`) never fired because AGENT_ID/DATABASE_URL never reached this pane's env. The monitor cannot locate a transcript for this agent — zero outbox rows, zero errors anywhere. Silent spawn failure (ADR-0018 §Context 2; P0 A2A incident 06/12/2026)."
		action = "re-spawn the agent through the sanctioned path (env injected), or bind the session manually."
	}

	return fmt.Sprintf(`**ADR-0017 operator card — filed automatically by the daemon doctor (ADR-0018 D5, %s).**

%s

- **agent**: %s (id %s, role %s, runner %s)
- **pane/window**: %s (window_name %s)
- **cwd**: %s
- **started_at**: %s
- **expected spawn path**: %s

**Action (human):** %s The card auto-resolves when session_id registers or the row leaves the live set.

**Doctor must NOT auto-repair this** — binding another spawn's state by hand is exactly the one-off the state machine bans.%s`,
		class.label(), diagnosis, handle, a.ID, a.Role, a.Runner,
		pane(a.Session, a.Window), windowNm, cwd,
		a.StartedAt.Format(time.RFC3339), expectedSpawn(a), action, meta.section())
}

// section renders the tier-1 auto-heal history for an escalated card —
// empty for cards that never went through the registry.
func (m autoHealMeta) section() string {
	if m.Attempts == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n**Tier-1 auto-heal (MAQ-273):** the doctor applied `%s` %d time(s) without clearing the finding:\n", m.Fix, m.Attempts)
	for _, at := range m.History {
		fmt.Fprintf(&b, "- %s — %s — %s\n", at.At.Format(time.RFC3339), at.Fix, at.Outcome)
	}
	b.WriteString("\nThe finding recurred past the tier-1 budget (MAQUINISTA_DOCTOR_MAX_AUTO_HEALS, default 3); this history is your starting point — do not blind-retry the same fix from 0.")
	return b.String()
}

// cardAnnounce renders the Pipeline-topic sentence for a fresh card — the
// part after the "🚑 operator card[ KEY]" prefix.
func cardAnnounce(a UnregisteredAgent, class cardClass, ev inboxEvidence) string {
	p := pane(a.Session, a.Window)
	switch class {
	case classPromptUndelivered:
		last := ev.LastError
		if last == "" {
			last = "(no error recorded)"
		}
		return fmt.Sprintf(": %s agent %q is live in pane %s but its prompt never arrived — the inbox row exhausted %d delivery attempts (last error %s). The daemon's prompt delivery stalled (sidecar), not the spawn env; re-spawning reproduces the stall. Fix delivery (daemon restart), the prompt re-runs, the card auto-resolves.",
			a.Runner, a.dedupKey(), p, ev.DeadAttempts, last)
	case classPromptedNoSession:
		return fmt.Sprintf(": %s agent %q is live in pane %s and received its prompt, but never started a session (no transcript in its session store) — runner startup failure (bad model / missing API key / crash). Inspect the pane; the card auto-resolves when a session registers.",
			a.Runner, a.dedupKey(), p)
	default:
		return fmt.Sprintf(": agent %q is live in pane %s with an empty session_id — the runner hook never fired (no AGENT_ID/DATABASE_URL in that pane), so the monitor cannot find its transcript: zero outbox, zero errors. Fix: re-spawn via a sanctioned path or bind the session manually.",
			a.dedupKey(), p)
	}
}

// cardKeyPrefix renders "🚑 operator card" vs "🚑 operator card MAQ-77"
// without a dangling separator.
func cardKeyPrefix(key string) string {
	if key == "" {
		return ""
	}
	return " " + key
}

// humanBytes renders a byte count for sweep logs: the largest unit that
// keeps the number >= 1, one decimal (integer below 10, matching the
// disk-space register operators read: df -h).
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	denom, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 3; m /= unit {
		denom *= unit
		exp++
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	if n/denom < 10 {
		return fmt.Sprintf("%.1f%s", float64(n)/float64(denom), units[exp])
	}
	return fmt.Sprintf("%d%s", n/denom, units[exp])
}
