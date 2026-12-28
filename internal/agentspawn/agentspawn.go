// Package agentspawn provides primitives for spawning fresh agent sessions.
// It extracts ResolveRunnerCmd and WaitForReady from cmd/maquinista (package
// main) so other packages (e.g. the scheduler dispatcher) can reuse them
// without an import cycle, and provides SpawnFresh for job-spawned and
// pipeline agents (MAQ-289). SpawnFresh routes through the sandbox provider
// when handed one: a firecracker fleet backend mirrors the reconcile
// respawn semantics (guest runner profile, guest cwd, no tmux readiness,
// transcript mirror), while roles that need host resources stay tmux-native
// (ADR-0021's host-bound pin).
package agentspawn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/envmanifest"
	"github.com/maquinista-labs/maquinista/internal/memory"
	"github.com/maquinista-labs/maquinista/internal/monitor"
	"github.com/maquinista-labs/maquinista/internal/runner"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/sandbox/gitrelay"
	"github.com/maquinista-labs/maquinista/internal/soul"
	"github.com/maquinista-labs/maquinista/internal/tmux"
)

// AgentSpawner is implemented by sidecar.Manager; it starts the per-agent
// inbox goroutine for a newly-created agent.
type AgentSpawner interface {
	Spawn(agentID string)
}

// pipelineTaskScopedRoles are the roles whose whole lifecycle is keyed on
// agents.task_id: the dispatch verdict/fixer/watchdog legs and the merger
// passes all JOIN tasks ON agents.task_id (MAQ-41). A row with a NULL
// binding is invisible to every completion leg — the turn's end can never
// be processed and the state machine wedges silently. SpawnFresh refuses
// to mint such a row and explicitly repairs a pre-existing NULL one.
var pipelineTaskScopedRoles = map[string]bool{
	"implementor": true,
	"reviewer":    true,
	"fixer":       true,
	"merger":      true,
}

// FreshParams holds the inputs for SpawnFresh.
type FreshParams struct {
	// AgentID is the pre-generated agent identifier (caller's responsibility).
	AgentID string
	// CWD is the working directory for the new agent's tmux pane.
	CWD string
	// SoulTemplateID is the soul template to clone for this agent.
	SoulTemplateID string
	// RunnerType overrides cfg.DefaultRunner when non-empty.
	RunnerType string
	// Role sets agents.role (default "user"). Review dispatch (EX-03) uses
	// "reviewer"; the unique-live-per-task index (migration 011) applies.
	Role string
	// TaskID binds the agent to a tasks row (NULL when empty). Pipeline
	// roles (MAQ-41) reject empty: their completion legs all JOIN
	// agents.task_id, so a NULL binding makes the turn unprocessable.
	TaskID string
	// ModelOverride, when non-empty, is injected into the pane environment as
	// MAQUINISTA_PI_MODEL — the pi runner's per-instance resolution chain
	// (instance > env > default) picks it up; other runners ignore it.
	ModelOverride string
	// Prov is the daemon's sandbox provider (cmd_start.sandboxProvider). When
	// the fleet backend can host the role (see GuestCapableRoles), SpawnFresh
	// boots the session through it — firecracker semantics mirror reconcile
	// respawnAgent: guest runner profile (cmd=""), guest cwd, no tmux
	// readiness wait, transcript mirror. Every other combination keeps the
	// tmux-native path. Nil preserves the legacy behavior for callers that
	// have no provider (tests, CLI one-shots).
	Prov sandbox.Provider
	// RegisterWindowRunner, when set, is called with the instance id after a
	// successful VM spawn so the monitor's window→runner map learns "vm" —
	// the transcript sources own windows by runner mapping, and an unregistered
	// VM window is skipped by every source: the mirror grows, no transcript
	// entry ever reaches the outbox, the round starves (observed live on the
	// p5gate box proof 09/12 — the reviewer finished INSIDE the VM while the
	// host saw nothing). Reconcile adoption does the same mapping on restart
	// (adoptLiveAgent); this is the fresh-spawn half. The daemon wires its
	// bot state here; nil (tests, CLI one-shots) skips registration.
	RegisterWindowRunner func(windowID string)
}

// GuestCapableRoles names the roles that may run inside a sandbox VM.
//
// ADR-0021's default-deny pin, amended by MAQ-304 (P5 cutover): reviewer
// (MAQ-301, read-only stage snapshot, VERDICT parsed host-side from the
// transcript mirror) PLUS the write-back trio — implementor, fixer, merger
// — whose unblock conditions all landed:
//
//  1. Credential wall  → the credentialed git relay (MAQ-302): guest git
//     fetches/pushes http://git.relay/<org>/<repo>.git through the egress
//     channel; the host injects the token, the guest holds nothing.
//  2. Completion wall  → the vsock completion channel (MAQ-303): the
//     rootfs `maquinista-done` shim envelopes to CID 2 port 5005; the
//     guarded transition (db.MarkDone) stays host-side; `--pr-create`
//     queues the durable guest_open_pr intent the drainer executes with
//     the host-held gh token.
//  3. Proof wall       → MAQ-492 bakes the proof toolchain (go/make/
//     python3/psql): the guest runs the repo's named proofs itself instead
//     of substituting structural checks. The host still re-runs the gates
//     on the pushed tree (reviewer round + merge queue quality gate), so
//     the proof seam did not weaken. MAQ-351's jq/ripgrep probes stay.
//  4. Staging+write-back → stage-in (MAQ-301) for the worktree plus the
//     MAQ-304 write-back family: RW roles stage a REAL-SHA thin pack and
//     push through the relay; the next leg stages the authoritative tip
//     (origin/<branch> when guest pushes are ahead of the worktree).
//
// A write-back role (see stage.go guestWritebackRoles) additionally
// REQUIRES its git seam armed at spawn — a write-back guest without the
// relay is a half-capable VM (spawn refuses, loud).
//
// Adding a role here requires its unblock conditions landed AND the guest
// bootstrap that consumes /stage (scripts/mkrootfs.sh rc.sandbox) baked
// into the deployed rootfs — an image without the rc.sandbox stage-in
// block would boot guest reviewers into an empty /work.
//
// The map stays the cutover seam: a new entry flips that role's spawns to
// the provider branch with no call-site change. Default-deny, like the
// egress allowlist: a new role is host-bound until proven otherwise.
// healer stays host-bound (scheduler-spawned, repo checkout + gh + DB
// completion verbs); arbiter stays host-bound pending its own proof.
var GuestCapableRoles = map[string]bool{
	"reviewer":    true,
	"implementor": true,
	"fixer":       true,
	"merger":      true,
}

