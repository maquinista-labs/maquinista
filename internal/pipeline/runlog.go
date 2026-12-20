package pipeline

// Run-log state (ADR-0016 R-08, decision 7): the run-log is pipeline
// process evidence — authored and reviewed, but state nonetheless; the DB
// is the system of record (ADR-0005), and the industry pattern agrees (CI
// keeps logs system-side and posts links). One task_run_logs row per task,
// captured by the guarded done-transition:
//
//   - Native task: row + `maquinista runlog export` file riding the
//     (already-existing) code PR — the file is GENERATED from the row, so
//     row and archive cannot drift.
//   - Foreign task: ZERO maquinista PRs — one deliverable PR in the target
//     repo; the maquinista side is the row + links.
//
// Exactly-once law (EX-06, same as the notifications whose emission sits
// inside the guarded transition): the INSERT rides the same transaction as
// the guarded done flip and is UNIQUE(task_id) + ON CONFLICT DO NOTHING —
// the first capture wins; retries, duplicate transitions and the manual
// mark-merged door are idempotent no-ops.

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// execer is the insert surface shared by *pgxpool.Pool and pgx.Tx — the
// capture must run inside the caller's done-transition transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// runLogFields is everything the row needs, composed BEFORE the done
// transaction opens (composition is best-effort reads; the transaction
// itself runs exactly two statements — the guarded flip and the insert).
type runLogFields struct {
	TaskID   string
	RepoSlug string
	PRURL    string
	Branch   string
	Verdict  string
	Body     string
}

// composeRunLog gathers the run-log fields for a task. Every read is
// best-effort: a missing worktree, an unmapped issue, an empty verdict
// history — each degrades its own field and never fails the capture (the
// transition must not become conditional on evidence composition). The
// caller passes the worktree path when it still exists (the gh merge flow
// captures before cleanup); "" resolves it from the task row.
func composeRunLog(ctx context.Context, pool *pgxpool.Pool, taskID, branch, mergeSHA, wt string) runLogFields {
	f := runLogFields{TaskID: taskID, Branch: branch}

	// Task row: title, PR, worktree, review state.
	var title, worktree string
	var rounds int
	err := pool.QueryRow(ctx, `
		SELECT title, COALESCE(pr_url, ''), COALESCE(worktree_path, ''),
		       review_rounds
		FROM tasks WHERE id = $1
	`, taskID).Scan(&title, &f.PRURL, &worktree, &rounds)
	if err != nil {
		log.Printf("pipeline: runlog: task row %s: %v (fields degrade)", taskID, err)
	}
	if wt == "" {
		wt = worktree
	}

	// Issue identity: the canonical [MAQ-n] key + the ticket URL.
	issueKey, ticketURL := taskIssueIdentity(ctx, pool, taskID)

	// Review timeline: the verdict rows the guarded verdict transitions
	// wrote, in order.
	verdicts := taskVerdictTimeline(ctx, pool, taskID)

	// Repo slug: owner/repo off the task worktree's origin remote.
	if wt != "" {
		if remote, err := git.RemoteURL(wt, "origin"); err == nil {
			f.RepoSlug = repoSlugFromRemote(remote)
		} else {
			log.Printf("pipeline: runlog: origin url %s: %v (repo_slug degrades to deployment default)", wt, err)
		}
	}

	f.Verdict = renderVerdictSummary(verdicts)
	f.Body = composeRunLogBody(f, title, issueKey, ticketURL, mergeSHA, verdicts, rounds)
	return f
}

// taskIssueIdentity returns the canonical issue key and ticket URL for a
// task (best-effort; empty strings when unmapped).
func taskIssueIdentity(ctx context.Context, pool *pgxpool.Pool, taskID string) (issueKey, ticketURL string) {
	var key, url *string
	err := pool.QueryRow(ctx, `
		SELECT m.issue_key, t.metadata->>'ticket_url'
		FROM   tasks t
		LEFT JOIN ticket_issue_map m ON m.task_id = t.id
		WHERE  t.id = $1
	`, taskID).Scan(&key, &url)
	if err != nil {
		return "", ""
	}
	if key != nil {
		issueKey = *key
	}
	if url != nil {
		ticketURL = *url
	}
	return issueKey, ticketURL
}

