package db

// Run-log read paths (ADR-0016 R-08, decision 7): the task_run_logs row is
// the system of record for pipeline process evidence. Writes ride the
// guarded done-transition inside internal/pipeline (exactly-once);
// this file is the read surface for the CLI (`maquinista runlog
// list|show|export`) and, at the MAQ-58 hook point, the dashboard
// task-detail view.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RunLog is one task_run_logs row plus the human-facing joins (issue key,
// title) the list/show surfaces render.
type RunLog struct {
	TaskID    string    `json:"task_id"`
	IssueKey  *string   `json:"issue_key,omitempty"`
	Title     string    `json:"title"`
	RepoSlug  string    `json:"repo_slug"`
	PRURL     string    `json:"pr_url"`
	Branch    string    `json:"branch"`
	Verdict   string    `json:"verdict"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

const runLogSelectSQL = `
SELECT r.task_id, m.issue_key, t.title,
       r.repo_slug, r.pr_url, r.branch, r.verdict, r.body, r.created_at
FROM   task_run_logs r
JOIN   tasks t ON t.id = r.task_id
LEFT JOIN ticket_issue_map m ON m.task_id = r.task_id
`

// RunLogForTask returns the task's run-log row, or nil when the task has
// none (never captured — pre-R-08 task, or the done transition has not
// landed yet).
func RunLogForTask(pool *pgxpool.Pool, taskID string) (*RunLog, error) {
	var r RunLog
	err := pool.QueryRow(context.Background(), runLogSelectSQL+`
WHERE  r.task_id = $1
`, taskID).Scan(&r.TaskID, &r.IssueKey, &r.Title,
		&r.RepoSlug, &r.PRURL, &r.Branch, &r.Verdict, &r.Body, &r.CreatedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("runlog for task: %w", err)
	}
	return &r, nil
}

// RunLogList returns the newest run-log rows (joined for display).
func RunLogList(pool *pgxpool.Pool, limit int) ([]RunLog, error) {
	if limit <= 0 {
		limit = 25
	}
	rows, err := pool.Query(context.Background(), runLogSelectSQL+`
ORDER BY r.created_at DESC
LIMIT $1
`, limit)
	if err != nil {
		return nil, fmt.Errorf("runlog list: %w", err)
	}
	defer rows.Close()
	var out []RunLog
	for rows.Next() {
		var r RunLog
		if err := rows.Scan(&r.TaskID, &r.IssueKey, &r.Title,
			&r.RepoSlug, &r.PRURL, &r.Branch, &r.Verdict, &r.Body, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("runlog list scan: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
