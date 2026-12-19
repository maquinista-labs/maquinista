package pipeline

// PR hygiene pre-lint (MAQ-363). PR shape is machine-owned: the pipeline
// generates the title/body at `gh pr create` time and normalizes them BEFORE
// a reviewer leg is spawned. A missing `## What?`/`## Why?` section or an
// all-lowercase title is therefore never a review finding — it is repaired
// in place, and only an unrepairable shape (no issue key, gh read/write
// failure after bounded retries) parks the task, as a MECHANICAL failure
// distinct from a verdict.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

// prTemplateRelPath is the repository PR template (the pipeline's body
// skeleton). The repo's sections are the contract: `## What?` then `## Why?`,
// with the ticket key cited in the body.
const prTemplateRelPath = ".github/pull_request_template.md"

// defaultPRTemplate is the fallback skeleton when a worktree carries no
// template. It is deliberately the same two-section contract as the repo's.
const defaultPRTemplate = "## What?\n\n## Why?\n"

var (
	prBodyWhatRe    = regexp.MustCompile(`(?m)^##[ \t]+What\?[ \t]*$`)
	prBodyWhyRe     = regexp.MustCompile(`(?m)^##[ \t]+Why\?[ \t]*$`)
	prAnyHeadingRe  = regexp.MustCompile(`(?m)^##[ \t]+`)
	prTitleKeyRe    = regexp.MustCompile(`^\[[A-Za-z][A-Za-z0-9]*-\d+\][ \t]*`)
	prAnyIssueKeyRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9]*-\d+`)
	prHTMLCommentRe = regexp.MustCompile(`(?s)<!--.*?-->`)
)

// PRSnapshot is the PR shape the hygiene lint reads and writes.
type PRSnapshot struct {
	Title string
	Body  string
}

// PRHygieneClient is the narrow PR view/edit seam used by the pre-review
// lint. It is optional on top of GhRunner so a deployment/test stub without
// the surface simply skips the lint (GitHub itself is optional).
type PRHygieneClient interface {
	PRView(ctx context.Context, pr int) (PRSnapshot, error)
	PRUpdate(ctx context.Context, pr int, title, body string) error
}

// PRHygieneResult is the pure lint's output: the repaired title/body, the
// violations it actually changed, and — when self-repair is impossible — a
// precise mechanical-failure reason.
type PRHygieneResult struct {
	Title     string
	Body      string
	Issues    []string
	Unfixable string
}

// Changed reports whether the lint had to repair the PR shape.
func (r PRHygieneResult) Changed() bool { return len(r.Issues) > 0 }

// loadPRTemplate reads the repo template from the task worktree, falling
// back to the canonical skeleton. Best-effort: a missing/unreadable template
// never fails PR creation.
func loadPRTemplate(worktree string) string {
	if worktree != "" {
		if raw, err := os.ReadFile(filepath.Join(worktree, prTemplateRelPath)); err == nil {
			if strings.TrimSpace(string(raw)) != "" {
				return string(raw)
			}
		}
	}
	return defaultPRTemplate
}

// BuildPRBody renders the canonical body FROM the repo template: the
// template supplies the skeleton (preamble and section headings), the task
// supplies the content. The output always carries exactly the two mandated
// sections in order and cites the ticket key in Why?.
func BuildPRBody(template, key, title, summary string) string {
	what, why := generatedPRSections(key, title, summary)
	return renderPRBody(template, what, why)
}

// renderPRBody splices content under the template's own headings. The repo
// template is authoritative for the skeleton; a template without the two
// mandated headings falls back to the canonical contract.
func renderPRBody(template, what, why string) string {
	if template == "" {
		template = defaultPRTemplate
	}
	// Strip template HTML comments before using it as the skeleton.
	tmpl := prHTMLCommentRe.ReplaceAllString(template, "")
	whatLoc := prBodyWhatRe.FindStringIndex(tmpl)
	whyLoc := prBodyWhyRe.FindStringIndex(tmpl)
	if whatLoc == nil || whyLoc == nil || whatLoc[0] >= whyLoc[0] {
		return fmt.Sprintf("## What?\n\n%s\n\n## Why?\n\n%s\n", what, why)
	}

	var b strings.Builder
	if prefix := strings.TrimSpace(tmpl[:whatLoc[0]]); prefix != "" {
		b.WriteString(prefix)
		b.WriteString("\n\n")
	}
	b.WriteString(strings.TrimSpace(tmpl[whatLoc[0]:whatLoc[1]]))
	b.WriteString("\n\n")
	b.WriteString(what)
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(tmpl[whyLoc[0]:whyLoc[1]]))
	b.WriteString("\n\n")
	b.WriteString(why)
	b.WriteString("\n")
	return b.String()
}

// generatedPRSections builds the content under the two headings.
func generatedPRSections(key, title, summary string) (what, why string) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		summary = TitleWithoutKey(title, key)
	} else {
		// A task title summary carries the key prefix; What? should read as
		// the change, while Why? carries the reference.
		summary = TitleWithoutKey(summary, key)
	}
	summary = firstParagraph(summary)
	if summary == "" {
		summary = "Implement the requested change."
	}
	if key != "" {
		why = fmt.Sprintf("Implements [%s]: %s.", key, TitleWithoutKey(title, key))
		if strings.TrimSpace(TitleWithoutKey(title, key)) == "" {
			why = fmt.Sprintf("Implements [%s].", key)
		}
	} else {
		why = "Implements the requested change."
	}
	return summary, why
}

// firstParagraph returns the first non-empty paragraph of text, capped at a
// PR-body-friendly length. Headings/HTML comments are not useful summary
// material.
func firstParagraph(text string) string {
	text = prHTMLCommentRe.ReplaceAllString(text, "")
	for _, p := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		p = strings.TrimSpace(p)
		if p == "" || strings.HasPrefix(p, "#") {
			continue
		}
		if runes := []rune(p); len(runes) > 2000 {
			p = string(runes[:2000]) + " …"
		}
		return p
	}
	return ""
}

// TitleWithoutKey strips a leading [KEY] prefix from a task title.
func TitleWithoutKey(title, key string) string {
	t := strings.TrimSpace(title)
	if key != "" {
		if rest, ok := strings.CutPrefix(t, "["+key+"]"); ok {
			return strings.TrimSpace(rest)
		}
	}
	if loc := prTitleKeyRe.FindStringIndex(t); loc != nil {
		return strings.TrimSpace(t[loc[1]:])
	}
	return t
}

// NormalizePRTitle enforces the repo convention: a bracketed ticket-key
// prefix plus sentence/title case (first letter uppercase — never
// all-lowercase). The key argument is canonical when present.
func NormalizePRTitle(title, key string) string {
	t := strings.TrimSpace(title)
	if key != "" {
		if loc := prTitleKeyRe.FindStringIndex(t); loc != nil {
			t = strings.TrimSpace(t[loc[1]:])
		}
		if !strings.Contains(strings.ToLower(t), "["+strings.ToLower(key)+"]") {
			t = "[" + key + "] " + t
		}
	}
	return capitalizeFirstLetter(t)
}

// capitalizeFirstLetter uppercases the first letter after any leading
// bracketed key/punctuation. It never lowercases the rest — both sentence
// and title case are allowed by repo policy; all-lowercase is not.
func capitalizeFirstLetter(t string) string {
	start := 0
	if loc := prTitleKeyRe.FindStringIndex(t); loc != nil {
		start = loc[1]
	}
	for start < len(t) {
		r, n := utf8.DecodeRuneInString(t[start:])
		if unicode.IsLetter(r) {
			if unicode.IsLower(r) {
				return t[:start] + string(unicode.ToUpper(r)) + t[start+n:]
			}
			return t
		}
		start += n
	}
	return t
}

// extractPRSection returns the content between a heading and the next `## `
// heading, with template HTML comments stripped.
func extractPRSection(body string, heading *regexp.Regexp) string {
	loc := heading.FindStringIndex(body)
	if loc == nil {
		return ""
	}
	rest := body[loc[1]:]
	if next := prAnyHeadingRe.FindStringIndex(rest); next != nil {
		rest = rest[:next[0]]
	}
	return strings.TrimSpace(prHTMLCommentRe.ReplaceAllString(rest, ""))
}