// backendFor resolves the substrate a SpawnFresh session runs on: nil means
// the tmux-native path (internal/tmux window), non-nil means a sandbox
// provider spawn. The fleet backend decides only where new panes are minted
// (MAQ-288); the role decides whether the session may leave the host at all.
func backendFor(role string, prov sandbox.Provider) sandbox.Provider {
	if prov == nil || prov.Backend() == "tmux" {
		return nil
	}
	if !GuestCapableRoles[role] {
		log.Printf("agentspawn: role %q is host-bound (task worktree + DB completion verbs; ADR-0021) — spawning tmux-native despite sandbox backend %q",
			role, prov.Backend())
		return nil
	}
	return prov
}

// guestModelRules maps a pi provider prefix to the egress rule a guest
// session needs to reach its model. mkrootfs bakes openrouter as the box's
// default provider and deepseek/deepseek-v4.1-flash-1017 as its model
// (11/12; the zai entry stays for the recharge switch) — so an empty
// MAQUINISTA_PI_MODEL means OPENROUTER,
// and the api-key convention follows the same egress cred refs the proxy
// injects host-side (MAQUINISTA_EGRESS_CRED_<REF>). The p5gate box proof
// exposed the gap: egress rules are per agent id with an FK to agents and
// NOTHING seeded the model rule on spawn — every guest pipeline leg would
// boot, never reach its model, and starve into the freeze watchdog. Seeding
// is part of the spawn now, default-deny like everything egress: a provider
// with no entry REFUSES the spawn loudly rather than booting a guest that
// cannot speak.
//
// deepseek is an ALIAS, not a separate provider: pi resolves a bare
// "deepseek/<model>" through the openrouter endpoint (same host, same key —
// verified on the box with `pi --model deepseek/...` and `--model
// openrouter/deepseek/...`, both authenticated by OPENROUTER_API_KEY). It
// needs its own map entry because MAQUINISTA_PI_MODEL on the box is
// deepseek/deepseek-v4.1-flash-1017 and ensure_agent derives the prefix
// from it (11/12: the missing entry refused every guest spawn in a loop,
// r88..r99 in one second).
var guestModelRules = map[string]guestModelRule{
	"openrouter": {host: "openrouter.ai", credRef: "openrouter"},
	"deepseek":   {host: "openrouter.ai", credRef: "openrouter"},
	"zai":        {host: "api.z.ai", credRef: "zai"},
}

type guestModelRule struct {
	host    string
	credRef string
}

// guestEgressRule is one role-profile allowlist row: host plus the host-side
// credential ref (empty = anonymous host, CONNECT tunnel allowed). Seeded as
// a per-agent row in sandbox_egress_rules with ON CONFLICT DO NOTHING, the
// same default-deny shape as the model rules.
type guestEgressRule struct {
	host    string
	credRef string
}

// guestUniversalEgressRules are seeded for EVERY guest spawn, before any
// role logic runs. pi.dev is the pi runtime's own boot/update host: the
// merger episode audit (26/12) showed blocked CONNECTs to pi.dev even with a
// model rule present, so every guest needs it regardless of role. Anonymous
// (no credential_ref) — the proxy only permits CONNECT tunnels to
// non-credentialed hosts.
var guestUniversalEgressRules = []guestEgressRule{
	{host: "pi.dev"},
}

// goProxyProfileRules builds the anonymous Go toolchain egress rules for the
// roles that run in-guest proofs (implementor/fixer/merger).
func goProxyProfileRules(extra ...guestEgressRule) []guestEgressRule {
	rules := make([]guestEgressRule, 0, len(guestModuleProxyHosts)+len(extra))
	for _, host := range guestModuleProxyHosts {
		rules = append(rules, guestEgressRule{host: host})
	}
	return append(rules, extra...)
}

// guestEgressProfile maps each guest-capable role to its role-specific
// egress rules (MAQ-501, Otavio 28/12 — role profile option B with option A
// folded in). Universal pi.dev is seeded separately for every guest; the
// model host is seeded from guestModelRules for every guest; git.relay is
// armed per spawn for task-scoped roles. The profile only carries the
// role-specific extras:
//
//   - implementor/fixer: the Go module-proxy trio (MAQ-492 in-guest proofs).
//   - merger: Go module-proxy trio plus credentialed GitHub REST
//     (api.github.com, ref "github" -> MAQUINISTA_EGRESS_CRED_GITHUB, the
//     same host-side credential convention as the model creds). A merger leg
//     legitimately needs PR/CI reads; the 26/12 merger episode parked on
//     403 not_allowlisted for exactly this host.
//   - reviewer: no role extras — the model host (+ universal pi.dev) only.
//
// Default-deny stays intact: unknown roles get no extras and an unknown
// model provider still refuses the spawn loudly in seedGuestModelRule.
var guestEgressProfile = map[string][]guestEgressRule{
	"implementor": goProxyProfileRules(),
	"fixer":       goProxyProfileRules(),
	"merger":      goProxyProfileRules(guestEgressRule{host: "api.github.com", credRef: "github"}),
	"reviewer":    nil,
}

// modelProvider extracts the provider prefix of a pi model reference
// ("zai/glm-5.3-flash" → "zai"); empty override = the baked default
// (openrouter/deepseek-v4.1-flash — see guestModelRules).
func modelProvider(modelOverride string) string {
	if modelOverride == "" {
		return "openrouter"
	}
	if i := strings.Index(modelOverride, "/"); i > 0 {
		return modelOverride[:i]
	}
	return ""
}

