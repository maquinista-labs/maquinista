package pipeline

// Intake half of the ticket bridge (ADR-0005/0006): ticket-system issues in
// the intake queue become maquinista task rows the task-scheduler can claim.
// The ticket_issue_map INSERT is the single-owner claim; workers spawned for
// these rows are EX-02 scope and never talk to the ticket system. All
// provider specifics live behind TicketProvider.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// TicketsConfig is the operator env contract for the bridge (ADR-0006).
type TicketsConfig struct {
	Provider string
	APIKey   string
	TeamID   string
	Project  string
	Interval time.Duration
	// Repo is the repo root sibling worktrees are provisioned from
	// (MAQ-13). Empty → RunBridge resolves WorktreeRepo() once at startup;
	// still empty → claims go out without a worktree and park needs-human.
	Repo string
	// Approvers lists the ticket-system identities (email or display name,
	// case-insensitive) allowed to drive comment verbs (MAQ-11). Empty is
	// fail-closed: no comment ever approves.
	Approvers []string
}

// Enabled reports whether the bridge should run: both the credential and the
// team are required. Anything else is a logged no-op at startup.
func (c TicketsConfig) Enabled() bool { return c.APIKey != "" && c.TeamID != "" }

// FromEnv reads the env contract. The MAQUINISTA_TICKETS_* namespace is
// provider-neutral; the provider itself resolves its own credential
// fallbacks (the Linear provider additionally honors the legacy Linear env key).
func FromEnv() TicketsConfig {
	cfg := TicketsConfig{
		Provider: os.Getenv("MAQUINISTA_TICKETS_PROVIDER"),
		APIKey:   os.Getenv("MAQUINISTA_TICKETS_API_KEY"),
		TeamID:   os.Getenv("MAQUINISTA_TICKETS_TEAM_ID"),
		Project:  os.Getenv("MAQUINISTA_TICKETS_PROJECT"),
		Repo:     os.Getenv(WorktreeRepoEnv),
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
	return cfg
}

// HealTaskPriority is the tasks.priority claimed for heal-labeled intake
// issues (MAQ-221). The schema default is 5 and DispatchOne orders by
// priority DESC — doctor findings queue ahead of ordinary work without
// monopolizing the scheduler.
const HealTaskPriority = 7

// ClaimIssue inserts, in one transaction, the task row (status "ready",
// worktree_path = worktree when non-nil) and the ticket_issue_map row
// (pending_state canonical "In Progress"). The map row's PK makes the INSERT
// the claim: a conflict rolls the whole transaction back and reports
// created=false. Queue class travels on the claim (MAQ-221): heal-labeled
// issues claim as healer-role tasks at HealTaskPriority; everything else
// claims as a plain implementor task at the schema default.
func ClaimIssue(ctx context.Context, pool *pgxpool.Pool, iss Issue, teamID, project string, worktree *string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("pipeline: begin claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after commit

	taskID := uuid.NewString()
	priority := 5
	meta := map[string]any{"ticket_issue_id": iss.ID, "ticket_url": iss.URL}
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
		VALUES ($1, $2, $3, 'ready', $4, $5, $6, $7::jsonb)`,
		taskID, fmt.Sprintf("[%s] %s", iss.Key, iss.Title), iss.Description, project,
		worktree, priority, string(metaJSON),
	); err != nil {
		return false, fmt.Errorf("pipeline: insert task: %w", err)
	}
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
// The merge gate is worktree-authoritative (gateProfileForWorktree). Until
// R-03 provisions worktrees from the label's registry entry, this base can
// hand a labeled ticket a deployment-repo worktree: recording "gate none"
// then would be a per-task fact the merge gate immediately contradicts. So a
// `none` label is observed only when the actual worktree belongs to the same
// repo; a mismatch is logged loudly and the gate follows the worktree (R-03
// makes the two agree by construction).
func claimGateProfile(iss Issue, worktree *string) (slug, profile string) {
	slug = iss.RepoSlug()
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
			log.Printf("pipeline: claim %s: repo %q declares gate profile %s, but worktree %s belongs to %s — not recording a gate-skip observation; the merge gate follows the actual worktree (R-03 aligns provisioning)", iss.Key, slug, GateProfileNone, *worktree, root)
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

	// MAQ-13: resolve the worktree repo root once. Unresolvable (no
	// MAQUINISTA_TICKETS_REPO, cwd not a checkout) is logged once here —
	// claims then go out without a worktree and the task scheduler parks
	// each one needs-human, so the failure stays loud without looping.
	if cfg.Repo == "" {
		if r, err := WorktreeRepo(); err != nil {
			log.Printf("pipeline: worktree repo root unresolved (%v); claims will park needs-human — set %s", err, WorktreeRepoEnv)
		} else {
			cfg.Repo = r
			log.Printf("pipeline: worktree repo root %s", cfg.Repo)
		}
	}
	log.Printf("pipeline: bridge polling team %s every %s (project %q, provider %s)", cfg.TeamID, cfg.Interval, cfg.Project, cfg.Provider)
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		// MAQ-93: the heartbeat makes bridge health a fact, not an inference
		// from board lateness (the MAQ-60 "bridge stall" false positive: an
		// operator card in Todo is the designed resting state, not an outage).
		bridgePollStart(ctx, pool)
		seen, claimed, err := claimReady(ctx, pool, prov, cfg)
		recordBridgeTick(ctx, pool, cfg.Provider, cfg.Interval, seen, claimed, err)
		if err != nil {
			log.Printf("pipeline: claim tick: %v", err)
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
	claimed := 0
	for _, iss := range issues {
		wt := ensureClaimWorktree(cfg, iss)
		created, err := ClaimIssue(ctx, pool, iss, cfg.TeamID, cfg.Project, wt)
		if err != nil {
			log.Printf("pipeline: claim %s: %v", iss.Key, err)
			continue
		}
		if created {
			claimed++
			if wt != nil {
				log.Printf("pipeline: claimed %s (%s) with worktree %s (branch %s)", iss.Key, iss.Title, *wt, SlugFromKey(iss.Key))
			} else {
				log.Printf("pipeline: claimed %s (%s) WITHOUT worktree — scheduler will park it needs-human", iss.Key, iss.Title)
			}
		}
	}
	return len(issues), claimed, nil
}

// ensureClaimWorktree provisions the sibling worktree for iss (MAQ-13).
// Best effort: nil on any failure — the task claims without a worktree_path
// and the task scheduler parks it needs-human exactly once (loud, no loop).
func ensureClaimWorktree(cfg TicketsConfig, iss Issue) *string {
	if cfg.Repo == "" {
		return nil
	}
	dir, err := EnsureIssueWorktree(cfg.Repo, iss)
	if err != nil {
		log.Printf("pipeline: claim %s: worktree: %v (claiming without — will park needs-human)", iss.Key, err)
		return nil
	}
	return &dir
}
