package pipeline

// PR-head checkout sync (MAQ-435). A reviewer/fixer leg judges the files in
// the task worktree, but the pushed PR head is the artifact the merge queue
// will land. A host checkout can drift: a merger rebase, a guest leg's push
// through the relay, or an earlier fixer generation all move origin/<branch>
// while the local worktree keeps an older tree. Judging that checkout wastes
// rounds on findings the PR head already fixed (MAQ-383 rounds 5-7).
//
// Before either leg spawns, resolve the task PR's immutable headRefOid,
// fetch origin, verify the object arrived, then reset --hard to it. The SHA
// is recorded as a per-agent task_context row (kind pr_head) so the verdict
// comment names exactly the tree the reviewer read. A leg that cannot be
// synced (gh/git failure, object missing, reset failure) is refused this
// tick instead of judging an unknown tree; the next dispatch tick retries.
//
// Fixture worktrees (the dispatch tests' /tmp paths), runners without the
// optional PRHeadSHA surface (older test doubles), and tasks without a PR
// keep the legacy path: no PR head to sync to, so no sync is attempted.

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// prHeadKind is the task_context kind carrying the head SHA a leg was synced
// to (one row per spawned reviewer/fixer agent).
const prHeadKind = "pr_head"

// syncWorktreeToPRHead materializes the PR's headRefOid in the task
// worktree. applied=true means the checkout now points exactly at sha;
// applied=false with nil error means there was nothing to sync (fixture,
// no PR, or a test double without the head-SHA surface). A non-nil error is
// a refusal: the caller must not spawn the leg against that worktree.
func syncWorktreeToPRHead(ctx context.Context, q queryRow, g GhRunner, taskID, worktree string) (sha string, applied bool, err error) {
	wt := strings.TrimSpace(worktree)
	if wt == "" || g == nil {
		return "", false, nil
	}
	if _, statErr := os.Stat(wt); statErr != nil {
		return "", false, nil // fixture or already-gone path: no repo to sync
	}
	if _, repoErr := git.RepoRoot(wt); repoErr != nil {
		return "", false, nil // non-git fixture
	}
	h, ok := g.(prHeadSHARunner)
	if !ok {
		return "", false, nil // legacy/test double: no head-SHA surface to trust
	}
	pr, hasPR, err := taskPR(ctx, q, taskID)
	if err != nil {
		return "", false, fmt.Errorf("PR lookup for worktree sync: %w", err)
	}
	if !hasPR {
		return "", false, nil // no PR yet — nothing to sync the checkout to
	}
	sha, err = h.PRHeadSHA(ctx, pr)
	if err != nil {
		return "", false, fmt.Errorf("PR #%d head sha: %w", pr, err)
	}
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return "", false, nil // a double's empty head is "no surface", not a refusal
	}
	if err := git.Fetch(wt, "origin"); err != nil {
		return "", false, fmt.Errorf("fetch origin for PR head %s: %w", shortSHA(sha), err)
	}
	exists, err := git.RefExists(wt, sha+"^{commit}")
	if err != nil {
		return "", false, fmt.Errorf("verify PR head %s: %w", shortSHA(sha), err)
	}
	if !exists {
		return "", false, fmt.Errorf("PR head %s is not present after fetching origin", shortSHA(sha))
	}
	if err := git.ResetHardTo(wt, sha); err != nil {
		return "", false, fmt.Errorf("materialize PR head %s: %w", shortSHA(sha), err)
	}
	head, err := git.RevParse(wt, "HEAD")
	if err != nil {
		return "", false, fmt.Errorf("verify checkout at PR head %s: %w", shortSHA(sha), err)
	}
	if head != sha {
		return "", false, fmt.Errorf("worktree HEAD %s != PR head %s after sync", shortSHA(head), shortSHA(sha))
	}
	return sha, true, nil
}

// recordPRHead stores the SHA a leg's checkout was synced to, keyed to its
// agent. Best-effort: a failed write costs the verdict comment its SHA
// annotation (and the next tick re-syncs), never the round.
func recordPRHead(ctx context.Context, pool *pgxpool.Pool, taskID, agentID, sha string) {
	if sha == "" || agentID == "" {
		return
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, agentID, prHeadKind, sha); err != nil {
		log.Printf("pipeline: dispatch: record PR head %s for %s: %v (verdict comment will omit the SHA)", shortSHA(sha), agentID, err)
	}
}

// prHeadForAgent returns the SHA recorded when agent was spawned/synced to
// the PR head ("" when the leg ran on a fixture or without a PR).
func prHeadForAgent(ctx context.Context, q queryRow, taskID, agentID string) string {
	var sha *string
	if err := q.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND agent_id = $2 AND kind = $3
		ORDER BY created_at DESC, id DESC LIMIT 1
	`, taskID, agentID, prHeadKind).Scan(&sha); err != nil || sha == nil {
		return ""
	}
	return strings.TrimSpace(*sha)
}
