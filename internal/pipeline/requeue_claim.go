package pipeline

// Sanctioned re-entry for a claim refused before any worktree existed
// (ADR-0016 R-03 recovery). The park note used to tell the operator to "fix
// the registry entry, then requeue this task" — but a plain requeue only
// flipped pending_approval → ready, and a ready task with a NULL worktree is
// exactly what the scheduler refuses and parks again. The advice was a loop:
// ready → claim refused → pending_approval → ready … with no path out except
// a hand-written DB UPDATE, which AGENTS.md forbids. This is that path, as a
// guarded state-machine transition instead of an operator workaround:
//
//	pending_approval (worktree NULL)
//	  → re-read the registry (fresh, per attempt)
//	  → resolve the task's recorded repo:<slug>
//	  → provision the sibling worktree
//	  → pending_approval → ready WITH worktree_path set, atomically
//
// Every failure leaves the task parked and names precisely what is still
// wrong (unknown slug, invalid registry, unprovisionable repo), so a second
// attempt has something new to act on. Tasks that already have a worktree
// (review/fixer parks) take the ordinary requeue unchanged.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// RequeueOutcome reports what a sanctioned requeue did, for the CLI line and
// for tests: whether the worktree had to be provisioned, from which repo.
type RequeueOutcome struct {
	TaskID       string
	RepoSlug     string
	WorktreePath string
	Provisioned  bool
}

// RequeueParkedClaim moves a pending_approval task back to ready, rejecting
// nothing it cannot prove it fixed. A task parked with a worktree is requeued
// as before. A task parked WITHOUT one (a refused claim) is only requeued
// after the registry re-resolves and the worktree exists on disk — otherwise
// the call fails with the reason and the task stays parked.
func RequeueParkedClaim(ctx context.Context, pool *pgxpool.Pool, taskID, requeuedBy string) (RequeueOutcome, error) {
	var (
		title    string
		status   string
		worktree *string
		rawMeta  []byte
	)
	err := pool.QueryRow(ctx, `
		SELECT title, status, worktree_path, coalesce(metadata::text, '{}')
		FROM   tasks
		WHERE  id = $1
	`, taskID).Scan(&title, &status, &worktree, &rawMeta)
	if err != nil {
		if err == pgx.ErrNoRows {
			return RequeueOutcome{}, fmt.Errorf("task %q not found", taskID)
		}
		return RequeueOutcome{}, fmt.Errorf("loading task %q: %w", taskID, err)
	}
	if status != "pending_approval" {
		return RequeueOutcome{}, fmt.Errorf("task %q is not pending_approval — requeue only undoes the needs-human park", taskID)
	}

	// Worktree already provisioned (review park, fixer park, rerun): the
	// ordinary escape, unchanged — the next round updates the same PR.
	if worktree != nil && *worktree != "" {
		if err := db.RequeueTask(pool, taskID, requeuedBy); err != nil {
			return RequeueOutcome{}, err
		}
		return RequeueOutcome{TaskID: taskID, WorktreePath: *worktree}, nil
	}

	var meta map[string]any
	if len(rawMeta) > 0 {
		if err := json.Unmarshal(rawMeta, &meta); err != nil {
			return RequeueOutcome{}, fmt.Errorf("task %q: unreadable metadata: %w", taskID, err)
		}
	}
	slug, _ := meta["repo_slug"].(string)
	if slug == "" {
		return RequeueOutcome{}, fmt.Errorf(
			"task %q is parked without a worktree and without a recorded repo:<slug> — nothing to resolve; "+
				"give the ticket a repo:<slug> label and re-file it, or provision the worktree by hand and requeue", taskID)
	}
	// Prefer the key claimIssue recorded in metadata (the value it actually
	// wrote); rows predating that field fall back to the "[KEY] Title" prefix
	// claimIssue itself wrote. Never derive it from anything else.
	key, _ := meta["issue_key"].(string)
	if key == "" {
		key = IssueKeyFromTaskTitle(title)
	}
	if key == "" {
		return RequeueOutcome{}, fmt.Errorf(
			"task %q: no issue key in the title or metadata — cannot name the worktree branch", taskID)
	}

	// Fresh read per attempt, deliberately: a recovery is precisely the
	// moment the operator changed the registry, and a cached copy would
	// re-report the failure it was called to fix.
	reg, err := RepoRegistryFromEnv()
	if err != nil {
		return RequeueOutcome{}, fmt.Errorf(
			"re-reading %s: %w (%s) — task stays parked", ReposEnv, err, RegistryReadFreshness())
	}
	entry, err := reg.Resolve(slug)
	if err != nil {
		return RequeueOutcome{}, fmt.Errorf(
			"repo:%s still unresolved: %w (%s) — task stays parked", slug, err, RegistryReadFreshness())
	}

	dir, err := EnsureIssueWorktreeFrom(entry.Path, entry.Base, Issue{Key: key, Title: title})
	if err != nil {
		return RequeueOutcome{}, fmt.Errorf(
			"provisioning worktree for %s from %s (base %q): %w — task stays parked", key, entry.Path, entry.Base, err)
	}

	note := fmt.Sprintf(
		"requeued to ready by %s — pending_approval→ready with worktree %s provisioned from repo:%s (%s, base %q): "+
			"the registry problem behind the refused claim is fixed (ADR-0016 R-03 recovery, no hand-written UPDATE)",
		requeuedBy, dir, slug, entry.Path, entry.Base)
	if err := db.RequeueTaskProvisioned(pool, taskID, requeuedBy, dir, note); err != nil {
		return RequeueOutcome{}, err
	}
	return RequeueOutcome{TaskID: taskID, RepoSlug: slug, WorktreePath: dir, Provisioned: true}, nil
}

// IssueKeyFromTaskTitle recovers the issue key from the "[KEY] Title" form
// claimIssue writes. Parked rows predating the metadata fields still carry
// it there, and the branch slug derives from the key — so this is a read of
// a value the pipeline itself wrote, not a guess.
func IssueKeyFromTaskTitle(title string) string {
	t := strings.TrimSpace(title)
	if !strings.HasPrefix(t, "[") {
		return ""
	}
	end := strings.Index(t, "]")
	if end <= 1 {
		return ""
	}
	return t[1:end]
}