// LintPRHygiene normalizes a PR title/body against the repo contract:
// sentence-case title carrying the ticket key, body with `## What?` then
// `## Why?` and the key cited. A violation is repaired in place; a failure
// that cannot be repaired (no MAQ-NN key at all) is reported as a mechanical
// failure, never a review verdict.
func LintPRHygiene(template, key, title, body, summary string) PRHygieneResult {
	res := PRHygieneResult{Title: strings.TrimSpace(title), Body: body}
	inferred := key
	if inferred == "" {
		inferred = inferIssueKey(title, body)
	}
	if inferred != "" {
		key = inferred
	}

	normTitle := NormalizePRTitle(title, key)
	if normTitle != res.Title {
		res.Title = normTitle
		res.Issues = append(res.Issues, "title normalized to sentence case / [MAQ-NN] form")
	}

	bodyOK, _, _ := prBodyShape(body, key)
	if !bodyOK {
		res.Body = repairPRBody(template, key, normTitle, body, summary)
		if repaired, _, _ := prBodyShape(res.Body, key); !repaired {
			if key == "" {
				res.Unfixable = "no MAQ-NN issue reference could be resolved for the title/body"
			} else {
				res.Unfixable = "could not render a PR body with `## What?` and `## Why?` sections"
			}
			return res
		}
		res.Issues = append(res.Issues, "body normalized to `## What?`/`## Why?` with the MAQ-NN reference")
	}

	if key == "" {
		res.Unfixable = "no MAQ-NN issue reference could be resolved for the title/body"
	}
	return res
}