// taskVerdictTimeline reads the task's verdict rows in order: the exact
// words the guarded verdict transitions recorded ("VERDICT: approve", …).
func taskVerdictTimeline(ctx context.Context, pool *pgxpool.Pool, taskID string) []string {
	rows, err := pool.Query(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'verdict'
		ORDER BY created_at ASC
	`, taskID)
	if err != nil {
		log.Printf("pipeline: runlog: verdict timeline %s: %v (verdict degrades)", taskID, err)
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			continue
		}
		if v, ok := strings.CutPrefix(content, "VERDICT:"); ok {
			if word := firstWord(v); word != "" {
				out = append(out, word)
				continue
			}
		}
		out = append(out, strings.TrimSpace(content))
	}
	return out
}

// firstWord returns the first whitespace-delimited token of s.
func firstWord(s string) string {
	s = strings.TrimLeft(s, " \t")
	if i := strings.IndexAny(s, " \t\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// renderVerdictSummary is the row's verdict column: "2 review rounds:
// request_changes → approve" (or the honest "no review verdicts recorded").
func renderVerdictSummary(verdicts []string) string {
	if len(verdicts) == 0 {
		return "no review verdicts recorded"
	}
	return fmt.Sprintf("%d review round%s: %s",
		len(verdicts), plural(len(verdicts)), strings.Join(verdicts, " → "))
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// composeRunLogBody renders the markdown document stored in the row's body
// column — the exact bytes `maquinista runlog export` writes for native
// tasks. The doc is generated state: it states facts the pipeline recorded
// (identity, repo, branch, PR, review timeline), never narrative.
func composeRunLogBody(f runLogFields, title, issueKey, ticketURL, mergeSHA string, verdicts []string, rounds int) string {
	var b strings.Builder
	headline := title
	if issueKey != "" {
		headline = "[" + issueKey + "] " + title
	}
	fmt.Fprintf(&b, "# Run-log — %s\n\n", headline)
	fmt.Fprintf(&b, "- **Date:** %s\n", time.Now().UTC().Format("2006-01-02"))
	fmt.Fprintf(&b, "- **Task:** %s\n", shortTaskID(f.TaskID))
	if issueKey != "" {
		if ticketURL != "" {
			fmt.Fprintf(&b, "- **Issue:** [%s](%s)\n", issueKey, ticketURL)
		} else {
			fmt.Fprintf(&b, "- **Issue:** %s\n", issueKey)
		}
	}
	if ticketURL != "" && issueKey == "" {
		fmt.Fprintf(&b, "- **Issue:** %s\n", ticketURL)
	}
	if f.RepoSlug != "" {
		fmt.Fprintf(&b, "- **Repo:** %s\n", f.RepoSlug)
	} else {
		fmt.Fprintf(&b, "- **Repo:** deployment default (slug unresolved)\n")
	}
	if f.Branch != "" {
		fmt.Fprintf(&b, "- **Branch:** %s\n", f.Branch)
	}
	if f.PRURL != "" {
		line := "- **PR:** " + f.PRURL
		if mergeSHA != "" {
			line += " — squash-merged as `" + mergeSHA + "`"
		}
		b.WriteString(line + "\n")
	} else if mergeSHA != "" {
		fmt.Fprintf(&b, "- **Merged as:** `%s`\n", mergeSHA)
	}
	b.WriteString("- **Review:** " + f.Verdict + "\n")
	b.WriteString("\nGenerated from the `task_run_logs` row at the guarded done transition\n" +
		"(ADR-0016 decision 7 — the row is the system of record; `maquinista runlog export`\n" +
		"regenerates this file, so hand edits will not survive).\n")
	return b.String()
}

// insertRunLog is the exactly-once capture statement: UNIQUE(task_id) +
// ON CONFLICT DO NOTHING — the first row wins, every later attempt (queue
// retry, manual mark-merged, pr-closer webhook racing the pipeline) is a
// no-op. Must run inside the done-transition transaction.
func insertRunLog(ctx context.Context, e execer, f runLogFields) error {
	if _, err := e.Exec(ctx, `
		INSERT INTO task_run_logs (task_id, repo_slug, pr_url, branch, verdict, body)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (task_id) DO NOTHING
	`, f.TaskID, f.RepoSlug, f.PRURL, f.Branch, f.Verdict, f.Body); err != nil {
		return fmt.Errorf("pipeline: runlog capture %s: %w", f.TaskID, err)
	}
	return nil
}

// CaptureRunLog records the run-log row outside the merge flow — the
// manual done door (maquinista tasks mark-merged: the pr-closer webhook
// and the foreign-task path, where a human merges the deliverable PR in
// the target repo). Idempotent against the pipeline's own capture. The
// flip already happened, so a capture failure is returned, not swallowed:
// the caller re-runs mark-merged to retry.
func CaptureRunLog(ctx context.Context, pool *pgxpool.Pool, taskID string) error {
	f := composeRunLog(ctx, pool, taskID, "", "", "")
	return insertRunLog(ctx, pool, f)
}

// completeDoneWithRunLog is the guarded done-transition plus its ride-on
// capture, committed atomically: the flip lands only from
// ready_to_merge (the guard every merge pass shares), and the run-log row
// lands only when the flip did. Exactly-once: ON CONFLICT (task_id) DO
// NOTHING keeps the first row across retries and the manual mark-merged
// door. Field composition happens before the transaction opens and can
// only degrade fields, never fail the transition (EX-06: the evidence is
// a courtesy of the state change, not a precondition of it).
func completeDoneWithRunLog(ctx context.Context, pool *pgxpool.Pool, taskID, branch, mergeSHA, wt string) error {
	f := composeRunLog(ctx, pool, taskID, branch, mergeSHA, wt)
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pipeline: done tx %s: %w", taskID, err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET    status = 'done', pr_state = 'merged'
		WHERE  id = $1 AND status = 'ready_to_merge'
	`, taskID)
	if err != nil {
		return fmt.Errorf("pipeline: marking %s merged: %w", taskID, err)
	}
	if tag.RowsAffected() == 1 { // the transition landed — capture rides it
		if err := insertRunLog(ctx, tx, f); err != nil {
			return err
		}
		// The task is resolved: every agent row still bound to it (a dead
		// reviewer, a stale fixer leg, a stopped implementor) must stop
		// reading as a live claim for the next task that reuses this shape.
		if _, err := db.RetireTaskAgents(ctx, tx, taskID); err != nil {
			return fmt.Errorf("pipeline: retiring agents for %s: %w", taskID, err)
		}
	}
	return tx.Commit(ctx)
}

