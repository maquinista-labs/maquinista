// ADR-0031 VG-2: shadow-mode instrumentation for the dirty-tree gate at
// done. Log-only by contract — the transition below runs whether the shadow
// verdict says clean, would-refuse or bypassed. The verdict is stored as a
// `shadow_done` task_context row so the weekly precision review can count it
// without scraping daemon logs.
package db

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/verification"
)

// ShadowDoneCheck evaluates D1/D2 for a done attempt and records the result.
// It is best-effort: a read/write failure must never affect the real done
// transition, so every error is logged and swallowed.
func ShadowDoneCheck(ctx context.Context, pool *pgxpool.Pool, taskID, agentID string) {
	if pool == nil || taskID == "" {
		return
	}
	var worktree *string
	var claimedAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT worktree_path, claimed_at FROM tasks WHERE id = $1
	`, taskID).Scan(&worktree, &claimedAt); err != nil {
		log.Printf("verification: shadow done %s: task read failed: %v", taskID, err)
		return
	}
	wt := strings.TrimSpace(deref(worktree))
	if wt == "" {
		return // plain task: D1 has no worktree to inspect
	}

	episode := time.Time{}
	if claimedAt != nil {
		episode = *claimedAt
	}
	// A fixer round is its own episode; dispatch's silent-success signal
	// uses the latest fix context, so the shadow uses the same start
	// whenever it is newer than the claim.
	var fixAt *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT MAX(created_at) FROM task_context
		WHERE task_id = $1 AND kind = 'fix'
	`, taskID).Scan(&fixAt); err != nil {
		log.Printf("verification: shadow done %s: fix episode read failed: %v", taskID, err)
	}
	if fixAt != nil && fixAt.After(episode) {
		episode = *fixAt
	}

	var prHead *string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'pr_head'
		ORDER BY created_at DESC, id DESC LIMIT 1
	`, taskID).Scan(&prHead); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Printf("verification: shadow done %s: PR head read failed: %v", taskID, err)
	}

	v := verification.EvaluateDone(wt, episode, deref(prHead))
	row := map[string]any{
		"verdict":          v.Verdict,
		"worktree":         v.Worktree,
		"dirty_files":      v.DirtyFiles,
		"bypass":           v.Bypass,
		"episode_start":    v.EpisodeStart.Format(time.RFC3339),
		"worktree_head":    v.WorktreeHead,
		"recorded_pr_head": v.RecordedPRHead,
	}
	if v.Err != "" {
		row["error"] = v.Err
	}
	payload, _ := json.Marshal(row)
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'shadow_done', $3)
	`, taskID, agentID, string(payload)); err != nil {
		log.Printf("verification: shadow done %s: record failed: %v", taskID, err)
	}
	log.Printf("verification: shadow done task=%s agent=%s verdict=%s bypass=%s dirty=%d%s",
		taskID, agentID, v.Verdict, v.Bypass, len(v.DirtyFiles),
		dirtyList(v.DirtyFiles))
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func dirtyList(files []string) string {
	if len(files) == 0 {
		return ""
	}
	return " files=" + strings.Join(files, ",")
}