// prBodyShape reports whether body carries the two mandated sections in
// order and cites the key in Why? (the section that anchors the change to
// its ticket). It returns the section bodies when true.
func prBodyShape(body, key string) (ok bool, what, why string) {
	whatLoc := prBodyWhatRe.FindStringIndex(body)
	whyLoc := prBodyWhyRe.FindStringIndex(body)
	if whatLoc == nil || whyLoc == nil || whatLoc[0] >= whyLoc[0] {
		return false, "", ""
	}
	what = extractPRSection(body, prBodyWhatRe)
	why = extractPRSection(body, prBodyWhyRe)
	if key != "" && !strings.Contains(strings.ToLower(why), strings.ToLower(key)) {
		return false, "", ""
	}
	return true, what, why
}

// repairPRBody salvages any existing section content and rebuilds the body
// around the mandated skeleton. Missing content falls back to the task
// title/summary, never to an empty/improvised body.
func repairPRBody(template, key, title, body, summary string) string {
	what := extractPRSection(body, prBodyWhatRe)
	why := extractPRSection(body, prBodyWhyRe)
	if what == "" {
		what = firstParagraph(TitleWithoutKey(summary, key))
	}
	if what == "" {
		what = TitleWithoutKey(title, key)
	}
	if strings.TrimSpace(what) == "" {
		what = "Implement the requested change."
	}
	if strings.TrimSpace(why) == "" {
		why = generatedWhy(key, title)
	} else if key != "" && !strings.Contains(strings.ToLower(why), strings.ToLower(key)) {
		why += fmt.Sprintf("\n\nImplements [%s].", key)
	}
	return renderPRBody(template, strings.TrimSpace(what), strings.TrimSpace(why))
}

func generatedWhy(key, title string) string {
	if key == "" {
		return "Implements the requested change."
	}
	t := TitleWithoutKey(title, key)
	if t == "" {
		return fmt.Sprintf("Implements [%s].", key)
	}
	return fmt.Sprintf("Implements [%s]: %s.", key, t)
}

// inferIssueKey finds a ticket key in a title/body (provider-neutral shape;
// this board uses MAQ-NN).
func inferIssueKey(title, body string) string {
	if loc := prAnyIssueKeyRe.FindStringIndex(title); loc != nil {
		return title[loc[0]:loc[1]]
	}
	if loc := prAnyIssueKeyRe.FindStringIndex(body); loc != nil {
		return body[loc[0]:loc[1]]
	}
	return ""
}

// prHygieneFailureKind is the task_context kind of an unrepairable pre-review
// lint. It is deliberately NOT a verdict/dispatch_failure kind: a mechanical
// PR-shape failure is distinct from a reviewer's judgement.
const prHygieneFailureKind = "pr_hygiene_failure"

// Transient gh failures are retried before the mechanical-failure park: a
// short auth/network blip must not hand the task to a human. Writes are
// idempotent (setting the same title/body twice is safe), so the same budget
// applies to both halves.
const prHygieneRetryAttempts = 3

var prHygieneRetryDelay = 100 * time.Millisecond

// retryPRHygiene runs one gh read/write with a bounded retry budget. It
// returns the last error once the budget is exhausted (or the context ends).
func retryPRHygiene[T any](ctx context.Context, what string, fn func() (T, error)) (T, error) {
	var zero T
	for attempt := 1; ; attempt++ {
		val, err := fn()
		if err == nil {
			return val, nil
		}
		if attempt >= prHygieneRetryAttempts {
			return zero, err
		}
		log.Printf("pipeline: dispatch: PR hygiene %s attempt %d/%d: %v (retrying)",
			what, attempt, prHygieneRetryAttempts, err)
		select {
		case <-ctx.Done():
			return zero, ctx.Err()
		case <-time.After(prHygieneRetryDelay):
		}
	}
}

