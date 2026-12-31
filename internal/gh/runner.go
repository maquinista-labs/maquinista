// Package gh implements the GitHub side of pipeline GitHub traffic via the
// gh CLI: the production GhRunner for pipeline.MergeConfig (merge mode +
// reviewer PR-comment weighing) and the production pipeline.CommentSource
// for the comment-command surface (MAQ-12) — thin, ugly-on-purpose wrappers
// around gh subcommands, so all branching stays in the pipeline package
// where it is testable.
//
// Posting identity (MAQ-323): the daemon's ambient gh token is a human
// account, so its own PR comments used to arrive as an allowed human login
// and every consumer had to needle-guard them. When PIPELINE_GH_BOT_TOKEN
// is set, the runner posts ALL pipeline comments (MAQ-16 verdicts, MAQ-25
// pickups, merge-up failure notes, MAQ-34 park fan-out) through the bot
// identity instead — a GitHub App token or a dedicated bot-account token —
// so the author itself marks machine output. PIPELINE_GH_BOT_LOGIN names
// that login for the READ side: GitHub flags App-posted comments with
// Type=Bot (the login ends in [bot]) but a plain bot-account token keeps
// Type=User, so the configured login is what makes c.IsBot recognize the
// pipeline's own posts. The MAQ-24 Telegram-reply relay must NOT use the
// bot identity (a relay quotes a human's words so the reviewer weighs it
// as human input): build it with NewAmbient, which posts with the ambient
// gh auth. Author-keyed guards are primary; the body needles (MAQ-319)
// remain defense-in-depth for comments posted before the cutover or with
// the knobs unset.
package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// Runner executes gh against the current directory's repo. botToken is the
// posting identity for pipeline comment output (PIPELINE_GH_BOT_TOKEN, MAQ-323);
// botLogin is that identity's GitHub login (PIPELINE_GH_BOT_LOGIN) — the
// read-side IsBot match for a bot-account token, whose comments GitHub
// still types "User". Empty botToken = the ambient gh auth (today's
// behavior); botLogin is independent of botToken and always consulted.
type Runner struct {
	botToken string
	botLogin string
}

// New returns the CLI-backed GhRunner: comment posts run as the pipeline's
// bot identity when PIPELINE_GH_BOT_TOKEN is set (MAQ-323).
func New() *Runner {
	return &Runner{
		botToken: os.Getenv("PIPELINE_GH_BOT_TOKEN"),
		botLogin: os.Getenv("PIPELINE_GH_BOT_LOGIN"),
	}
}

// NewAmbient returns a runner whose comment posts use the ambient gh auth
// (no bot identity). The one intended caller is the MAQ-24 Telegram-reply
// relay: it quotes a human's words into the PR conversation, and the
// reviewer machinery weighs comments by author — a bot-authored relay would
// vanish from every round prompt and stop re-opening rounds (MAQ-30).
// Read-side botLogin classification still applies.
func NewAmbient() *Runner {
	return &Runner{botLogin: os.Getenv("PIPELINE_GH_BOT_LOGIN")}
}

// commentPostEnv builds the env for a comment-posting gh invocation: the
// bot token overrides any ambient GH_TOKEN/GITHUB_TOKEN (later values win
// in exec.Cmd's dedup), so the post lands as the bot author (MAQ-323).
// nil inherits the parent env unchanged (ambient identity).
func (r Runner) commentPostEnv() []string {
	if r.botToken == "" {
		return nil
	}
	return append(os.Environ(),
		"GH_TOKEN="+r.botToken,
		"GITHUB_TOKEN="+r.botToken,
	)
}

// rollup is the slice of `gh pr view --json statusCheckRollup` we consume.
type rollup struct {
	StatusCheckRollup []struct {
		Status     string `json:"status"`     // COMPLETED | IN_PROGRESS | PENDING | ...
		Conclusion string `json:"conclusion"` // SUCCESS | FAILURE | ... (when COMPLETED)
	} `json:"statusCheckRollup"`
}