// seedGuestModelRule inserts the model-provider egress rules for a guest
// spawn: the override's provider (MAQUINISTA_PI_MODEL, when set) AND the
// BAKED default (openrouter — the profile launches bare `pi`, which reads
// the rootfs's settings.json; MAQUINISTA_PI_MODEL is a host-runner chain
// variable, not pi-native, so until a guest-side model wiring exists the
// default provider rule is what actually carries the session). The agents
// row must exist (FK) — SpawnFresh pre-registers before the provider
// branch runs. ON CONFLICT DO NOTHING keeps it idempotent.
func seedGuestModelRule(ctx context.Context, pool *pgxpool.Pool, agentID, modelOverride string) error {
	prefixes := []string{"openrouter"} // baked default first
	if p := modelProvider(modelOverride); p != "openrouter" {
		prefixes = append(prefixes, p)
	}
	for _, prefix := range prefixes {
		rule, ok := guestModelRules[prefix]
		if !ok {
			return fmt.Errorf("no egress rule for model provider %q (model %q) — add it to guestModelRules or the guest cannot reach its model", prefix, modelOverride)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO sandbox_egress_rules (agent_id, host, scheme, credential_ref)
			VALUES ($1, $2, 'https', $3) ON CONFLICT DO NOTHING
		`, agentID, rule.host, rule.credRef); err != nil {
			return fmt.Errorf("model egress rule insert (%s): %w", rule.host, err)
		}
	}
	return nil
}

// guestModuleProxyHosts are the anonymous hosts a guest needs to download
// Go modules and toolchains. MAQ-492 bakes the compiler but deliberately
// does not bake a module cache or vendor tree: every repo brings its own
// dependencies, so the guest fetches them from the public Go proxy. These
// rules are anonymous (no credential_ref) because the proxy is public and
// the egress proxy only permits CONNECT tunnels to non-credentialed hosts.
//
// storage.googleapis.com is not a module proxy: proxy.golang.org redirects
// module zips there on cache misses, and the Go client follows redirects
// inside its TLS tunnel, so the redirect target must be allowlisted too.
// Without this trio a guest's first `go build`/`go test` dies on a 403 while
// the soul contract tells it to run the proof in-guest.
var guestModuleProxyHosts = []string{
	"proxy.golang.org",
	"sum.golang.org",
	"storage.googleapis.com",
}

// insertGuestEgressRule inserts one idempotent per-agent allowlist row.
// Anonymous hosts (empty credRef) write NULL; credentialed hosts write the
// host-side ref only — the secret never enters the DB or the guest.
func insertGuestEgressRule(ctx context.Context, pool *pgxpool.Pool, agentID string, rule guestEgressRule) error {
	if rule.credRef == "" {
		if _, err := pool.Exec(ctx, `
			INSERT INTO sandbox_egress_rules (agent_id, host, scheme)
			VALUES ($1, $2, 'https') ON CONFLICT DO NOTHING
		`, agentID, rule.host); err != nil {
			return err
		}
		return nil
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO sandbox_egress_rules (agent_id, host, scheme, credential_ref)
		VALUES ($1, $2, 'https', $3) ON CONFLICT DO NOTHING
	`, agentID, rule.host, rule.credRef); err != nil {
		return err
	}
	return nil
}

// SeedGuestEgressProfile seeds the complete guest egress allowlist for a
// spawn: the universal pi.dev rule FIRST (every guest, before role logic),
// then the model-provider rules (guestModelRules; unknown provider refuses
// loudly), then the role-specific profile extras (guestEgressProfile). The
// agents row must exist (FK) — SpawnFresh pre-registers before the provider
// branch runs. Exported because reconcile respawns bypass spawnFreshVM and
// must re-seed the same profile (existing rows are preserved across respawns;
// ON CONFLICT DO NOTHING keeps the whole seeding idempotent).
func SeedGuestEgressProfile(ctx context.Context, pool *pgxpool.Pool, agentID, role, modelOverride string) error {
	for _, rule := range guestUniversalEgressRules {
		if err := insertGuestEgressRule(ctx, pool, agentID, rule); err != nil {
			return fmt.Errorf("universal egress rule insert (%s): %w", rule.host, err)
		}
	}
	if err := seedGuestModelRule(ctx, pool, agentID, modelOverride); err != nil {
		return err
	}
	for _, rule := range guestEgressProfile[role] {
		if err := insertGuestEgressRule(ctx, pool, agentID, rule); err != nil {
			return fmt.Errorf("role %q egress rule insert (%s): %w", role, rule.host, err)
		}
	}
	return nil
}

// SeedGuestToolchainRules inserts the anonymous Go module-proxy egress rules
// for a guest. It predates the role profile (MAQ-501) and stays exported for
// callers that only need the toolchain trio; spawn and reconcile now use
// SeedGuestEgressProfile so the role profile is seeded in one place. The
// agents row must exist (FK). ON CONFLICT DO NOTHING keeps it idempotent
// across re-spawns.
func SeedGuestToolchainRules(ctx context.Context, pool *pgxpool.Pool, agentID string) error {
	for _, host := range guestModuleProxyHosts {
		if err := insertGuestEgressRule(ctx, pool, agentID, guestEgressRule{host: host}); err != nil {
			return fmt.Errorf("toolchain egress rule insert (%s): %w", host, err)
		}
	}
	return nil
}

// ArmGitRelay arms the credentialed git seam for a write-back guest agent
// (MAQ-304): resolves the worktree's origin slug, inserts the idempotent
// sandbox_egress_rules row (host=git.relay, credential_ref NULL — the
// token never enters the DB) and returns the guest-facing relay remote URL
// plus the worktree's branch name (the upstream ref the guest must push
// to, exported as MAQUINISTA_GIT_BRANCH). Any failure is returned —
// write-back callers treat it as fatal (no half-capable VM), best-effort
// callers log it.
func ArmGitRelay(ctx context.Context, pool *pgxpool.Pool, agentID, worktree string) (remoteURL, branch string, err error) {
	slug, serr := gitrelay.OriginSlug(ctx, worktree)
	if serr != nil || slug == "" {
		return "", "", fmt.Errorf("origin slug of %q unresolvable (%v) — the relay would have no repo to serve", worktree, serr)
	}
	if _, ierr := pool.Exec(ctx, `
		INSERT INTO sandbox_egress_rules (agent_id, host, scheme)
		VALUES ($1, $2, 'https') ON CONFLICT DO NOTHING
	`, agentID, gitrelay.Host); ierr != nil {
		return "", "", fmt.Errorf("egress rule insert (host=%s): %w", gitrelay.Host, ierr)
	}
	b, berr := gitOut(worktree, "branch", "--show-current")
	if berr != nil || b == "" {
		return "", "", fmt.Errorf("worktree %s has no checked-out branch (detached HEAD?) — the guest cannot know which upstream ref to push", worktree)
	}
	return gitrelay.RemoteURL(slug), b, nil
}

// GuestEnvironmentManifest renders the generated environment manifest for a
// sandbox guest (MAQ-493). Facts come from the deployed rootfs manifest plus
// the agent's live egress and merge-conflict rows; it is never hand-edited
// soul text. A failing lookup degrades to the facts we do have (the session
// still boots with tools/credential policy/proof pointer) and is logged —
// a manifest query must not block an otherwise valid spawn.
func GuestEnvironmentManifest(ctx context.Context, pool *pgxpool.Pool, assetsDir, agentID, taskID, role string) []byte {
	allowed := []string{}
	if pool != nil && agentID != "" {
		rows, err := pool.Query(ctx, `SELECT host FROM sandbox_egress_rules WHERE agent_id=$1 ORDER BY host`, agentID)
		if err != nil {
			log.Printf("agentspawn: environment manifest egress rules for %s: %v (continuing)", agentID, err)
		} else {
			for rows.Next() {
				var host string
				if err := rows.Scan(&host); err == nil {
					allowed = append(allowed, host)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				log.Printf("agentspawn: environment manifest egress rows for %s: %v (continuing)", agentID, err)
			}
		}
	}
	var conflicts []string
	// Only the resolve leg carries parked conflicts. The task_context marker
	// survives the queue entry (release/re-enqueue and later episodes), so a
	// later implementor/fixer spawn must not inherit a stale conflict list
	// from an earlier merger episode.
	if pool != nil && taskID != "" && role == "merger" {
		// The armed resolve episode is the task_context marker; it survives
		// the merge_queue entry being released/re-enqueued, so it is the
		// authoritative list a merger must not re-derive by hand.
		var raw string
		if err := pool.QueryRow(ctx, `SELECT content FROM task_context
			WHERE task_id=$1 AND kind='merge_conflict' ORDER BY created_at DESC LIMIT 1`, taskID).Scan(&raw); err == nil {
			var marker struct {
				Files []string `json:"files"`
			}
			if jerr := json.Unmarshal([]byte(raw), &marker); jerr == nil {
				conflicts = append(conflicts, marker.Files...)
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			log.Printf("agentspawn: environment manifest conflict marker for %s: %v (continuing)", taskID, err)
		}
		// Fallback for rows parked by the queue before/without a marker.
		if len(conflicts) == 0 {
			rows, err := pool.Query(ctx, `SELECT DISTINCT f FROM merge_queue mq, unnest(COALESCE(mq.conflict_files, '{}')) AS f
				WHERE mq.task_id=$1 AND mq.status='conflict' ORDER BY f`, taskID)
			if err != nil {
				log.Printf("agentspawn: environment manifest conflicts for %s: %v (continuing)", taskID, err)
			} else {
				for rows.Next() {
					var f string
					if err := rows.Scan(&f); err == nil {
						conflicts = append(conflicts, f)
					}
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					log.Printf("agentspawn: environment manifest conflict rows for %s: %v (continuing)", taskID, err)
				}
			}
		}
	}
	return []byte(envmanifest.Render(envmanifest.Options{
		Role: role, TaskID: taskID,
		Tools: envmanifest.LoadRootfsTools(assetsDir),
		AllowedHosts: allowed, ConflictFiles: conflicts,
	}))
}

// guestEnvFrom shapes the spawn environment for a VM guest. The guest PTY
// replaces the child environment entirely (protocol contract), so host-shaped
// values are poison: PATH carries a "$PATH" literal only tmux expands plus
// host paths that do not exist in the guest, MAQUINISTA_DONE points at a
// host worktree script, DATABASE_URL is the credential guests must never
// hold (P4). RUNNER_TYPE selects the guest's static runner profile and is
// set to the RESOLVED runner type (not cfg.DefaultRunner — a role-soul
// override must reach the profile lookup). MAQUINISTA_PI_MODEL rides along:
// the guest pi reads it from its own environment.
//
// Ownership of the ADR-0014 D6 credential boundary (MAQ-277): the ENFORCED
// layer is the provider choke point — firecracker.Provider.Spawn redacts
// daemon secrets from every guest PTY request regardless of caller. The
// DATABASE_URL delete here is redundant defense-in-depth for this one path,
// kept because guestEnvFrom is the guest env SHAPER: its key set documents
// what a guest environment must never contain.
func guestEnvFrom(env map[string]string, runnerType, modelOverride string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for k, v := range env {
		out[k] = v
	}
	out["RUNNER_TYPE"] = runnerType
	for _, k := range []string{"DATABASE_URL", "PATH", "MAQUINISTA_DONE"} {
		delete(out, k)
	}
	if modelOverride != "" {
		out["MAQUINISTA_PI_MODEL"] = modelOverride
	}
	return out
}

// ResolveVMSize reads the optional per-agent VM shape from its soul spec
// (MAQ-292). A missing soul, a zero pair, or a backend without the sizing
// capability all mean "use the deployment default" — sizing is an opt-in
// hint, never a reason to refuse a spawn. Invalid negative values are
// rejected loudly at write time by the DB constraint; here they are logged
// and ignored so a pre-constraint row cannot brick the agent's next boot.
func ResolveVMSize(ctx context.Context, q soul.Querier, agentID string) sandbox.VMSize {
	if q == nil {
		return sandbox.VMSize{}
	}
	s, err := soul.Load(ctx, q, agentID)
	if err != nil {
		if !errors.Is(err, soul.ErrNotFound) {
			log.Printf("agentspawn: load VM size for %s: %v (using backend default)", agentID, err)
		}
		return sandbox.VMSize{}
	}
	if s.VCPUs < 0 || s.MemMib < 0 {
		log.Printf("agentspawn: %s has invalid VM size vcpus=%d mem_mib=%d (using backend default)", agentID, s.VCPUs, s.MemMib)
		return sandbox.VMSize{}
	}
	return sandbox.VMSize{VCPUs: s.VCPUs, MemMib: s.MemMib}
}

// SpawnSized boots through the provider with the agent's soul-carried VM size
// when the backend supports per-spawn sizing, and falls back to the plain
// Provider.Spawn contract otherwise (tmux naturally ignores the hint).
func SpawnSized(ctx context.Context, q soul.Querier, prov sandbox.Provider, session, id, dir, cmd string, env map[string]string) (sandbox.Instance, error) {
	if sized, ok := prov.(sandbox.SizedProvider); ok {
		return sized.SpawnSized(session, id, dir, cmd, env, ResolveVMSize(ctx, q, id))
	}
	return prov.Spawn(session, id, dir, cmd, env)
}

// spawnFreshVM boots a fresh agent inside a sandbox VM. Mirrors reconcile
// respawnAgent's firecracker semantics (MAQ-289): EnsureSession is the host
// preflight, cmd="" selects the guest's static runner profile from
// RUNNER_TYPE and starts the transcript mirror, cwd is the guest work dir
// (no task worktree crosses the boundary — ADR-0021), and readiness is only
// observable at first drive (the sidecar's first inbox drive; a gone VM
// fails that row with retry).
func spawnFreshVM(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, p FreshParams, runnerType string, role string, prov sandbox.Provider) (string, error) {
	if err := prov.EnsureSession(cfg.TmuxSessionName); err != nil {
		return "", fmt.Errorf("ensure sandbox session: %w", err)
	}
	// Egress profile (MAQ-501): universal pi.dev first, then model-provider
	// rules (p5gate follow-up — without them the guest boots but never
	// reaches its model and starves into the freeze watchdog), then the
	// role-specific extras (merger: credentialed api.github.com; implementor/
	// fixer/merger: Go module proxy; reviewer: none). Fatal: a spawn without
	// its profile is a dead or half-capable session.
	if err := SeedGuestEgressProfile(ctx, pool, p.AgentID, role, p.ModelOverride); err != nil {
		return "", fmt.Errorf("agentspawn: %s egress profile seed: %w", p.AgentID, err)
	}
	// Pre-boot stage-in (ADR-0021 unblock 4, MAQ-301; write-back variant
	// MAQ-304): a task-scoped guest-capable role enters the VM WITH its
	// worktree — committed tar + (per role family) the git bootstrap
	// artifacts, written into the fresh per-VM disk before boot. A backend
	// without the Stager capability must never silently boot an empty /work
	// for a guest-capable role: fail loud, no tmux fallback.
	var gitRemote, gitBranch string
	if pipelineTaskScopedRoles[role] {
		stager, ok := prov.(sandbox.Stager)
		if !ok {
			return "", fmt.Errorf("agentspawn: backend %q lacks sandbox.Stager — cannot stage the task worktree for guest-capable role %q (agent %s); refusing to boot an empty-VM spawn (ADR-0021)", prov.Backend(), role, p.AgentID)
		}
		if p.CWD == "" {
			return "", fmt.Errorf("agentspawn: guest-capable role %q for %s has no worktree — nothing to stage into the VM (ADR-0021: fails loud, no tmux fallback)", role, p.AgentID)
		}
		if guestWritebackRoles[role] {
			// MAQ-304: the write-back arm FIRST — the stage meta carries the
			// relay remote, and a write-back guest without the git seam is a
			// half-capable VM (no push, no PR, a leg that can only stall).
			// Fatal on any arm failure: refuse the spawn.
			r, b, aerr := ArmGitRelay(ctx, pool, p.AgentID, p.CWD)
			if aerr != nil {
				return "", fmt.Errorf("agentspawn: write-back role %q for %s requires the git relay armed (worktree %s): %w", role, p.AgentID, p.CWD, aerr)
			}
			gitRemote, gitBranch = r, b
		}
		manifest := GuestEnvironmentManifest(ctx, pool, cfg.SandboxAssetsDir, p.AgentID, p.TaskID, role)
		if err := StageWorktreeIntoWithManifest(stager, p.AgentID, p.CWD, role, gitRemote, manifest); err != nil {
			return "", err
		}
	}
	_, env := ResolveRunnerCmd(cfg, p.AgentID, p.CWD, true, "", "firecracker")
	genv := guestEnvFrom(env, runnerType, p.ModelOverride)
	// MAQ-304 completion env: the guest's done verb is the rootfs shim
	// (vsockdone — no DB, no host script), so the envelope's task id must
	// reach the agent as data: MAQUINISTA_TASK_ID is the deterministic arg
	// (`maquinista-done "$MAQUINISTA_TASK_ID" "…"`), never a host PATH or
	// a script pointer. The git seam exports MAQUINISTA_GIT_REMOTE (the
	// relay URL) and MAQUINISTA_GIT_BRANCH (the upstream ref name — the
	// guest branch is renamed to it at bootstrap so `git push origin
	// <branch>` lands on the exact ref the drainer's PR create and the
	// merge queue address).
	if p.TaskID != "" {
		genv["MAQUINISTA_TASK_ID"] = p.TaskID
	}
	if gitRemote != "" {
		genv["MAQUINISTA_GIT_REMOTE"] = gitRemote
		genv["MAQUINISTA_GIT_BRANCH"] = gitBranch
	}
	// MAQ-302: arm the credentialed git seam for the REMAINING task-scoped
	// guest roles (reviewer — read-only, best-effort by decision: a
	// reviewer without the relay can still complete its diff review; the
	// log line is the audit trail). Write-back roles were armed above,
	// fatally. Task-unbound or origin-less spawns get neither (loud log):
	// an anonymous git.relay rule would advertise a service the relay
	// refuses anyway.
	if p.TaskID != "" && !guestWritebackRoles[role] {
		if slug, serr := gitrelay.OriginSlug(ctx, p.CWD); serr != nil || slug == "" {
			log.Printf("agentspawn: git relay not armed for %s: origin slug of %q unresolvable (%v)", p.AgentID, p.CWD, serr)
		} else if _, ierr := pool.Exec(ctx, `
			INSERT INTO sandbox_egress_rules (agent_id, host, scheme)
			VALUES ($1, $2, 'https') ON CONFLICT DO NOTHING
		`, p.AgentID, gitrelay.Host); ierr != nil {
			log.Printf("agentspawn: git relay rule insert failed for %s: %v (continuing without the git seam)", p.AgentID, ierr)
		} else {
			genv["MAQUINISTA_GIT_REMOTE"] = gitrelay.RemoteURL(slug)
			log.Printf("agentspawn: git relay armed for %s: rule host=%s, MAQUINISTA_GIT_REMOTE=%s (token stays host-side)", p.AgentID, gitrelay.Host, genv["MAQUINISTA_GIT_REMOTE"])
		}
	}
	inst, err := SpawnSized(ctx, pool, prov, cfg.TmuxSessionName, p.AgentID, sandbox.GuestWorkDir, "", genv)
	if err != nil {
		return "", fmt.Errorf("sandbox spawn %s: %w", p.AgentID, err)
	}
	windowID := inst.ID()
	if p.RegisterWindowRunner != nil {
		p.RegisterWindowRunner(windowID)
	}
	log.Printf("agentspawn: spawned %s at %s (backend=%s, cwd=%s, runner profile %q, readiness checked at first drive)",
		p.AgentID, windowID, prov.Backend(), sandbox.GuestWorkDir, runnerType)
	// The row's cwd becomes the guest path: reconcile respawn feeds it back
	// as the PTY cwd, and a host worktree path there would kill every
	// respawn. The task worktree stays recorded on the tasks row for the
	// host legs (merge gate, gh surface). runner_type flips to the 'vm'
	// MARKER (same convention as the P4 e2e spawn path): the monitor's
	// window-ownership check resolves windows through agents.runner_type
	// when a pool is attached (state.GetWindowRunner DB path) — a resolved
	// runner name there makes every transcript source skip the window and
	// the mirror starves the outbox (observed live, p5gate box proof
	// 09/12). The guest's actual runner profile persists in the VM runDir
	// (profile.txt) and rides env RUNNER_TYPE; reconcile respawn treats
	// 'vm' as "use the daemon default" by design.
	if _, err := pool.Exec(ctx, `
		UPDATE agents
		SET tmux_window='', instance_ref=$2, cwd=$3, status='running', runner_type='vm', last_seen=NOW(),
		    respawn_failures = 0, respawn_failed_at = NULL
		WHERE id=$1
	`, p.AgentID, sandbox.FormatInstanceRef(prov.Backend(), windowID), sandbox.GuestWorkDir); err != nil {
		return "", fmt.Errorf("finalize agent row: %w", err)
	}
	return windowID, nil
}

// SpawnFresh creates a fresh agent:
//  1. Inserts an agents row (status=stopped).
//  2. Clones the soul template.
//  3. Routes through the sandbox provider when the fleet backend can host
//     the role (guest runner profile, guest cwd, no tmux readiness, mirror
//     on); roles are host-bound by default (ADR-0021), so that branch serves
//     the guest-capable set only — empty until the P5/P6 chain lands.
//  4. Otherwise opens a new tmux window with the configured runner.
//  5. Waits for the runner to be ready (MAQ-299 smart readiness: live
//     panes are rescued by the process/session probe; a pane that is
//     genuinely dead gets one in-place retry, then the row flips to
//     'dead' and ErrRunnerNotReady is returned).
//  6. Flips the agents row to status=running with the real instance handle.
//  7. Calls spawner.Spawn(agentID) to start the inbox goroutine.
//
// The caller is responsible for enqueuing the first inbox message.
func SpawnFresh(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, p FreshParams, spawner AgentSpawner) (windowID string, err error) {
	runnerType := p.RunnerType
	if runnerType == "" {
		runnerType = cfg.DefaultRunner
	}
	role := p.Role
	if role == "" {
		role = "user"
	}

	// 1. Pre-register agents row.
	// MAQ-41: fail loud before anything is minted — a pipeline-role spawn
	// without its task binding would insert a row no completion leg can
	// ever see.
	if pipelineTaskScopedRoles[role] && p.TaskID == "" {
		return "", fmt.Errorf(
			"agentspawn: role %q is task-scoped — TaskID is required (refusing to insert agent %s with NULL task_id)",
			role, p.AgentID)
	}
	var taskID *string
	if p.TaskID != "" {
		taskID = &p.TaskID
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents
			(id, tmux_session, tmux_window, role, task_id, status, runner_type,
			 cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ($1, $2, '', $3, $4, 'stopped', $5, $6, $1, NOW(), NOW(), FALSE)
		ON CONFLICT (id) DO NOTHING
	`, p.AgentID, cfg.TmuxSessionName, role, taskID, runnerType, p.CWD); err != nil {
		return "", fmt.Errorf("insert agent row: %w", err)
	}
	// MAQ-41: ON CONFLICT DO NOTHING resurrects a pre-existing row as-is —
	// including one with a NULL task_id, which would silently keep the
	// spawn unbound no matter what the caller passed. Pipeline roles get an
	// explicit repair: backfill the binding and say so.
	if pipelineTaskScopedRoles[role] {
		var existing *string
		if err := pool.QueryRow(ctx,
			`SELECT task_id FROM agents WHERE id = $1`, p.AgentID).Scan(&existing); err == nil && existing == nil {
			tag, uerr := pool.Exec(ctx, `
				UPDATE agents SET task_id = $2, last_seen = NOW()
				WHERE id = $1 AND task_id IS NULL
			`, p.AgentID, p.TaskID)
			if uerr != nil {
				return "", fmt.Errorf("repair NULL-task_id agent row %s: %w", p.AgentID, uerr)
			}
			if tag.RowsAffected() > 0 {
				log.Printf("agentspawn: repaired pre-existing NULL-task_id row %s → task %s (ON CONFLICT would have kept it unbound)", p.AgentID, p.TaskID)
			}
		}
	}

	// 2. Clone soul template.
	if err := soul.CreateFromTemplate(ctx, pool, p.AgentID, p.SoulTemplateID, soul.Overrides{}); err != nil {
		log.Printf("agentspawn: soul create for %s: %v (continuing)", p.AgentID, err)
	}

	// Seed default memory blocks. Prime the persona block from the soul's
	// core_truths so the agent starts with identity context.
	var seedPersona string
	if s, lerr := soul.Load(ctx, pool, p.AgentID); lerr == nil && s != nil {
		seedPersona = s.CoreTruths
	}
	if err := memory.SeedDefaultBlocks(ctx, pool, p.AgentID, seedPersona); err != nil {
		log.Printf("agentspawn: seed memory blocks for %s: %v (continuing)", p.AgentID, err)
	}

	// 3. Resolve the substrate (MAQ-289): the provider when the fleet
	// backend can host this role, else the tmux-native path below.
	prov := backendFor(role, p.Prov)
	if prov != nil {
		windowID, err = spawnFreshVM(ctx, pool, cfg, p, runnerType, role, prov)
		if err != nil {
			return "", err
		}
		if spawner != nil {
			spawner.Spawn(p.AgentID)
		}
		return windowID, nil
	}

	// 4. Ensure tmux session.
	if err := tmux.EnsureSession(cfg.TmuxSessionName); err != nil {
		return "", fmt.Errorf("ensure tmux session: %w", err)
	}

	// 5. Build runner command. The TARGET substrate decides the DATABASE_URL
	// question, not the fleet backend: a host-bound role under a firecracker
	// fleet still runs on tmux and still needs DB credentials.
	runnerCmd, env := ResolveRunnerCmd(cfg, p.AgentID, p.CWD, true, "", "tmux")
	if p.ModelOverride != "" {
		env["MAQUINISTA_PI_MODEL"] = p.ModelOverride
	}

	// 6. Open tmux window.
	windowID, err = tmux.NewWindow(cfg.TmuxSessionName, p.AgentID, p.CWD, runnerCmd, env)
	if err != nil {
		return "", fmt.Errorf("new tmux window: %w", err)
	}

	// 7. Wait for runner ready. Smart readiness (MAQ-299): the probe rescues
	// live-but-slow panes (pi's cold boot outdraws every text marker) before
	// they are declared dead. A genuinely dead pane gets ONE in-place retry
	// with backoff, then SpawnFresh gives up with ErrRunnerNotReady — the
	// caller (taskscheduler.DispatchOne) parks needs-human instead of
	// requeueing, which is what minted the endless -rN rounds.
	if werr := WaitForReady(cfg.TmuxSessionName, windowID, runnerType, p.CWD, readyTimeout); werr != nil {
		log.Printf("agentspawn: %s not ready (%v) — one retry with backoff", p.AgentID, werr)
		time.Sleep(notReadyBackoff)
		_ = tmux.KillWindow(cfg.TmuxSessionName, windowID)
		windowID, err = tmux.NewWindow(cfg.TmuxSessionName, p.AgentID, p.CWD, runnerCmd, env)
		if err != nil {
			_, _ = pool.Exec(ctx, `UPDATE agents SET status='dead', last_seen=NOW() WHERE id=$1`, p.AgentID)
			return "", fmt.Errorf("retry window for %s: %w", p.AgentID, err)
		}
		if werr2 := WaitForReady(cfg.TmuxSessionName, windowID, runnerType, p.CWD, readyTimeout); werr2 != nil {
			log.Printf("agentspawn: %s still not ready after retry (%v) — giving up (no requeue churn)", p.AgentID, werr2)
			if _, derr := pool.Exec(ctx, `UPDATE agents SET status='dead', last_seen=NOW() WHERE id=$1`, p.AgentID); derr != nil {
				log.Printf("agentspawn: %s: marking dead row: %v", p.AgentID, derr)
			}
			return "", fmt.Errorf("agentspawn: %s: %w", p.AgentID, ErrRunnerNotReady)
		}
	}

	// 8. Flip to running.
	if _, err := pool.Exec(ctx, `
		UPDATE agents
		SET tmux_window=$2, instance_ref=$3, status='running', last_seen=NOW(),
		    respawn_failures = 0, respawn_failed_at = NULL
		WHERE id=$1
	`, p.AgentID, windowID, sandbox.FormatInstanceRef("tmux", windowID)); err != nil {
		return "", fmt.Errorf("finalize agent row: %w", err)
	}

	// 9. Start inbox goroutine.
	if spawner != nil {
		spawner.Spawn(p.AgentID)
	}

	return windowID, nil
}

// ResolveRunnerCmd picks the shell command line for the configured runner.
//   - hasSoul=true + empty resumeID → --system-prompt injection (claude family).
//   - resumeID set → --resume / --session flag; skips --system-prompt.
//   - backend is the substrate the session will run on ("tmux",
//     "firecracker"; empty = cfg.SandboxBackend). It decides the
//     DATABASE_URL question — a credential that must never reach a VM —
//     per TARGET, not per fleet backend: since MAQ-288 a firecracker fleet
//     legitimately mints tmux-native panes (host-bound roles), and those
//     panes need the DB as much as ever.
func ResolveRunnerCmd(cfg *config.Config, agentID, cwd string, hasSoul bool, resumeID string, backend string) (string, map[string]string) {
	env := map[string]string{
		"AGENT_ID":    agentID,
		"RUNNER_TYPE": cfg.DefaultRunner,
	}
	if backend == "" {
		backend = cfg.SandboxBackend
	}
	// MAQ-277 (07/12 incident) + P4: the DATABASE_URL question keys on the
	// TARGET substrate the caller declares, never on the fleet config
	// alone — since MAQ-288 a firecracker deployment legitimately mints
	// tmux-native panes (host-bound roles), and the old deployment-level
	// gate (cfg.SandboxBackend != "firecracker") stripped the credential
	// from exactly those spawns: no DB in the runner hook, no
	// agents.session_id ever registered, the review loop churning on the
	// 10-min watchdog for three hours (21 doctor cards in one morning).
	// This gate only shapes the env map; the ENFORCED credential boundary
	// (ADR-0014 D6: credentials never leave the host) is the provider
	// choke point — sandbox/firecracker.Provider.Spawn redacts daemon
	// secrets from every guest PTY request regardless of what the caller
	// built here.
	if cfg.DatabaseURL != "" && backend != "firecracker" {
		env["DATABASE_URL"] = cfg.DatabaseURL
	}
	// MAQ-492: a guest has the baked Go toolchain but no pre-seeded module
	// cache. Point it at the public module proxy; spawn seeds the matching
	// anonymous egress rules (proxy.golang.org/sum.golang.org/storage).
	// GOTOOLCHAIN=auto lets a repo whose go directive is newer than the
	// rootfs compiler (Alpine 3.21 ships Go 1.23; this repo requires 1.25)
	// fetch the matching toolchain through the same proxy instead of failing
	// before the first package loads.
	if backend == "firecracker" {
		env["GOPROXY"] = "https://proxy.golang.org"
		env["GOSUMDB"] = "sum.golang.org"
		env["GOTOOLCHAIN"] = "auto"
		// Pin the cache under the guest's real home instead of inheriting a
		// busybox-init HOME=/; the per-VM disk is writable and the cache is
		// intentionally not shared between VMs.
		env["GOMODCACHE"] = "/root/go/pkg/mod"
	}
	// MAQ-94: the completion verbs (scripts/maquinista-done, maquinista-observe,
	// maquinista-handoff, …) are real scripts in a repo checkout's scripts/ dir.
	// A spawned pipeline agent's cwd IS such a checkout (the task worktree), but
	// the bare verb only resolves when that dir is on the pane's PATH — the
	// 06/12 fixer stall (task e4202261, PR #83) was the done verb emitted as
	// message text twice because it resolved to nothing. Put the worktree's
	// scripts/ dir on PATH, with cfg.ScriptsDir (MAQUINISTA_SCRIPTS_DIR) as the
	// deployment-wide fallback the bot leg already injects, and export
	// MAQUINISTA_DONE as the explicit absolute pointer. The $PATH literal is
	// safe: tmux.NewWindow expands env values against the daemon environment
	// before exporting them into the pane.
	scriptsDirs := []string{}
	if st, serr := os.Stat(filepath.Join(cwd, "scripts")); serr == nil && st.IsDir() {
		scriptsDirs = append(scriptsDirs, filepath.Join(cwd, "scripts"))
	}
	if cfg.ScriptsDir != "" && cfg.ScriptsDir != filepath.Join(cwd, "scripts") {
		scriptsDirs = append(scriptsDirs, cfg.ScriptsDir)
	}
	if len(scriptsDirs) > 0 {
		env["PATH"] = strings.Join(scriptsDirs, ":") + ":$PATH"
	}
	if st, serr := os.Stat(filepath.Join(cwd, "scripts", "maquinista-done")); serr == nil && !st.IsDir() {
		env["MAQUINISTA_DONE"] = filepath.Join(cwd, "scripts", "maquinista-done")
	}

	r, rerr := runner.Get(cfg.DefaultRunner)
	if rerr != nil {
		cmd := cfg.ClaudeCommand
		if cmd == "" {
			cmd = "claude"
		}
		return cmd, env
	}
	for k, v := range r.EnvOverrides() {
		env[k] = v
	}

	cmd := r.LaunchCommand(runner.Config{WorkDir: cwd, Env: env})

	if resumeID != "" {
		switch r.Name() {
		case "claude", "openclaude":
			return fmt.Sprintf("%s --resume %s", cmd, resumeID), env
		case "opencode":
			return fmt.Sprintf("%s --session %s", cmd, resumeID), env
		}
	}

	if !hasSoul {
		return cmd, env
	}
	switch r.Name() {
	case "claude", "openclaude":
		maquinistaBin := cfg.MaquinistaBin
		if maquinistaBin == "" {
			maquinistaBin = "maquinista"
		}
		cmd = fmt.Sprintf(`%s --system-prompt "$(%s soul render %s)"`, cmd, maquinistaBin, agentID)
	}
	return cmd, env
}

// ErrRunnerNotReady marks the genuine death: after the full ready-wait the
// pane carries no text marker, no runner process, and no session-store
// growth — and the one in-place retry reproduced it. The scheduler parks
// needs-human on this class instead of requeueing (MAQ-299: requeueing is
// what minted -r4/-r5/-r7/-r8 on fake pi deaths).
var ErrRunnerNotReady = errors.New("runner did not become ready")

// Spawn readiness knobs. readyTimeout covers pi's observed cold boot with
// headroom (the 23:20:51 incident pane was functional the whole 15s);
// notReadyBackoff spaces the single retry away from whatever just killed
// the first pane.
const (
	readyTimeout    = 15 * time.Second
	notReadyBackoff = 2 * time.Second
)

// Probe seams — package variables so tests can fake pane process and
// session-store state without a real tmux server.
var (
	// probePaneCommand asks tmux for the pane's foreground command basename.
	probePaneCommand = tmux.PaneCurrentCommand
	// probePiSession reports whether pi's session store gained a transcript
	// for cwd after since.
	probePiSession = piSessionCreated
)

// WaitForReady polls the tmux pane until the runner TUI is ready or timeout.
// Two readiness layers (MAQ-299):
//
//  1. Text markers (runnerReady) — prompt chrome, banners, TUI separators.
//  2. Smart liveness — when no marker appears, probe the pane's foreground
//     command (#{pane_current_command}: the runner or node still running)
//     and, for pi, the session store (the transcript file appears ~1s after
//     boot). A pane answering either probe is UP: treat as ready and let
//     prompt delivery proceed instead of declaring the death that used to
//     trigger the -rN respawn churn.
//
// runnerType/cwd may be empty — the smart probe then only trusts markers it
// can attribute (empty runner disables the process probe; empty cwd disables
// the pi session probe). The returned error always wraps ErrRunnerNotReady.
func WaitForReady(session, windowID, runnerType, cwd string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if text, err := tmux.CapturePane(session, windowID, false); err == nil && runnerReady(text) {
			return nil
		}
		// The smart probe is authoritative even when the capture errored
		// (a transient capture failure must not read as a dead pane).
		if paneAlive(session, windowID, runnerType, cwd) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	text, _ := tmux.CapturePane(session, windowID, false)
	return fmt.Errorf("runner did not become ready in %s; last pane snippet: %q: %w",
		timeout, lastLine(text), ErrRunnerNotReady)
}

// paneAlive is the smart liveness probe: true when the pane's foreground
// command is the runner (or its node runtime) or when pi's session store
// grew for this cwd since the spawn — signals no dead pane can fake.
func paneAlive(session, windowID, runnerType, cwd string) bool {
	if runnerType != "" {
		if cmd, err := probePaneCommand(session, windowID); err == nil && runnerAliveCommand(runnerType, cmd) {
			return true
		}
	}
	if runnerType == "pi" && cwd != "" {
		return probePiSession(cwd, time.Now().Add(-readyTimeout))
	}
	return false
}

// runnerAliveCommand decides whether the pane's foreground command basename
// means the runner is alive. The runner's own name (pi, claude, …) and
// node — every JS runner's real process identity (pi is a node script;
// tmux reports the exec'd interpreter, observed live as "pi" for pi panes)
// — count. A shell (bash/sh) means the runner exited: NOT alive.
func runnerAliveCommand(runnerType, cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	return cmd == runnerType || cmd == "node"
}

// piSessionCreated reports whether pi's session store holds a transcript
// for cwd modified after since (pi writes <ts>_<uuid>.jsonl under
// <store>/<cwd-slug>/ ~1s after the TUI boots — hookless runners have no
// SessionStart hook, so this file IS the session registration).
func piSessionCreated(cwd string, since time.Time) bool {
	dir := filepath.Join(piSessionsRoot(), monitor.SlugifyCWD(cwd))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, ierr := e.Info(); ierr == nil && info.ModTime().After(since) {
			return true
		}
	}
	return false
}

// piSessionsRoot mirrors the monitor's session-store resolution
// (PI_CODING_AGENT_DIR rebase; default ~/.pi/agent/sessions) — kept local
// so agentspawn needs no config wiring for the probe.
func piSessionsRoot() string {
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".pi", "agent", "sessions")
}

func runnerReady(paneText string) bool {
	switch {
	case strings.Contains(paneText, "\n❯") || strings.HasPrefix(paneText, "❯"):
		return true
	case strings.Contains(paneText, "bypass permissions on"):
		return true
	case strings.Contains(paneText, "Build "):
		return true
	case strings.Contains(paneText, "brisar-bridge ready"):
		// ADR-0014 P1: the bridge REPL banner (stderr at boot). The bridge
		// is not a TUI — this banner is its only readiness marker.
		return true
	case tmux.HasChromeSeparator(paneText):
		// MAQ-299: pi draws the same '─' chrome separators as Claude
		// (PI-00 probe) — count them so a drawn TUI never reads as dead.
		return true
	}
	return false
}

func lastLine(s string) string {
	s = strings.TrimRight(s, "\n")
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// SlugifyJobName converts a job name into a URL/ID-safe slug: lowercase,
// spaces and underscores become hyphens, non-alphanumeric chars are stripped,
// result truncated to 20 chars. Empty input returns "job".
func SlugifyJobName(name string) string {
	slug := strings.ToLower(name)
	slug = strings.NewReplacer(" ", "-", "_", "-").Replace(slug)
	var b strings.Builder
	for _, r := range slug {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	result := strings.Trim(b.String(), "-")
	if len(result) > 20 {
		result = result[:20]
	}
	if result == "" {
		result = "job"
	}
	return result
}
