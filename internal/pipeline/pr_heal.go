package pipeline

// Poisoned-PR self-heal (MAQ-485). A task row can end up with a pull URL
// whose number is not positive (/pull/0) while the real PR exists on the
// task branch. Treating that as a real PR makes the dispatch tick run
// `gh pr view 0` forever: exit 1, candidate refused, retry with no cap.
//
// The heal runs before the PR-head sync in both legs. It only triggers for
// the non-positive-number sentinel — a genuinely stale or unknown head is
// still the sync's refusal class. Adoption is branch-first then key, exactly
// like openPRForTask, but it never creates a PR: if no existing PR can be
// adopted the failure flows into the leg's bounded retry ledger and parks
// the task instead of spinning.

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
)

// healPoisonedPRURL re-records a non-positive pull URL from the existing PR
// on the task branch (or ticket key). Returns healed=true when the row was
// rewritten. A non-poisoned or absent pr_url is a no-op; every other outcome
// (no PR to adopt, gh/git failure, nil runner) is an error for the dispatch
// leg to count toward its retry cap.
func healPoisonedPRURL(ctx context.Context, pool *pgxpool.Pool, g GhRunner, taskID, worktree string) (healed bool, err error) {
	var rawURL string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(pr_url, '') FROM tasks WHERE id = $1`, taskID).Scan(&rawURL); err != nil {
		return false, fmt.Errorf("load pr_url: %w", err)
	}
	if rawURL == "" {
		return false, nil
	}
	if _, parseErr := prFromPullURL(rawURL); parseErr == nil || !errors.Is(parseErr, ErrPRNumberNotPositive) {
		return false, nil // no PR, or a dangling URL the sync leg already handles
	}
	if g == nil {
		return false, fmt.Errorf("poisoned pr_url %q cannot be healed without GitHub access", rawURL)
	}
	url, err := adoptPRForTask(ctx, g, taskID, worktree, "", taskIssueKey(ctx, pool, taskID))
	if err != nil {
		return false, fmt.Errorf("heal poisoned pr_url %q: %w", rawURL, err)
	}
	tag, err := pool.Exec(ctx, `
		UPDATE tasks
		SET    pr_url = $2, pr_state = 'open'
		WHERE  id = $1 AND pr_url = $3
	`, taskID, url, rawURL)
	if err != nil {
		return false, fmt.Errorf("re-record healed pr_url: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil // raced with another writer; the next tick re-reads
	}
	log.Printf("pipeline: dispatch: healed poisoned pr_url on %s: %q → %q", taskID, rawURL, url)
	return true, nil
}
