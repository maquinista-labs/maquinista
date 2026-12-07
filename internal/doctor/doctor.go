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
package doctor

import (
	"context"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// Kind marks cards this doctor files. The operator_cards table carries
// cards from several producers (ADR-0017 watcher legs land later); every
// query here filters on this kind so the doctor never touches foreign
// cards.
const Kind = "doctor_unregistered_session"

// liveStatusSQL is the canonical live set (same as
// internal/taskscheduler liveAgentStatusSQL): a row outside it is not
// running, and a dead row's empty session is not a live failure.
const liveStatusSQL = `'running','idle','working','spawning'`

// DefaultGrace covers the runner's startup window: a freshly spawned pane
// fires its SessionStart hook within seconds; flagging before that would
// file false cards on every healthy spawn.
const DefaultGrace = 3 * time.Minute

// DefaultSweepInterval — the incident class this closes was measured in
// hours of silence; five minutes bounds the blind window comfortably.
const DefaultSweepInterval = 5 * time.Minute

const (
	GraceEnv = "MAQUINISTA_DOCTOR_GRACE"
	SweepEnv = "MAQUINISTA_DOCTOR_SWEEP"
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
	// Grace skips rows younger than this — the hook's startup window.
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
}

// ConfigFromEnv reads the operator knobs; zero values become the defaults.
func ConfigFromEnv() Config {
	cfg := Config{
		Grace:          DefaultGrace,
		Interval:       DefaultSweepInterval,
		SandboxBackend: strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_BACKEND")),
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
	Detected int // live rows with empty session past grace
	Opened   int // cards newly filed this sweep
	Healed   int // open cards auto-resolved (session filled)
	Gone     int // open cards auto-resolved (row left the live set)
	Filed    int // board issues newly created this sweep
}

// claimCard inserts the open card; the partial unique index
// operator_cards_open_dedup makes the INSERT the claim — the second
// insert of the same (kind, dedup_key) loses and returns created=false.
func claimCard(ctx context.Context, pool *pgxpool.Pool, a UnregisteredAgent, detail string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO operator_cards
			(kind, dedup_key, agent_id, agent_handle, tmux_session, tmux_window,
			 window_name, role, runner_type, cwd, detail)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (kind, dedup_key) WHERE status = 'open' DO NOTHING`,
		Kind, a.dedupKey(), a.ID, a.Handle, a.Session, a.Window,
		a.WindowNm, a.Role, a.Runner, a.CWD, detail,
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
	if cfg.SandboxBackend == "firecracker" {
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
	var opened []UnregisteredAgent
	for _, a := range detected {
		created, err := claimCard(ctx, pool, a, cardBody(a))
		if err != nil {
			return res, err
		}
		if created {
			opened = append(opened, a)
			res.Opened++
			log.Printf("doctor: agent %q live with empty session_id — operator card opened (pane %s:%s)",
				a.dedupKey(), a.Session, a.Window)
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
	for _, a := range opened {
		ref := filed[a.dedupKey()]
		tail := ""
		if ref.key != "" {
			tail = fmt.Sprintf(" Filed as %s: %s", ref.key, ref.url)
		}
		pipeline.Notifyf(ctx, pool,
			"🚑 operator card%s: agent %q is live in pane %s:%s with an empty session_id — the runner hook never fired (no AGENT_ID/DATABASE_URL in that pane), so the monitor cannot find its transcript: zero outbox, zero errors. Fix: re-spawn via a sanctioned path or bind the session manually.%s",
			cardKeyPrefix(ref.key), a.dedupKey(), a.Session, a.Window, tail)
	}

	// Heal: premise gone — session registered (hook fired late, or the
	// operator bound manually) or the row left the live set. Auto-resolve
	// + best-effort board closure; a healed card lingering open would be
	// its own false alarm.
	if err := resolveHealed(ctx, pool, cfg, &res); err != nil {
		return res, err
	}
	return res, nil
}

// filedRef pairs the announce loop with what the file pass wrote: per dedup
// key, the board issue key/url of cards opened AND filed this sweep.
type filedRef struct {
	key string
	url string
}

func filedCardRefs(ctx context.Context, pool *pgxpool.Pool, opened []UnregisteredAgent) (map[string]filedRef, error) {
	out := map[string]filedRef{}
	if len(opened) == 0 {
		return out, nil
	}
	for _, a := range opened {
		var key, url *string
		if err := pool.QueryRow(ctx, `
			SELECT issue_key, issue_url FROM operator_cards
			WHERE kind = $1 AND dedup_key = $2 AND status = 'open'`,
			Kind, a.dedupKey()).Scan(&key, &url); err != nil {
			return nil, fmt.Errorf("doctor: re-read card: %w", err)
		}
		if key != nil {
			out[a.dedupKey()] = filedRef{key: *key, url: deref(url)}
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
func filePending(ctx context.Context, pool *pgxpool.Pool, filer Filer, openedThisSweep []UnregisteredAgent, res *Result) error {
	rows, err := pool.Query(ctx, `
		SELECT id, dedup_key, agent_handle, tmux_session, tmux_window, window_name, detail
		FROM operator_cards
		WHERE kind = $1 AND status = 'open' AND issue_id IS NULL
		ORDER BY created_at ASC`, Kind)
	if err != nil {
		return fmt.Errorf("doctor: pending cards: %w", err)
	}
	type pending struct {
		id            int64
		dedupKey      string
		handle        string
		session       string
		window        string
		windowName    string
		detail        string
		openedThisRun bool
	}
	var cards []pending
	for rows.Next() {
		var c pending
		if err := rows.Scan(&c.id, &c.dedupKey, &c.handle, &c.session, &c.window, &c.windowName, &c.detail); err != nil {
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
	for _, a := range openedThisSweep {
		thisRun[a.dedupKey()] = true
	}

	for _, c := range cards {
		title := cardTitle(c.handle, c.session, c.window)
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
			pipeline.Notifyf(ctx, pool, "📎 operator card %s filed for agent %q (pane %s:%s): %s",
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
				pipeline.Notifyf(ctx, pool, "✅ operator card resolved: %s registered a runner session — the doctor card closed itself.", who)
			} else {
				pipeline.Notifyf(ctx, pool, "✅ operator card resolved: %s left the live set — the doctor card closed itself.", who)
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

// cardTitle renders the board headline. AC 3: the card names the agent and
// its pane.
func cardTitle(handle, session, window string) string {
	who := handle
	if who == "" {
		return fmt.Sprintf("Doctor: live agent with empty session_id (pane %s:%s)", session, window)
	}
	return fmt.Sprintf("Doctor: agent %q live with empty session_id (pane %s:%s)", who, session, window)
}

// pipelineMintRe matches the pipeline worker id shape: <role>-<taskUUID>[-rN].
// healer is a first-class mint (MAQ-221 heal queue) — leaving it out made
// cards for pipeline-minted healers claim the row was "launched outside"
// the sanctioned paths, which is exactly the misdiagnosis MAQ-286 shipped
// with.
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
		return "pipeline review dispatch (internal/pipeline/dispatch.go → agentspawn — AGENT_ID/DATABASE_URL injected)"
	case tier3Re.MatchString(a.ID):
		return "tier-3 topic spawn (cmd/maquinista/spawn_topic_agent.go — AGENT_ID/DATABASE_URL injected)"
	case a.Role == "user":
		return "agent CLI spawn (internal/agent/agent.go bootstrap exports) or Telegram tier-3 topic spawn (internal/bot/minuano_commands.go) — both inject AGENT_ID/DATABASE_URL"
	default:
		return "one of the sanctioned spawn paths (agentspawn.Spawn / agent CLI bootstrap / tier-3 topic spawn) — all inject AGENT_ID/DATABASE_URL; this row was launched outside them"
	}
}

// cardBody renders the operator card body (stored on the row, filed to the
// board). AC 3: handle, pane/window, expected spawn path — plus the fix,
// since the card is a human action, not an alarm.
func cardBody(a UnregisteredAgent) string {
	handle := a.Handle
	if handle == "" {
		handle = "(none)"
	}
	window := a.Window
	if window == "" {
		window = "(unbound)"
	}
	windowNm := a.WindowNm
	if windowNm == "" {
		windowNm = "(none)"
	}
	cwd := a.CWD
	if cwd == "" {
		cwd = "(unknown)"
	}
	return fmt.Sprintf(`**ADR-0017 operator card — filed automatically by the daemon doctor (ADR-0018 D5).**

A live agents row exists, but `+"`agents.session_id`"+` is empty: the runner hook (`+"`hook/hook.go`"+`) never fired because AGENT_ID/DATABASE_URL never reached this pane's env. The monitor cannot locate a transcript for this agent — zero outbox rows, zero errors anywhere. Silent spawn failure (ADR-0018 §Context 2; P0 A2A incident 06/12/2026).

- **agent**: %s (id %s, role %s, runner %s)
- **pane/window**: %s:%s (window_name %s)
- **cwd**: %s
- **started_at**: %s
- **expected spawn path**: %s

**Action (human):** re-spawn the agent through the sanctioned path (env injected), or bind the session manually. The card auto-resolves when session_id registers or the row leaves the live set.

**Doctor must NOT auto-repair this** — binding another spawn's state by hand is exactly the one-off the state machine bans.`,
		handle, a.ID, a.Role, a.Runner, a.Session, window, windowNm, cwd,
		a.StartedAt.Format(time.RFC3339), expectedSpawn(a))
}

// cardKeyPrefix renders "🚑 operator card" vs "🚑 operator card MAQ-77"
// without a dangling separator.
func cardKeyPrefix(key string) string {
	if key == "" {
		return ""
	}
	return " " + key
}