// PRChecks aggregates the PR's CI checks into the pipeline's vocabulary:
// "green" (all passed), "pending" (still running), "failed" (any failure),
// or "none" (no checks configured — vacuously green).
func (Runner) PRChecks(ctx context.Context, pr int) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "view",
		fmt.Sprint(pr), "--json", "statusCheckRollup").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr view %d: %w", pr, err)
	}
	return parseChecks(out)
}

// parseChecks maps a statusCheckRollup JSON payload onto the checks state.
func parseChecks(out []byte) (string, error) {
	var r rollup
	if err := json.Unmarshal(out, &r); err != nil {
		return "", fmt.Errorf("gh pr view: %w", err)
	}
	if len(r.StatusCheckRollup) == 0 {
		return "none", nil
	}
	pending, failed := false, false
	for _, c := range r.StatusCheckRollup {
		switch {
		case c.Status != "COMPLETED":
			pending = true
		case c.Conclusion != "SUCCESS" && c.Conclusion != "NEUTRAL" && c.Conclusion != "SKIPPED":
			failed = true
		}
	}
	switch {
	case failed:
		return "failed", nil
	case pending:
		return "pending", nil
	default:
		return "green", nil
	}
}

// PRHeadSHA returns the PR's current head commit SHA (headRefOid) — the
// immutable object a squash-merge of this PR lands. The merge gate pins its
// verdict to this SHA rather than to the moving head branch ref (MAQ-352):
// origin/<branch> can move between the CI leg and the squash, while the SHA
// the PR head actually names is what GitHub would merge.
func (Runner) PRHeadSHA(ctx context.Context, pr int) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "view", fmt.Sprint(pr),
		"--json", "headRefOid", "--jq", ".headRefOid").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr view %d headRefOid: %w", pr, err)
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("gh pr view %d headRefOid: empty output", pr)
	}
	return sha, nil
}

// PRMergeSquash squash-merges the PR. Branch deletion is handled by the
// merge flow itself, so it is not requested here.
func (Runner) PRMergeSquash(ctx context.Context, pr int) error {
	cmd := exec.CommandContext(ctx, "gh", "pr", "merge", fmt.Sprint(pr), "--squash")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh pr merge %d --squash: %s: %w", pr, string(out), err)
	}
	return nil
}

// PRMergeSquashAt squash-merges the PR only if its head still equals
// headSHA. This closes the final race between the merge gate's post-gate
// re-read and GitHub applying the squash (MAQ-352): a push in that window
// makes gh reject the merge instead of landing a commit the gate never
// validated. The merge flow treats a rejected merge like any other merge
// failure; nothing ungated lands.
func (Runner) PRMergeSquashAt(ctx context.Context, pr int, headSHA string) error {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return fmt.Errorf("gh pr merge %d: empty expected head SHA", pr)
	}
	cmd := exec.CommandContext(ctx, "gh", "pr", "merge", fmt.Sprint(pr),
		"--squash", "--match-head-commit", headSHA)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh pr merge %d --squash --match-head-commit %s: %s: %w", pr, headSHA, string(out), err)
	}
	return nil
}

// PRComments returns the PR's conversation comments (issue comments)
// created after since, oldest first. The API's `since` filters on update
// time (edited old comments resurface), so the result is re-filtered on
// created_at here — one fetch, exact window. A zero since returns every
// comment (the reviewer-prompt caller): the since parameter is omitted
// entirely — GitHub 422s on since=0001-01-01T00:00:00Z (MAQ-28).
func (r Runner) PRComments(ctx context.Context, pr int, since time.Time) ([]pipeline.PRComment, error) {
	uri := fmt.Sprintf("repos/{owner}/{repo}/issues/%d/comments?per_page=100", pr)
	if !since.IsZero() {
		uri += "&since=" + since.UTC().Format(time.RFC3339)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", "api", uri)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("gh api issue comments %d: %s: %w", pr, strings.TrimSpace(stderr.String()), err)
	}
	return parseComments(out, since, r.botLogin)
}

