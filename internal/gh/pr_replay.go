package gh

// Shadow-mode replay reads (ADR-0031 VG-2). These are the read-only PR
// surfaces the `maquinista verify replay` command needs; they do not post,
// edit, or merge anything.
import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
)

// MergedPR is one row of the merged-PR replay window.
type MergedPR struct {
	Number   int
	Title    string
	URL      string
	MergedAt string
}

// MergedPRs lists the most recently merged pull requests (newest first, as
// gh returns them). limit is clamped to at least 1 by the caller.
func (Runner) MergedPRs(ctx context.Context, limit int) ([]MergedPR, error) {
	if limit <= 0 {
		limit = 30
	}
	out, err := exec.CommandContext(ctx, "gh", "pr", "list",
		"--state", "merged", "--limit", fmt.Sprint(limit),
		"--json", "number,title,url,mergedAt").Output()
	if err != nil {
		return nil, fmt.Errorf("gh pr list --state merged: %w", err)
	}
	var prs []MergedPR
	if err := json.Unmarshal(out, &prs); err != nil {
		return nil, fmt.Errorf("gh pr list merged payload: %w", err)
	}
	return prs, nil
}

// PRDiff returns the PR's unified diff exactly as `gh pr diff` prints it.
func (Runner) PRDiff(ctx context.Context, pr int) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "diff", fmt.Sprint(pr)).Output()
	if err != nil {
		return "", fmt.Errorf("gh pr diff %d: %w", pr, err)
	}
	return string(out), nil
}