// fetchRunLogSection loads the task's run-log row and renders it into the
// reviewer's context — the same channel as the task_context sections
// (criteria, salvage, human comments). A task re-entering review after a
// completed cycle ships its prior evidence as review input. Best-effort:
// no row (the common first round) or any lookup failure ships no section.
func fetchRunLogSection(ctx context.Context, pool *pgxpool.Pool, taskID string) string {
	r, err := db.RunLogForTask(pool, taskID)
	if err != nil {
		log.Printf("pipeline: dispatch: runlog lookup %s: %v (prompt ships without it)", taskID, err)
		return ""
	}
	if r == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("Run-log on record for this task (captured by the pipeline when a previous cycle of this task completed — " +
		"process evidence, INPUT for your verdict context like the comments below):\n\n")
	b.WriteString(r.Body)
	return b.String()
}

// repoSlugFromRemote derives the owner/repo slug from a git remote URL —
// https, ssh (scp-like and ssh:// forms), git://. Local paths and
// unparseable shapes yield "" (the deployment-default slug). The last two
// path segments are the slug: that also absorbs ssh port forms
// (ssh://git@host:2222/owner/repo.git).
func repoSlugFromRemote(remote string) string {
	u := strings.TrimSpace(remote)
	if u == "" {
		return ""
	}
	if strings.HasPrefix(u, "/") || strings.HasPrefix(u, "./") || strings.HasPrefix(u, "file://") {
		return "" // local path — no owner/repo slug
	}
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://"} {
		if strings.HasPrefix(u, scheme) {
			u = u[len(scheme):]
			break
		}
	}
	if i := strings.IndexByte(u, ':'); i >= 0 && !strings.ContainsRune(u[:i], '/') {
		// scp-like: git@github.com:owner/repo.git
		u = u[i+1:]
	} else if i := strings.IndexByte(u, '/'); i >= 0 {
		u = u[i+1:] // drop the host (and any userinfo: user@host/path)
	} else {
		return ""
	}
	u = strings.TrimSuffix(u, ".git")
	parts := strings.Split(strings.Trim(u, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	owner, repo := parts[len(parts)-2], parts[len(parts)-1]
	if owner == "" || repo == "" {
		return ""
	}
	return owner + "/" + repo
}

// RunLogFileName renders the export filename for a row: the frozen
// docs/run-logs/ convention (<date>-<issue>-<slug>.md), generated from the
// row so the archive filename and the body share one source.
func RunLogFileName(r *db.RunLog) string {
	issue := ""
	if r.IssueKey != nil {
		issue = *r.IssueKey
	}
	// The frozen docs/run-logs/ convention renders the issue key as one
	// lowercase token: MAQ-62 → maq62 (no separator inside the key).
	id := strings.ToLower(strings.ReplaceAll(issue, "-", ""))
	if id == "" {
		id = shortTaskID(r.TaskID)
	}
	name := r.CreatedAt.UTC().Format("2006-01-02") + "-" + id
	if s := slugify(r.Title); s != "" {
		name += "-" + s
	}
	return name + ".md"
}

var slugNoise = regexp.MustCompile(`[^a-z0-9]+`)

// slugify lowercases and collapses a string to a filename-safe slug.
func slugify(s string) string {
	s = strings.ToLower(s)
	s = slugNoise.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 60 {
		s = strings.TrimRight(s[:60], "-")
	}
	return s
}