// isBotAuthor reports whether a comment's author is machine output:
// GitHub's REST Bot type (GitHub Apps — the login then ends in "[bot]"),
// or the configured pipeline bot login (a bot-account token keeps
// Type="User", so the login match is what makes IsBot recognize the
// pipeline's own posts — MAQ-323). Case-insensitive on the configured
// login; GitHub logins are case-insensitive in practice.
func isBotAuthor(login, userType, botLogin string) bool {
	if userType == "Bot" || strings.HasSuffix(login, "[bot]") {
		return true
	}
	return botLogin != "" && strings.EqualFold(login, botLogin)
}

// parseComments maps the issue-comments JSON payload onto []pipeline.PRComment,
// flagging bot authors from every shape the field has taken (REST type,
// "[bot]" login suffix, the configured PIPELINE_GH_BOT_LOGIN — a
// bot-account token's comments keep Type=User, MAQ-323) and dropping
// anything not created after since.
func parseComments(out []byte, since time.Time, botLogin string) ([]pipeline.PRComment, error) {
	var raw []struct {
		ID        int64     `json:"id"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
		User      struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("gh api comments: %w", err)
	}
	var comments []pipeline.PRComment
	for _, c := range raw {
		if !c.CreatedAt.After(since) {
			continue
		}
		comments = append(comments, pipeline.PRComment{
			ID:        c.ID,
			Author:    c.User.Login,
			IsBot:     isBotAuthor(c.User.Login, c.User.Type, botLogin),
			Body:      c.Body,
			CreatedAt: c.CreatedAt,
		})
	}
	return comments, nil
}

// PRPostComment posts body as a new comment on the PR — as the pipeline's
// bot identity when one is configured (MAQ-323).
func (r Runner) PRPostComment(ctx context.Context, pr int, body string) error {
	cmd := exec.CommandContext(ctx, "gh", "pr", "comment", fmt.Sprint(pr), "--body", body)
	cmd.Env = r.commentPostEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh pr comment %d: %s: %w", pr, string(out), err)
	}
	return nil
}

// PRPostCommentURL posts body as a new PR comment and returns the comment's
// URL (gh prints it on success) — the delivery confirmation the MAQ-24
// Telegram-reply path quotes back into the Pipeline topic. The identity is
// the caller's choice: bot for every machine comment (MAQ-323), ambient for
// the human-voiced relay (NewAmbient).
func (r Runner) PRPostCommentURL(ctx context.Context, pr int, body string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", "pr", "comment", fmt.Sprint(pr), "--body", body)
	cmd.Env = r.commentPostEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gh pr comment %d: %w", pr, err)
	}
	return parsePRCommentURL(out)
}

// parsePRCommentURL extracts the comment URL from `gh pr comment` stdout
// (e.g. https://github.com/o/r/pull/7#issuecomment-123456).
func parsePRCommentURL(out []byte) (string, error) {
	url := strings.TrimSpace(string(out))
	if url == "" {
		return "", fmt.Errorf("gh pr comment: empty output — no comment url")
	}
	if !strings.Contains(url, "#issuecomment-") {
		return "", fmt.Errorf("gh pr comment: unexpected output %q — no comment url", url)
	}
	return url, nil
}

// PRUpdateBranch merges the PR's base branch into the PR branch via the
// update-branch endpoint (the "Update branch" button). expectedHeadSHA makes
// GitHub reject the request when the branch moved underneath us (HTTP 409).
// A 422 — base cannot be merged into the branch cleanly — maps to
// pipeline.ErrMergeUpConflict (a deterministic conflict, not infrastructure);
// a 409 maps to pipeline.ErrMergeUpRace (state changed, retry from scratch).
func (Runner) PRUpdateBranch(ctx context.Context, pr int, expectedHeadSHA string) error {
	uri := fmt.Sprintf("repos/{owner}/{repo}/pulls/%d/update-branch", pr)
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", "api", uri, "-X", "PUT", "-f", "expected_head_sha="+expectedHeadSHA)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if classified := parseUpdateBranchErr(stderr.String()); classified != nil {
			return classified
		}
		return fmt.Errorf("gh api update-branch %d: %s: %w", pr, strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

// parseUpdateBranchErr classifies an update-branch failure from gh's stderr:
// 422 "no new commits" = the branch already contains the base (benign
// up-to-date); any other 422 = base cannot merge into the branch cleanly;
// 409 = the head branch moved since expected_head_sha. nil = everything else
// (infrastructure — the caller decides).
func parseUpdateBranchErr(stderr string) error {
	lower := strings.ToLower(stderr)
	switch {
	case strings.Contains(stderr, "(HTTP 422") &&
		(strings.Contains(lower, "no new commits") || strings.Contains(lower, "no commits between")):
		return pipeline.ErrMergeUpUpToDate
	case strings.Contains(stderr, "(HTTP 422"):
		return pipeline.ErrMergeUpConflict
	case strings.Contains(stderr, "(HTTP 409"):
		return pipeline.ErrMergeUpRace
	default:
		return nil
	}
}

// PRState returns the PR's state: "OPEN", "CLOSED" or "MERGED" (the MAQ-24
// reply-comment guard: only an open PR accepts comments that a review round
// will weigh).
func (Runner) PRState(ctx context.Context, pr int) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "view", fmt.Sprint(pr),
		"--json", "state", "--jq", ".state").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr view %d state: %w", pr, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// PRMergeCommitSHA returns the commit a merged PR landed (mergeCommit.oid).
// Used by the already-merged short-circuit so an externally merged PR still
// carries a real SHA into the run log and the ADR-0024 deploy trigger. An
// unmerged PR has no merge commit and yields an empty SHA.
func (Runner) PRMergeCommitSHA(ctx context.Context, pr int) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "view", fmt.Sprint(pr),
		"--json", "mergeCommit", "--jq", ".mergeCommit.oid").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr view %d mergeCommit: %w", pr, err)
	}
	sha := strings.TrimSpace(string(out))
	if sha == "null" {
		return "", nil
	}
	return sha, nil
}

// IsCollaborator reports whether login is a repo collaborator — the default
// allowlist when PIPELINE_GH_ALLOWED_LOGINS is unset. gh api exits non-zero
// on the 404 (not a collaborator); any other failure is an error so the
// caller can retry instead of silently dropping the command.
func (Runner) IsCollaborator(ctx context.Context, login string) (bool, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", "api", "repos/{owner}/{repo}/collaborators/"+login)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if strings.Contains(stderr.String(), "(HTTP 404") {
			return false, nil
		}
		return false, fmt.Errorf("gh api collaborators/%s: %s: %w", login, strings.TrimSpace(stderr.String()), err)
	}
	return true, nil
}

// ReactToComment adds a +1 reaction to a comment — the command ack.
func (Runner) ReactToComment(ctx context.Context, commentID int64) error {
	uri := fmt.Sprintf("repos/{owner}/{repo}/issues/comments/%d/reactions", commentID)
	cmd := exec.CommandContext(ctx, "gh", "api", uri, "-f", "content=+1")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh api reactions %d: %s: %w", commentID, string(out), err)
	}
	return nil
}

// PRHeadBranch returns the PR's head branch name (id-less resolution
// fallback: merge_queue rows name the same line of work by branch).
func (Runner) PRHeadBranch(ctx context.Context, pr int) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "view", fmt.Sprint(pr),
		"--json", "headRefName", "--jq", ".headRefName").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr view %d headRefName: %w", pr, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// PRExistsForHead returns the URL of the open PR whose head is the given
// branch, or "" when none exists (MAQ-320: the work-plane outbox drainer
// adopts an already-opened PR instead of creating a duplicate on retry).
func (Runner) PRExistsForHead(ctx context.Context, branch string) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "list", "--head", branch,
		"--json", "url", "--jq", ".[0].url").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr list --head %s: %w", branch, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// PROpenForKey returns the URL of the open PR whose title or body carries
// the bracketed ticket key ("[MAQ-293]" for key MAQ-293), or "" when none
// does (MAQ-318: the PR-link writeback's key match — a PR a role opened
// from its own branch name is still the task's PR; matching by head-branch
// equality alone left such PRs invisible, so the merge queue never saw
// them). The open-PR list is fetched once and filtered locally: the repo's
// open-PR volume is a handful, and GitHub search's indexing lag would
// defeat the whole point (a fresh invisible PR is exactly the incident).
func (Runner) PROpenForKey(ctx context.Context, key string) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "pr", "list", "--state", "open",
		"--limit", "100", "--json", "url,title,body").Output()
	if err != nil {
		return "", fmt.Errorf("gh pr list (key %s): %w", key, err)
	}
	return prForKey(out, key)
}

// prForKey filters a `gh pr list --json url,title,body` payload for the
// first PR whose title or body carries the bracketed key, case-insensitively
// ("[maq-293]" in prose still matches). Pure so tests can drive it with
// canned payloads — the filter IS the contract, the exec is plumbing.
func prForKey(payload []byte, key string) (string, error) {
	var prs []struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal(payload, &prs); err != nil {
		return "", fmt.Errorf("gh pr list payload: %w", err)
	}
	needle := "[" + strings.ToLower(strings.TrimSpace(key)) + "]"
	for _, pr := range prs {
		if strings.Contains(strings.ToLower(pr.Title), needle) ||
			strings.Contains(strings.ToLower(pr.Body), needle) {
			return pr.URL, nil
		}
	}
	return "", nil
}

// PRCreate opens a PR from head with the given title and body, returning
// the new PR's URL (gh prints it on success). MAQ-320: the outbox
// drainer's create fallback when no PR exists for the head branch.
func (Runner) PRCreate(ctx context.Context, head, title, body string) (string, error) {
	cmd := exec.CommandContext(ctx, "gh", "pr", "create", "--head", head,
		"--title", title, "--body", body)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gh pr create --head %s: %w", head, err)
	}
	url := strings.TrimSpace(string(out))
	if url == "" {
		return "", fmt.Errorf("gh pr create --head %s: empty output — no PR url", head)
	}
	return url, nil
}

// PRView returns the PR's title and body — the read half of the MAQ-363
// pre-review hygiene lint.
func (Runner) PRView(ctx context.Context, pr int) (pipeline.PRSnapshot, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", "pr", "view", fmt.Sprint(pr),
		"--json", "title,body")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return pipeline.PRSnapshot{}, fmt.Errorf("gh pr view %d title,body: %s: %w",
			pr, strings.TrimSpace(stderr.String()), err)
	}
	var v struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return pipeline.PRSnapshot{}, fmt.Errorf("gh pr view %d payload: %w", pr, err)
	}
	return pipeline.PRSnapshot{Title: v.Title, Body: v.Body}, nil
}

// PRUpdate writes the repaired title/body back — the write half of the
// MAQ-363 pre-review hygiene lint. Uses the pipeline bot identity when one
// is configured, like every other machine-authored PR mutation.
func (r Runner) PRUpdate(ctx context.Context, pr int, title, body string) error {
	cmd := exec.CommandContext(ctx, "gh", "pr", "edit", fmt.Sprint(pr),
		"--title", title, "--body", body)
	cmd.Env = r.commentPostEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh pr edit %d: %s: %w", pr, strings.TrimSpace(string(out)), err)
	}
	return nil
}
