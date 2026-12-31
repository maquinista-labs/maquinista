package pipeline

// Intake half of the ticket bridge (ADR-0005/0006): ticket-system issues in
// the intake queue become maquinista task rows the task-scheduler can claim.
// The ticket_issue_map INSERT is the single-owner claim; workers spawned for
// these rows are EX-02 scope and never talk to the ticket system. All
// provider specifics live behind TicketProvider.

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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// TicketsConfig is the operator env contract for the bridge (ADR-0006,
// ADR-0034 D5). Provider is configuration data: the same bridge/sync/
// reconciler/decision loops run behind every provider.
type TicketsConfig struct {
	Provider string
	APIKey   string
	TeamID   string
	Project  string
	Interval time.Duration
	// Repo is the deployment repo root: label-free tickets provision their
	// sibling worktree from here (MAQ-13). Empty → RunBridge resolves
	// WorktreeRepo() once at startup; still empty → label-free claims go out
	// without a worktree and park needs-human.
	Repo string
	// Repos is the ADR-0016 repo registry: `repo:<slug>` labels resolve here
	// to the task's repo path/base. Nil is the zero-config/unset case; a
	// labeled ticket then has every slug unknown and is refused loudly.
	Repos *RepoRegistry
	// Approvers lists the ticket-system identities (email or display name,
	// case-insensitive) allowed to drive comment verbs (MAQ-11). Empty is
	// fail-closed: no comment ever approves.
	Approvers []string
	// OperatorAging is ADR-0017's aging re-ping window: an active operator
	// card that has not changed state for this long gets one re-ping on the
	// Operator queue topic (default 48h, MAQUINISTA_OPERATOR_AGING).
	OperatorAging time.Duration
	// OperatorAnomalyGrace is ADR-0017 §4's grace before an untyped Todo card
	// (neither operator nor a machine queue label) is announced as an
	// anomaly (default 24h, MAQUINISTA_OPERATOR_ANOMALY_GRACE).
	OperatorAnomalyGrace time.Duration
	// Promote is ADR-0023's Backlog admission contract. Flags default off;
	// the pass still records counters on the bridge heartbeat.
	Promote PromoteConfig
	// LiveLegs is the engine-native capacity source (the sandbox provider's
	// own LiveLegs enumeration). Nil falls back to the daemon's agents table.
	LiveLegs LegLister
}

const (
	// DefaultOperatorAging is the ADR-0017 §2 re-ping window (48h).
	DefaultOperatorAging = 48 * time.Hour
	// DefaultOperatorAnomalyGrace keeps a freshly filed unlabeled card from
	// alarming before its author has had a chance to add a queue label.
	DefaultOperatorAnomalyGrace = 24 * time.Hour
)

// ProviderName returns the configured provider, defaulting to linear. It is
// the one spelling the factory, Enabled and startup logging agree on.
func (c TicketsConfig) ProviderName() string {
	name := strings.TrimSpace(c.Provider)
	if name == "" {
		return "linear"
	}
	return name
}

// Enabled reports whether the bridge should run. The contract is
// provider-aware (ADR-0034 D5): native needs only the project/team id (the
// native board is in the engine's own Postgres, so no external credential),
// while linear keeps requiring both key and team. Unknown providers are not
// enabled; Validate turns that into an actionable startup error.
func (c TicketsConfig) Enabled() bool {
	switch c.ProviderName() {
	case "native":
		return strings.TrimSpace(c.TeamID) != ""
	case "linear":
		return c.APIKey != "" && c.TeamID != ""
	default:
		return false
	}
}

// ExternalCredential reports whether the active provider talks to a
// third-party service with a credential. It is used for the startup log line
// (never for the key itself): native is engine-local and must not inherit or
// require a Linear key.
func (c TicketsConfig) ExternalCredential() bool {
	return c.ProviderName() == "linear" && c.APIKey != ""
}