// preReviewPRLint runs before a reviewer spawn. It views the task's PR,
// repairs title/body in place, and returns proceed=false only after parking
// the task with an explicit mechanical-failure record. No round is touched:
// round accounting happens after a successful spawn.
func preReviewPRLint(ctx context.Context, pool *pgxpool.Pool, g GhRunner, taskID, worktree string, fan parkFanout) (proceed bool) {
	if g == nil {
		return true
	}
	client, ok := g.(PRHygieneClient)
	if !ok {
		return true // runner has no view/edit surface — GitHub stays optional
	}
	pr, hasPR, err := taskPR(ctx, pool, taskID)
	if err != nil {
		log.Printf("pipeline: dispatch: PR hygiene pr_url lookup %s: %v", taskID, err)
		return true // unreadable task row is not a PR-shape failure
	}
	if !hasPR {
		return true // no PR yet — nothing to lint (creation will shape it)
	}
	snap, err := retryPRHygiene(ctx, fmt.Sprintf("reading PR #%d", pr), func() (PRSnapshot, error) {
		return client.PRView(ctx, pr)
	})
	if err != nil {
		parkPRHygieneFailure(ctx, pool, taskID, fan, fmt.Errorf("reading PR #%d after %d attempts: %w", pr, prHygieneRetryAttempts, err))
		return false
	}
	key := taskIssueKey(ctx, pool, taskID)
	var title, taskBody string
	if err := pool.QueryRow(ctx, `SELECT title, COALESCE(body,'') FROM tasks WHERE id=$1`, taskID).
		Scan(&title, &taskBody); err != nil {
		log.Printf("pipeline: dispatch: PR hygiene task lookup %s: %v", taskID, err)
		return true
	}
	res := LintPRHygiene(loadPRTemplate(worktree), key, snap.Title, snap.Body, taskBody)
	if res.Unfixable != "" {
		parkPRHygieneFailure(ctx, pool, taskID, fan, fmt.Errorf("%s", res.Unfixable))
		return false
	}
	if !res.Changed() {
		return true
	}
	if _, err := retryPRHygiene(ctx, fmt.Sprintf("updating PR #%d", pr), func() (struct{}, error) {
		return struct{}{}, client.PRUpdate(ctx, pr, res.Title, res.Body)
	}); err != nil {
		parkPRHygieneFailure(ctx, pool, taskID, fan, fmt.Errorf("updating PR #%d after %d attempts: %w", pr, prHygieneRetryAttempts, err))
		return false
	}
	log.Printf("pipeline: dispatch: pre-review PR hygiene repaired PR #%d for %s (%s)",
		pr, taskID, strings.Join(res.Issues, "; "))
	return true
}

// parkPRHygieneFailure is the explicit mechanical-failure escape: one
// distinct task_context row + a 🆘 note naming it (never a reviewer
// request_changes), and the guarded review → pending_approval transition.
func parkPRHygieneFailure(ctx context.Context, pool *pgxpool.Pool, taskID string, fan parkFanout, cause error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		log.Printf("pipeline: dispatch: PR hygiene park %s: begin: %v", taskID, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, NULL, $2, $3)
	`, taskID, prHygieneFailureKind,
		fmt.Sprintf("pr hygiene lint failed: %v — mechanical failure, not a review verdict", cause)); err != nil {
		log.Printf("pipeline: dispatch: PR hygiene park %s: record: %v", taskID, err)
		return
	}
	tag, err := tx.Exec(ctx,
		`UPDATE tasks SET status = 'pending_approval' WHERE id = $1 AND status = 'review'`, taskID)
	if err != nil {
		log.Printf("pipeline: dispatch: PR hygiene park %s: update: %v", taskID, err)
		return
	}
	if tag.RowsAffected() == 0 {
		_ = tx.Rollback(ctx)
		return // raced out of review — the marker is not needed
	}
	if err := tx.Commit(ctx); err != nil {
		log.Printf("pipeline: dispatch: PR hygiene park %s: commit: %v", taskID, err)
		return
	}
	summary := fmt.Sprintf("PR hygiene lint could not self-correct before review: %v (mechanical failure — not a review verdict).", cause)
	notifyTaskf(ctx, pool, taskID,
		"🆘 PR hygiene failed — %s: %s The task is parked pending_approval so a human can fix the PR shape; no review round was consumed.",
		TaskTitle(ctx, pool, taskID), summary)
	fan.notify(ctx, pool, taskID, summary)
}
