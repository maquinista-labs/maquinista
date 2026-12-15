package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBuildPRBody_FromTemplateContract(t *testing.T) {
	tmpl := "Repo PR template guidance.\n\n## What?\n\n<!-- summary -->\n\n## Why?\n\n<!-- motivation -->\n"
	body := BuildPRBody(tmpl, "MAQ-363", "[MAQ-363] Add PR pre-lint", "Add PR pre-lint")
	for _, want := range []string{"Repo PR template guidance.", "## What?", "## Why?", "[MAQ-363]", "Add PR pre-lint"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
	if strings.Index(body, "## What?") > strings.Index(body, "## Why?") {
		t.Fatalf("What? must precede Why?:\n%s", body)
	}
	if strings.Contains(body, "<!--") {
		t.Fatalf("template comments leaked into body:\n%s", body)
	}
}

func TestLintPRHygiene_RepairsTitleAndBody(t *testing.T) {
	res := LintPRHygiene(defaultPRTemplate, "MAQ-363", "[MAQ-363] add pre-lint",
		"improvised body without sections", "Add pre-lint")
	if res.Unfixable != "" {
		t.Fatalf("unfixable: %s", res.Unfixable)
	}
	if res.Title != "[MAQ-363] Add pre-lint" {
		t.Fatalf("title = %q", res.Title)
	}
	if !strings.Contains(res.Body, "## What?") || !strings.Contains(res.Body, "## Why?") ||
		!strings.Contains(res.Body, "[MAQ-363]") {
		t.Fatalf("repaired body = %q", res.Body)
	}
	if len(res.Issues) == 0 || !res.Changed() {
		t.Fatalf("issues = %v, want repaired violations", res.Issues)
	}
}

func TestLintPRHygiene_ValidShapeUntouched(t *testing.T) {
	title := "[MAQ-363] Add pre-lint"
	body := "## What?\n\nAdd pre-lint.\n\n## Why?\n\nImplements [MAQ-363].\n"
	res := LintPRHygiene(defaultPRTemplate, "MAQ-363", title, body, "")
	if res.Unfixable != "" || res.Changed() {
		t.Fatalf("valid PR shape changed: %+v", res)
	}
	if res.Title != title || res.Body != body {
		t.Fatalf("valid PR shape mutated: %+v", res)
	}
}

func TestLintPRHygiene_KeyMustBeInWhy(t *testing.T) {
	body := "## What?\n\nImplements [MAQ-363].\n\n## Why?\n\nMotivation only.\n"
	res := LintPRHygiene(defaultPRTemplate, "MAQ-363", "[MAQ-363] Add pre-lint", body, "")
	if res.Unfixable != "" {
		t.Fatalf("unfixable: %s", res.Unfixable)
	}
	if !res.Changed() {
		t.Fatalf("key outside Why? was accepted unchanged: %+v", res)
	}
	if !strings.Contains(strings.ToLower(extractPRSection(res.Body, prBodyWhyRe)), "maq-363") {
		t.Fatalf("repaired Why? does not cite the key: %q", res.Body)
	}
}

func TestRetryPRHygiene_RetriesTransientFailures(t *testing.T) {
	oldDelay := prHygieneRetryDelay
	prHygieneRetryDelay = 0
	defer func() { prHygieneRetryDelay = oldDelay }()

	calls := 0
	snap, err := retryPRHygiene(context.Background(), "reading PR #1", func() (PRSnapshot, error) {
		calls++
		if calls < prHygieneRetryAttempts {
			return PRSnapshot{}, fmt.Errorf("transient")
		}
		return PRSnapshot{Title: "ok"}, nil
	})
	if err != nil {
		t.Fatalf("retryPRHygiene: %v", err)
	}
	if snap.Title != "ok" || calls != prHygieneRetryAttempts {
		t.Fatalf("snapshot = %+v after %d calls, want ok after %d", snap, calls, prHygieneRetryAttempts)
	}
}

func TestLintPRHygiene_NoKeyIsMechanicalFailure(t *testing.T) {
	res := LintPRHygiene(defaultPRTemplate, "", "some title", "no sections", "some title")
	if res.Unfixable == "" {
		t.Fatalf("expected unfixable without a MAQ-NN key, got %+v", res)
	}
}

func TestOutbox_CreatePath_RendersTemplateBody(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('ob-hyg', '[MAQ-363] create me', 'ready_to_merge', $1)`, worktree)
	execOK(t, pool, `INSERT INTO task_outbox (task_id, kind) VALUES ('ob-hyg', 'open_pr')`)

	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/363"}
	it := claimOne(t, pool, "ob-hyg")
	if err := runIntent(ctx, pool, gh, DefaultOutboxConfig(), it); err != nil {
		t.Fatalf("runIntent: %v", err)
	}
	if len(gh.createdTitles) != 1 || gh.createdTitles[0] != "[MAQ-363] Create me" {
		t.Fatalf("created titles = %v, want normalized sentence-case + key", gh.createdTitles)
	}
	if len(gh.createdBodies) != 1 {
		t.Fatalf("created bodies = %v", gh.createdBodies)
	}
	body := gh.createdBodies[0]
	for _, want := range []string{"## What?", "## Why?", "[MAQ-363]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("created body missing %q: %s", want, body)
		}
	}
}

// hygieneGh adds the optional MAQ-363 view/edit surface to the shared fake.
type hygieneGh struct {
	*fakeGh
	snap      PRSnapshot
	viewErr   error
	updateErr error
	updates   []PRSnapshot
}

func (h *hygieneGh) PRView(ctx context.Context, pr int) (PRSnapshot, error) {
	if h.viewErr != nil {
		return PRSnapshot{}, h.viewErr
	}
	return h.snap, nil
}

func (h *hygieneGh) PRUpdate(ctx context.Context, pr int, title, body string) error {
	if h.updateErr != nil {
		return h.updateErr
	}
	h.updates = append(h.updates, PRSnapshot{Title: title, Body: body})
	return nil
}

func seedHygieneReviewTask(t *testing.T, pool *pgxpool.Pool, taskID, title string) {
	t.Helper()
	execOK(t, pool, `INSERT INTO tasks (id, title, status, worktree_path, pr_url, metadata)
		VALUES ($1, $2, 'review', '/tmp/wt-hyg', 'https://github.com/o/r/pull/363',
		        '{"ticket_issue_id":"uuid-hyg"}'::jsonb)`, taskID, title)
}

func TestDispatch_PreReviewLintRepairsBeforeSpawn(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedHygieneReviewTask(t, pool, "th-repair", "[MAQ-363] add pre-lint")

	gh := &hygieneGh{fakeGh: &fakeGh{}, snap: PRSnapshot{
		Title: "add pre-lint",
		Body:  "improvised",
	}}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: false}
	if err := dispatchPassWith(ctx, pool, gh, sp, DefaultImplementorIdleAfter, DefaultMaxDispatchAttempts, parkFanout{}); err != nil {
		t.Fatalf("dispatchPassWith: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 after repair", len(sp.spawns))
	}
	if len(gh.updates) != 1 {
		t.Fatalf("updates = %v, want one repaired PR update", gh.updates)
	}
	if got := gh.updates[0].Title; got != "[MAQ-363] Add pre-lint" {
		t.Fatalf("updated title = %q", got)
	}
	if body := gh.updates[0].Body; !strings.Contains(body, "## What?") ||
		!strings.Contains(body, "## Why?") || !strings.Contains(body, "[MAQ-363]") {
		t.Fatalf("updated body = %q", body)
	}
	if got := taskCol(t, pool, "th-repair", "status"); got != "review" {
		t.Fatalf("status = %q, want review (spawn proceeded)", got)
	}
	if got := taskCol(t, pool, "th-repair", "review_rounds"); got != "1" {
		t.Fatalf("review_rounds = %q, want the normal first round", got)
	}
}

func TestDispatch_PreReviewLintFailureParksMechanical(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedHygieneReviewTask(t, pool, "th-fail", "[MAQ-363] add pre-lint")

	gh := &hygieneGh{fakeGh: &fakeGh{}, viewErr: fmt.Errorf("gh unavailable")}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: false}
	if err := dispatchPassWith(ctx, pool, gh, sp, DefaultImplementorIdleAfter, DefaultMaxDispatchAttempts, parkFanout{}); err != nil {
		t.Fatalf("dispatchPassWith: %v", err)
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0 (mechanical failure)", len(sp.spawns))
	}
	if got := taskCol(t, pool, "th-fail", "status"); got != "pending_approval" {
		t.Fatalf("status = %q, want pending_approval", got)
	}
	if got := taskCol(t, pool, "th-fail", "review_rounds"); got != "0" {
		t.Fatalf("review_rounds = %q, want 0 (no review round consumed)", got)
	}
	var kind, content string
	if err := pool.QueryRow(ctx, `SELECT kind, content FROM task_context WHERE task_id='th-fail'`).
		Scan(&kind, &content); err != nil {
		t.Fatalf("task_context: %v", err)
	}
	if kind != prHygieneFailureKind {
		t.Fatalf("context kind = %q, want %q (distinct from review verdict)", kind, prHygieneFailureKind)
	}
	if !strings.Contains(content, "mechanical failure") || !strings.Contains(content, "not a review verdict") {
		t.Fatalf("context content = %q", content)
	}
}