// Validate enforces the D5 startup contract: an unknown provider is refused
// with the supported set, and native with no project/team id is a startup
// error instead of a silently disabled bridge. Linear keeps its historical
// logged no-op when the key or team is absent (Enabled=false).
func (c TicketsConfig) Validate() error {
	switch c.ProviderName() {
	case "native":
		if strings.TrimSpace(c.TeamID) == "" {
			return fmt.Errorf("pipeline: ticket provider %q requires MAQUINISTA_TICKETS_TEAM_ID (the native project id); refusing to start with a silently disabled bridge", c.ProviderName())
		}
	case "linear":
		// Missing key/team remains the historical logged no-op.
	default:
		return fmt.Errorf("pipeline: unknown ticket provider %q (supported: native, linear)", c.ProviderName())
	}
	return nil
}

// FromEnv reads the env contract. The MAQUINISTA_TICKETS_* namespace is
// provider-neutral; the provider itself resolves its own credential
// fallbacks (the Linear provider additionally honors the legacy Linear env key).
// D5: MAQUINISTA_TICKETS_PROVIDER=native uses MAQUINISTA_TICKETS_TEAM_ID as
// the native project id and ignores MAQUINISTA_TICKETS_API_KEY.
func FromEnv() TicketsConfig {
	cfg := TicketsConfig{
		Provider: strings.TrimSpace(os.Getenv("MAQUINISTA_TICKETS_PROVIDER")),
		APIKey:   os.Getenv("MAQUINISTA_TICKETS_API_KEY"),
		TeamID:   os.Getenv("MAQUINISTA_TICKETS_TEAM_ID"),
		Project:  os.Getenv("MAQUINISTA_TICKETS_PROJECT"),
		Repo:     os.Getenv(WorktreeRepoEnv),
	}
	if reg, err := RepoRegistryFromEnv(); err != nil {
		// Deployment-wide config rot. Keep it loud at startup; a labeled
		// claim is refused (pending_approval + observation) rather than
		// guessed around when the registry is re-read per ticket.
		log.Printf("pipeline: %s: %v — labeled claims will be refused", ReposEnv, err)
	} else {
		cfg.Repos = reg
	}
	if cfg.Provider == "" {
		cfg.Provider = "linear"
	}
	if cfg.Project == "" {
		cfg.Project = os.Getenv("MAQUINISTA_PROJECT")
	}
	cfg.Interval = 60 * time.Second // ADR-0005 intake bound
	if v := os.Getenv("MAQUINISTA_TICKETS_POLL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Interval = d
		} else {
			log.Printf("pipeline: invalid MAQUINISTA_TICKETS_POLL %q — using %s", v, cfg.Interval)
		}
	}
	for _, a := range strings.Split(os.Getenv("MAQUINISTA_TICKETS_APPROVERS"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			cfg.Approvers = append(cfg.Approvers, a)
		}
	}
	cfg.OperatorAging = durationEnv("MAQUINISTA_OPERATOR_AGING", DefaultOperatorAging)
	cfg.OperatorAnomalyGrace = durationEnv("MAQUINISTA_OPERATOR_ANOMALY_GRACE", DefaultOperatorAnomalyGrace)
	cfg.Promote = PromoteConfigFromEnv()
	return cfg
}

// durationEnv reads a positive Go duration from env, falling back to def on
// unset/invalid input (invalid values are logged so a typo never silently
// changes a human-facing window).
func durationEnv(name string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("pipeline: invalid %s %q — using %s", name, v, def)
		return def
	}
	return d
}

// HealTaskPriority is the tasks.priority claimed for heal-labeled intake
// issues (MAQ-221). The schema default is 5 and DispatchOne orders by
// priority DESC — doctor findings queue ahead of ordinary work without
// monopolizing the scheduler.
const HealTaskPriority = 7

// DefaultClaimPriority is the task priority used when the board card carries
// no priority (Linear 0/"No priority"). Intake self-heals such a card by
// claiming it at this default instead of rejecting it: a silent rejection
// leaves the card in Todo with no task, which is indistinguishable from a
// dead bridge (MAQ-434, the ops-validator's root cause D).
const DefaultClaimPriority = 5

// ClaimIssue inserts, in one transaction, the task row (status "ready",
// worktree_path = worktree when non-nil) and the ticket_issue_map row
// (pending_state canonical "In Progress"). The map row's PK makes the INSERT
// the claim: a conflict rolls the whole transaction back and reports
// created=false. Queue class travels on the claim (MAQ-221): heal-labeled
// issues claim as healer-role tasks at HealTaskPriority; everything else
// claims as a plain implementor task at the schema default. The board
// priority is captured in task metadata too, because tasks.priority is the
// engine queue class, not a copy of the board card (ADR-0023 leg-path hold).
func ClaimIssue(ctx context.Context, pool *pgxpool.Pool, iss Issue, teamID, project string, worktree *string) (bool, error) {
	return claimIssue(ctx, pool, iss, teamID, project, worktree, "ready", "", false)
}

// ClaimIssueParked claims the issue as a pending_approval task and records
// one task_context observation in the same transaction (ADR-0016 R-03: a
// refused claim must carry the precise reason — e.g. an unknown
// `repo:<slug>` — so a human can fix the registry entry and requeue: the
// requeue path (RequeueParkedClaim) re-reads the registry, provisions the
// worktree and only then flips the task to ready, so the fixed label can
// actually re-enter instead of parking again). The
// map row still makes the INSERT the single-owner claim; re-ticks are no-ops.
func ClaimIssueParked(ctx context.Context, pool *pgxpool.Pool, iss Issue, teamID, project, observation string) (bool, error) {
	return claimIssue(ctx, pool, iss, teamID, project, nil, "pending_approval", observation, false)
}

// todoReclaimGrace is how long a non-live mapped task may sit behind a Todo
// card before intake reclaims it even without a newer provider timestamp.
// The sync loop normally mirrors a park/terminal status within one 10 s
// tick, so this only fires on real drift (a failed/backing-off push, stale
// bookkeeping, or a provider/DB clock disagreement). It is deliberately
// longer than the sync backoff cap (10 min) so an outage cannot cause a
// duplicate claim before sync gets its next chance.
const todoReclaimGrace = 15 * time.Minute

// taskStatusOwnsPipeline reports whether a mapped task is still an active
// owner of its ticket. These are the statuses that will themselves move the
// task forward; a card for one of them appearing in Todo is sync lag, not a
// board-driven re-entry. Everything else (done, failed, pending_approval,
// and any future terminal/parked status) no longer owns the card, so Todo
// means the card has been handed back to intake.
func taskStatusOwnsPipeline(status string) bool {
	switch status {
	case "ready", "claimed", "review", "changes_requested", "ready_to_merge":
		return true
	default:
		return false
	}
}

// reclaimStale is the intake pass's board-driven re-entry: when a card is
// in Todo but its mapped task no longer owns the pipeline, a human moving the
// card back to intake means "run this again". The map row is updated to a
// fresh task in the same transaction (the old task stays in the record); a
// mapping to a live task keeps the single-owner claim semantics unchanged.
//
// "No longer owns the pipeline" covers every non-live status — done, failed,
// and the pending_approval park included. The original implementation only
// reclaimed done mappings, so a card promoted back to Todo while its old task
// sat failed/pending_approval blocked on the map row forever: intake saw the
// Todo card each tick but the single-owner INSERT did nothing, and the board
// sync had already recorded the old derived column so it never re-pushed.
// That is the MAQ-358 class (Todo + pipeline label, no live pipeline task)
// the ops validator keeps flagging.
//
// claimIssue is the shared claim transaction. status is "ready" for ordinary
// claims and "pending_approval" for a refused claim; observation is written
// to task_context (kind observation) only when non-empty.
func claimIssue(ctx context.Context, pool *pgxpool.Pool, iss Issue, teamID, project string, worktree *string, status, observation string, reclaimStale bool) (bool, error) {
	// MAQ-366/MAQ-434: the claim primitive is a guard too, not just the
	// intake loop. A card without a machine queue label is not promotable.
	// A missing priority is self-healed below (default + observation) rather
	// than rejected, so a Todo card can never be left without a task.
	if err := ValidateIntakeIssue(iss); err != nil {
		return false, fmt.Errorf("pipeline: intake rejected: %w", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("pipeline: begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after commit

	reclaiming := false
	oldTaskID := ""
	oldTaskStatus := ""
	if reclaimStale {
		var mappedStatus, mappedPending, mappedLast, mappedStopReason string
		var mappedSince time.Time
		err := tx.QueryRow(ctx, `
			SELECT m.task_id, t.status, t.status_since,
			       COALESCE(m.pending_state, ''), COALESCE(m.last_synced_state, ''),
			       COALESCE(t.metadata->>'stop_reason', '')
			FROM   ticket_issue_map m
			JOIN   tasks t ON t.id = m.task_id
			WHERE  m.issue_id = $1
			FOR UPDATE OF m`, iss.ID).Scan(&oldTaskID, &mappedStatus, &mappedSince, &mappedPending, &mappedLast, &mappedStopReason)
		switch {
		case err == nil:
			if taskStatusOwnsPipeline(mappedStatus) {
				return false, nil // still owned by a live task
			}
			// Done mappings always re-enter (the original contract). For
			// every other stale status, normally require evidence that the
			// card was deliberately moved after the task parked: otherwise
			// a card still catching up with the sync loop (the task just
			// parked, the card not yet mirrored) would be claimed as a
			// duplicate. Two escape hatches keep a stale mapping from
			// wedging the issue forever:
			//   - the map already mirrors the stale status (pending_state
			//     == last_synced_state == the derived column), so sync has
			//     nothing left to push — only intake can recover it;
			//   - the task has been non-live past todoReclaimGrace, so sync
			//     has had every reasonable chance to move the card. This
			//     also absorbs clock skew between Linear's updatedAt and
			//     the daemon's status_since (MAQ-380: a Todo card parked
			//     for a day, still unreclaimed because the timestamps
			//     disagreed).
			// A failed mapping without a provider timestamp keeps the
			// Todo-is-intake rule; a pending_approval mapping does not — it
			// is a bridge-authored refusal waiting for a human, and
			// re-claiming it on every tick would clone the parked task.
			if mappedStatus != "done" {
				syncSettled := mappedPending != "" && mappedPending == mappedLast
				if d, ok := DerivedStateFor(mappedStatus, false, mappedStopReason); ok {
					syncSettled = syncSettled && mappedLast == d.String()
				}
				boardMoved := !iss.UpdatedAt.IsZero() && iss.UpdatedAt.After(mappedSince)
				aged := time.Since(mappedSince) >= todoReclaimGrace
				failedZeroTimestamp := mappedStatus == "failed" && iss.UpdatedAt.IsZero()
				if !boardMoved && !syncSettled && !aged && !failedZeroTimestamp {
					return false, nil
				}
			}
			reclaiming = true
			oldTaskStatus = mappedStatus
		case errors.Is(err, pgx.ErrNoRows):
			// No mapping: the ordinary first-claim path below.
		default:
			return false, fmt.Errorf("pipeline: inspect existing claim: %w", err)
		}
	}

	taskID := uuid.NewString()
	priority := DefaultClaimPriority
	meta := map[string]any{
		"ticket_issue_id": iss.ID,
		"ticket_url":      iss.URL,
		"issue_key":       iss.Key,
		"board_priority":  iss.Priority,
	}
	if iss.Priority <= 0 {
		// Make the self-heal queryable: a defaulted priority is a board
		// hygiene fact, not a normal claim.
		meta["priority_defaulted"] = true
	}
	// ADR-0016 R-03 recovery: a claim refused for a registry problem parks
	// before any worktree exists, so the task row is the only place the
	// requeue path can learn which repo to provision. Record the label's
	// slug (never inferred from the path) so the sanctioned escape can
	// re-resolve it once an operator fixes the registry.
	if slug, labeled := iss.RepoSlug(); labeled {
		meta["repo_slug"] = slug
	}
	if iss.HasLabel(HealLabelName) {
		priority = HealTaskPriority
		meta["role"] = HealerRole
		meta["heal"] = true
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return false, fmt.Errorf("pipeline: task metadata: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO tasks (id, title, body, status, project_id, worktree_path, priority, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)`,
		taskID, fmt.Sprintf("[%s] %s", iss.Key, iss.Title), iss.Description, status, project,
		worktree, priority, string(metaJSON),
	); err != nil {
		return false, fmt.Errorf("pipeline: insert task: %w", err)
	}
	if observation != "" {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, 'bridge', 'observation', $2)`, taskID, observation,
		); err != nil {
			return false, fmt.Errorf("pipeline: insert claim observation: %w", err)
		}
	}
	if iss.Priority <= 0 {
		note := fmt.Sprintf("board priority was missing (Linear priority 0/No priority) — intake self-healed by claiming at the default priority %d (MAQ-434); set a real priority on the card so future ordering is intentional", priority)
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, 'bridge', 'observation', $2)`, taskID, note,
		); err != nil {
			return false, fmt.Errorf("pipeline: insert default-priority observation: %w", err)
		}
	}
	if reclaiming {
		tag, err := tx.Exec(ctx, `
			UPDATE ticket_issue_map
			SET    task_id = $2, issue_key = $3, team_id = $4, pending_state = $5,
			       last_synced_state = NULL, attempts = 0, next_attempt_at = NOW(),
			       synced_at = NULL, updated_at = NOW(),
			       pr_url_synced = NULL, pr_url_sync_failed = NULL
			WHERE  issue_id = $1`,
			iss.ID, taskID, iss.Key, teamID, ColInProgress.String(),
		)
		if err != nil {
			return false, fmt.Errorf("pipeline: update reclaimed map row: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, nil // raced; the other writer owns the claim
		}
		note := fmt.Sprintf("re-entered the pipeline: the card is in Todo while its mapped task %s is %q (not a live pipeline status) — claimed as a fresh task (the previous task remains in the record)", oldTaskID, oldTaskStatus)
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, 'bridge', 'observation', $2)`, taskID, note,
		); err != nil {
			return false, fmt.Errorf("pipeline: insert reclaim observation: %w", err)
		}
	} else {
		tag, err := tx.Exec(ctx, `
			INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id, pending_state)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (issue_id) DO NOTHING`,
			iss.ID, iss.Key, teamID, taskID, ColInProgress.String(),
		)
		if err != nil {
			return false, fmt.Errorf("pipeline: insert map row: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return false, nil // already claimed; task insert rolls back
		}
	}
	// ADR-0016 R-04: a repo explicitly configured with `gate: "none"` must
	// be visible as a PER-TASK fact at claim time, not a silent config flip.
	// Resolve from the ticket's repo label and record one observation in the
	// SAME claim transaction; unknown slugs/config errors are left for the
	// worktree provisioning path (R-03) to refuse loudly — this leg never
	// changes the claim into a failure.
	gateSlug, gateProfile := claimGateProfile(iss, worktree)
	if gateProfile == GateProfileNone {
		gateNote := fmt.Sprintf("Repo %q has gate profile %q in %s: the merge build/test legs are explicitly skipped for this task; the independent review round is the gate. This is per-repo operator config, not a global off-switch.", gateSlug, GateProfileNone, ReposEnv)
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, 'pipeline', 'observation', $2)
		`, taskID, gateNote); err != nil {
			return false, fmt.Errorf("pipeline: recording gate profile observation: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("pipeline: commit claim: %w", err)
	}
	if gateProfile == GateProfileNone {
		log.Printf("pipeline: claim %s: repo %q gate profile %s (%s) — merge build/test legs will be skipped (explicit per-repo config)", iss.Key, gateSlug, GateProfileNone, ReposEnv)
	}
	return true, nil
}

// claimGateProfile resolves the merge-gate profile named by the ticket's
// `repo:<slug>` label. Label-free tickets use the deployment default (`go`).
// Config errors do NOT fail the claim here: R-03's worktree resolver owns the
// loud unknown-slug/config refusal; this helper only surfaces the explicit
// `none` opt-out as a claim observation.
//
// The merge gate is worktree-authoritative (gateProfileForWorktree). Since
// R-03 provisions the worktree from this same registry entry, the two agree
// by construction on a normal claim. A hand-provisioned/pre-ADR worktree can
// still belong to a different repo: recording "gate none" then would be a
// per-task fact the merge gate immediately contradicts. So a `none` label is
// observed only when the actual worktree belongs to the same repo; a mismatch
// is logged loudly and the gate follows the worktree.
func claimGateProfile(iss Issue, worktree *string) (slug, profile string) {
	slug, _ = iss.RepoSlug()
	if slug == "" {
		return "", GateProfileGo
	}
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		log.Printf("pipeline: claim %s: gate profile: %v — claim continues; worktree provisioning is the loud config path", iss.Key, err)
		return slug, ""
	}
	e, err := reg.Resolve(slug)
	if err != nil {
		// Unknown slug: R-03 refuses at worktree provisioning with a precise
		// observation. Here the claim stays unchanged.
		return slug, ""
	}
	if e.Gate == GateProfileNone && worktree != nil {
		root, err := git.CommonDir(*worktree)
		switch {
		case err != nil:
			log.Printf("pipeline: claim %s: repo %q declares gate profile %s, but worktree %s is not resolvable (%v) — recording the label-declared skip; the merge gate follows the actual worktree", iss.Key, slug, GateProfileNone, *worktree, err)
		case !sameRepoRoot(root, e.Path):
			log.Printf("pipeline: claim %s: repo %q declares gate profile %s, but worktree %s belongs to %s — not recording a gate-skip observation; the merge gate follows the actual worktree (R-03 provisions from this registry entry)", iss.Key, slug, GateProfileNone, *worktree, root)
			return slug, GateProfileGo
		}
	}
	return slug, e.Gate
}

// sameRepoRoot compares a worktree's common dir with a registry path after
// canonicalizing both. The registry path is operator-authored and may be a
// symlink or carry a trailing slash; the worktree root comes from git and
// may already be resolved. A non-git/unreadable path falls back to a clean
// string compare so a mismatch is still a mismatch (never a silent match).
func sameRepoRoot(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	if root, err := git.CommonDir(b); err == nil && filepath.Clean(root) == filepath.Clean(a) {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// RunBridge polls the ticket system on cfg.Interval and claims every
// unmapped intake issue. Tick errors are logged and the loop continues; the
// process ctx cancels it.
func RunBridge(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, cfg TicketsConfig) error {
	if cfg.Interval <= 0 {
		cfg.Interval = 60 * time.Second
	}

	// MAQ-13: resolve the deployment worktree repo root once. Unresolvable
	// (no MAQUINISTA_TICKETS_REPO, cwd not a checkout) is logged once here —
	// label-free claims then go out without a worktree and the task
	// scheduler parks each one needs-human, so the failure stays loud
	// without looping. Labeled tickets resolve their own repo below.
	if cfg.Repo == "" {
		if r, err := WorktreeRepo(); err != nil {
			log.Printf("pipeline: worktree repo root unresolved (%v); claims will park needs-human — set %s", err, WorktreeRepoEnv)
		} else {
			cfg.Repo = r
			log.Printf("pipeline: worktree repo root %s", cfg.Repo)
		}
	}
	log.Printf("pipeline: bridge polling team %s every %s (project %q, provider %s)", cfg.TeamID, cfg.Interval, cfg.Project, cfg.Provider)
	if cfg.Promote.Enabled {
		log.Printf("pipeline: backlog promotion ON (interval %s, burst %d, repeat %s, idle-fill %s, dry-run %v, max-live %d)",
			cfg.Promote.effectiveInterval(), cfg.Promote.BurstCap, cfg.Promote.RepeatWindow,
			cfg.Promote.IdleFill, cfg.Promote.DryRun, cfg.Promote.MaxLive)
	} else {
		log.Printf("pipeline: backlog promotion OFF (observability only; set MAQUINISTA_PROMOTE=on to admit)")
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	// nextPromote is anchored to the tick's start, not to the instant the
	// promotion pass finishes. With the default equal to the bridge interval,
	// stamping "now" after the pass would make the next tick look a few ms
	// early and push promotion to every second tick (120 s), defeating the
	// 60 s refill contract.
	var nextPromote time.Time
	promoteUnsupported := false
	for {
		tickStart := time.Now()
		// MAQ-93: the heartbeat makes bridge health a fact, not an inference
		// from board lateness (the MAQ-60 "bridge stall" false positive: an
		// operator card in Todo is the designed resting state, not an outage).
		bridgePollStart(ctx, pool)
		seen, claimed, err := claimReady(ctx, pool, prov, cfg)
		recordBridgeTick(ctx, pool, cfg.Provider, cfg.Interval, seen, claimed, err)
		if err != nil {
			log.Printf("pipeline: claim tick: %v", err)
		}
		// ADR-0023: claim first, then refill. The interval knob throttles the
		// admission pass without touching the intake poll. With the flag off
		// this still records candidates/slots/hold_reason (G7 on day one).
		if !promoteUnsupported && (nextPromote.IsZero() || !tickStart.Before(nextPromote)) {
			res, perr := promoteBacklog(ctx, pool, prov, cfg, seen, tickStart)
			if errors.Is(perr, ErrUnsupported) {
				promoteUnsupported = true
				log.Printf("pipeline: promotion disabled — provider %s cannot read/promote Backlog: %v", cfg.Provider, perr)
			} else {
				if perr != nil {
					log.Printf("pipeline: promotion tick: %v", perr)
				}
				recordPromotionTick(ctx, pool, res)
				// The starvation note is a write like any promotion. Gate it
				// on promotion being on (and not a dry run) so M0's
				// default-off deployment stays behavior-identical to the
				// pre-ADR bridge: counters are added, notes are not.
				if perr == nil && cfg.Promote.Enabled && !cfg.Promote.DryRun {
					if herr := promoteHoldPass(ctx, pool, cfg.Promote); herr != nil {
						log.Printf("pipeline: promotion hold pass: %v", herr)
					}
					if aerr := promoteStarvationPass(ctx, pool, cfg.Promote.Alarm); aerr != nil {
						log.Printf("pipeline: promotion starvation pass: %v", aerr)
					}
					// ADR-0033 D2.5/D2.6: unreadable relation graphs and cycles
					// are operator-actionable chain holds, one note per episode.
					if aerr := promoteChainAlarmPass(ctx, pool); aerr != nil {
						log.Printf("pipeline: chain hold alarm pass: %v", aerr)
					}
				}
			}
			nextPromote = tickStart.Add(cfg.Promote.effectiveInterval())
		}
		// ADR-0017 OC-2: the operator-watcher leg rides the same bridge tick.
		// It is a separate human queue — a watcher failure is logged but does
		// not mark the intake poll failed (the claim tick already succeeded).
		if src, ok := prov.(OperatorQueueSource); ok {
			if _, werr := WatchOperatorQueue(ctx, pool, src, cfg.TeamID, OperatorWatchConfig{
				Aging:        cfg.OperatorAging,
				AnomalyGrace: cfg.OperatorAnomalyGrace,
			}); werr != nil {
				log.Printf("pipeline: operator watcher tick: %v", werr)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// claimReady is one intake tick: fetch intake issues, claim the unmapped
// ones. Returns (seen, claimed, err): seen is the size of the claimable
// intake queue (the heartbeat's `issues_seen`), claimed the rows actually
// created this tick — the heartbeat's stall diagnosis reads both.
func claimReady(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, cfg TicketsConfig) (int, int, error) {
	issues, err := prov.IntakeIssues(ctx, cfg.TeamID)
	if err != nil {
		return 0, 0, fmt.Errorf("fetching intake issues: %w", err)
	}
	// ADR-0033 G2 defense in depth: a blocked Todo card stays Todo with no
	// task. Intake fails closed too — an unreadable relation graph claims
	// nothing this tick (the card is not an error, it is held).
	guardable := make([]Issue, 0, len(issues))
	for _, iss := range issues {
		if ValidateIntakeIssue(iss) == nil {
			guardable = append(guardable, iss)
		}
	}
	blocked := map[string]string{}
	if len(guardable) > 0 {
		verdicts, _, berr := blockedVerdicts(ctx, pool, prov, guardable)
		if berr != nil {
			log.Printf("pipeline: intake chain guard failed CLOSED — no Todo card is claimable this tick: %v", berr)
			return len(issues), 0, nil
		}
		blocked = verdicts
	}
	claimed := 0
	for _, iss := range issues {
		// MAQ-366/MAQ-434: reject cards without a machine queue label before
		// provisioning anything. The intake query already filters on the queue
		// label, but the validator is the deterministic boundary for every
		// provider. A missing priority is NOT rejected: claimIssue self-heals
		// it at the default and records the fact on the task, so the card can
		// never sit in Todo with no task (the ops-validator's stall shape).
		if err := ValidateIntakeIssue(iss); err != nil {
			log.Printf("pipeline: intake validator rejected %s (%s): %v", iss.Key, iss.Title, err)
			continue
		}
		if reason := blocked[iss.ID]; reason != "" {
			log.Printf("pipeline: intake chain guard: %s (%s) stays Todo — %s", iss.Key, iss.Title, reason)
			continue
		}
		plan := planClaimWorktree(cfg, iss)
		var created bool
		var err error
		// Reclaim any mapping whose task no longer owns the pipeline (done,
		// failed, pending_approval, …): a card in Todo is intake again. This
		// is the board-side re-entry transition — without it the map row
		// (the single-owner claim) silently blocks the issue forever, exactly
		// the MAQ-86/MAQ-358 shape (Todo + pipeline label, no live task).
		status, note := "ready", ""
		if plan.parkNote != "" {
			status, note = "pending_approval", plan.parkNote
		}
		created, err = claimIssue(ctx, pool, iss, cfg.TeamID, cfg.Project, plan.worktree, status, note, true)
		if err != nil {
			log.Printf("pipeline: claim %s: %v", iss.Key, err)
			continue
		}
		if created {
			claimed++
			switch {
			case plan.parkNote != "":
				log.Printf("pipeline: claimed %s (%s) pending_approval — claim refused: %s", iss.Key, iss.Title, plan.parkNote)
			case plan.worktree != nil:
				log.Printf("pipeline: claimed %s (%s) with worktree %s (branch %s)", iss.Key, iss.Title, *plan.worktree, SlugFromKey(iss.Key))
			default:
				log.Printf("pipeline: claimed %s (%s) WITHOUT worktree — scheduler will park it needs-human", iss.Key, iss.Title)
			}
		}
	}
	return len(issues), claimed, nil
}

// claimPlan is the per-ticket worktree decision: a provisioned worktree, a
// refusal note (claim as pending_approval), or neither (best-effort failure —
// the task scheduler parks it needs-human).
type claimPlan struct {
	worktree *string
	parkNote string
}

// planClaimWorktree resolves and provisions the ticket's worktree (ADR-0016
// R-03). A `repo:<slug>` label resolves through MAQUINISTA_REPOS; an unknown
// slug (or malformed registry) is NEVER guessed around — it becomes a
// pending_approval claim with the precise observation. A configured base that
// does not resolve is an ordinary provisioning failure (best effort: claim
// without a worktree, scheduler parks needs-human). Label-free tickets keep
// the deployment repo + MAQ-13 behavior byte-for-byte.
func planClaimWorktree(cfg TicketsConfig, iss Issue) claimPlan {
	slug, labeled := iss.RepoSlug()
	if !labeled {
		if cfg.Repo == "" {
			return claimPlan{}
		}
		dir, err := EnsureIssueWorktree(cfg.Repo, iss)
		if err != nil {
			log.Printf("pipeline: claim %s: worktree: %v (claiming without — will park needs-human)", iss.Key, err)
			return claimPlan{}
		}
		return claimPlan{worktree: &dir}
	}

	reg := cfg.Repos
	if reg == nil {
		var err error
		reg, err = RepoRegistryFromEnv()
		if err != nil {
			return claimPlan{parkNote: fmt.Sprintf("repo:%s label present but %s is invalid: %v — fix the registry entry, then requeue this task: the requeue re-reads the registry, provisions the worktree and only then returns the task to ready (%s; claim refused, never guessed)", slug, ReposEnv, err, RegistryReadFreshness())}
		}
	}
	entry, err := reg.Resolve(slug)
	if err != nil {
		return claimPlan{parkNote: fmt.Sprintf("repo:%s label names unknown slug %q (no %s entry) — add the registry entry, then requeue this task: the requeue re-reads the registry, provisions the worktree and only then returns the task to ready (%s; claim refused, never guessed): %v", slug, slug, ReposEnv, RegistryReadFreshness(), err)}
	}
	dir, err := EnsureIssueWorktreeFrom(entry.Path, entry.Base, iss)
	if err != nil {
		log.Printf("pipeline: claim %s: foreign worktree %s (base %s): %v (claiming without — will park needs-human)", iss.Key, entry.Path, entry.Base, err)
		return claimPlan{}
	}
	return claimPlan{worktree: &dir}
}
