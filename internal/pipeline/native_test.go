package pipeline

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

func nativeCreateIssue(t *testing.T, pool *pgxpool.Pool, p db.CreateIssueParams) db.Issue {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin native issue: %v", err)
	}
	defer tx.Rollback(ctx)
	iss, err := db.CreateIssue(ctx, tx, p)
	if err != nil {
		t.Fatalf("create native issue %+v: %v", p, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit native issue: %v", err)
	}
	return iss
}

func nativeSetCreatedAt(t *testing.T, pool *pgxpool.Pool, id string, at time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE issues SET created_at = $2 WHERE id = $1`, id, at); err != nil {
		t.Fatalf("set created_at %s: %v", id, err)
	}
}

func nativeEventCount(t *testing.T, pool *pgxpool.Pool, issueID, kind string) int {
	t.Helper()
	var n int
	query := `SELECT count(*) FROM issue_events WHERE issue_id = $1`
	args := []any{issueID}
	if kind != "" {
		query += ` AND kind = $2`
		args = append(args, kind)
	}
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("event count %s/%s: %v", issueID, kind, err)
	}
	return n
}

func nativeIssueState(t *testing.T, pool *pgxpool.Pool, issueID string) string {
	t.Helper()
	var state string
	if err := pool.QueryRow(context.Background(),
		`SELECT state FROM issues WHERE id = $1`, issueID).Scan(&state); err != nil {
		t.Fatalf("read state %s: %v", issueID, err)
	}
	return state
}

func TestNativeProviderLanes(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	prov := NewNativeProvider(pool)

	base := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	todoOld := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Todo heal", Description: "heal body",
		State: "Todo", Priority: 2, Labels: []string{HealLabelName},
		URL: "https://board.test/MAQ-old",
	})
	todoNew := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Todo pipeline", Description: "pipeline body",
		State: "Todo", Priority: 1, Labels: []string{PipelineLabelName, "repo:maquinista"},
	})
	todoUntyped := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Todo untyped", State: "Todo", Priority: 1,
	})
	todoOperator := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Todo operator", State: "Todo", Labels: []string{OperatorLabelName},
	})
	// Oldest-first: the heal card was created later in wall time but is
	// older in board order.
	nativeSetCreatedAt(t, pool, todoOld.ID, base)
	nativeSetCreatedAt(t, pool, todoNew.ID, base.Add(time.Minute))
	nativeSetCreatedAt(t, pool, todoUntyped.ID, base.Add(-time.Minute))
	nativeSetCreatedAt(t, pool, todoOperator.ID, base.Add(-2*time.Minute))

	intake, err := prov.IntakeIssues(ctx, "maq")
	if err != nil {
		t.Fatalf("IntakeIssues: %v", err)
	}
	if len(intake) != 2 {
		t.Fatalf("IntakeIssues returned %d cards, want 2: %+v", len(intake), intake)
	}
	if intake[0].ID != todoOld.ID || intake[1].ID != todoNew.ID {
		t.Fatalf("IntakeIssues order = [%s %s], want [%s %s] (oldest first)",
			intake[0].Key, intake[1].Key, todoOld.Key, todoNew.Key)
	}
	if got := intake[0]; got.Key != todoOld.Key || got.Title != "Todo heal" ||
		got.Description != "heal body" || got.URL != "https://board.test/MAQ-old" ||
		got.Priority != 2 || got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("heal issue projection = %+v", got)
	}
	if len(intake[0].Labels) != 1 || intake[0].Labels[0] != HealLabelName {
		t.Fatalf("heal labels = %#v", intake[0].Labels)
	}
	if len(intake[1].Labels) != 2 || intake[1].Labels[0] != PipelineLabelName ||
		intake[1].Labels[1] != "repo:maquinista" {
		t.Fatalf("pipeline labels = %#v", intake[1].Labels)
	}

	backlogP2 := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Backlog p2", State: "Backlog", Priority: 2,
		Labels: []string{PipelineLabelName},
	})
	backlogP1 := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Backlog p1", State: "Backlog", Priority: 1,
		Labels: []string{PipelineLabelName},
	})
	nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Backlog heal", State: "Backlog", Priority: 1,
		Labels: []string{HealLabelName},
	})
	nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Backlog untyped", State: "Backlog", Priority: 1,
	})
	nativeSetCreatedAt(t, pool, backlogP2.ID, base)
	nativeSetCreatedAt(t, pool, backlogP1.ID, base.Add(time.Minute))

	backlog, err := prov.BacklogIssues(ctx, "maq")
	if err != nil {
		t.Fatalf("BacklogIssues: %v", err)
	}
	if len(backlog) != 2 {
		t.Fatalf("BacklogIssues returned %d cards, want 2: %+v", len(backlog), backlog)
	}
	if backlog[0].ID != backlogP1.ID || backlog[1].ID != backlogP2.ID {
		t.Fatalf("BacklogIssues order = [%s %s], want priority order [%s %s]",
			backlog[0].Key, backlog[1].Key, backlogP1.Key, backlogP2.Key)
	}

	cols, err := prov.Columns(ctx, "maq")
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	wantCols := map[Column]string{
		ColInProgress: "In Progress", ColInReview: "In Review",
		ColChangesRequested: "Changes Requested", ColNeedsHuman: "Needs Human",
		ColReadyToMerge: "Ready to Merge", ColDone: "Done", ColBacklog: "Backlog",
	}
	if len(cols) != len(wantCols) {
		t.Fatalf("Columns returned %d lanes, want %d: %+v", len(cols), len(wantCols), cols)
	}
	for col, want := range wantCols {
		if cols[col] != want {
			t.Errorf("Columns[%s] = %q, want %q", col, cols[col], want)
		}
	}
}

func TestNativeProviderIssueShape(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	labelFree := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "No labels", State: "Todo", Priority: 0,
	})
	labelled := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Labelled", State: "Todo", Priority: 4,
		Labels: []string{PipelineLabelName},
	})

	read := func(id string) Issue {
		t.Helper()
		iss, err := scanNativeIssue(pool.QueryRow(ctx,
			`SELECT `+nativeIssueColumns+` FROM issues WHERE id = $1`, id))
		if err != nil {
			t.Fatalf("scan issue %s: %v", id, err)
		}
		return iss
	}

	got := read(labelFree.ID)
	if got.Labels != nil {
		t.Fatalf("label-free labels = %#v, want nil", got.Labels)
	}
	if got.Priority != 0 {
		t.Fatalf("label-free priority = %d, want 0 (no priority)", got.Priority)
	}
	if got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("label-free timestamps = %v/%v, want non-zero", got.CreatedAt, got.UpdatedAt)
	}
	if got.URL != "" {
		t.Fatalf("label-free URL = %q, want empty", got.URL)
	}
	if labels := read(labelled.ID).Labels; len(labels) != 1 || labels[0] != PipelineLabelName {
		t.Fatalf("labelled labels = %#v", labels)
	}
}

func TestNativeProviderPromoteGuard(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	prov := NewNativeProvider(pool)

	backlog := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Promotable", State: "Backlog",
		Labels: []string{PipelineLabelName},
	})
	if err := prov.PromoteIssue(ctx, backlog.ID, TodoStateName); err != nil {
		t.Fatalf("PromoteIssue Backlog->Todo: %v", err)
	}
	if got := nativeIssueState(t, pool, backlog.ID); got != TodoStateName {
		t.Fatalf("state after promote = %q, want %q", got, TodoStateName)
	}
	if got := nativeEventCount(t, pool, backlog.ID, "state"); got != 1 {
		t.Fatalf("state events after promote = %d, want 1", got)
	}
	var actor string
	if err := pool.QueryRow(ctx, `
		SELECT actor FROM issue_events
		WHERE issue_id = $1 AND kind = 'state' ORDER BY id DESC LIMIT 1
	`, backlog.ID).Scan(&actor); err != nil {
		t.Fatalf("promote event actor: %v", err)
	}
	if actor != "engine" {
		t.Fatalf("promote event actor = %q, want engine", actor)
	}

	// Repeating an already-Todo promotion is a successful no-op: no new
	// event, no state churn.
	if err := prov.PromoteIssue(ctx, backlog.ID, TodoStateName); err != nil {
		t.Fatalf("repeat PromoteIssue: %v", err)
	}
	if got := nativeEventCount(t, pool, backlog.ID, "state"); got != 1 {
		t.Fatalf("repeat PromoteIssue wrote state events = %d, want 1", got)
	}

	inProgress := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Wrong source", State: "In Progress",
		Labels: []string{PipelineLabelName},
	})
	err := prov.PromoteIssue(ctx, inProgress.ID, TodoStateName)
	if !errors.Is(err, ErrNativeStateConflict) {
		t.Fatalf("wrong-source PromoteIssue error = %v, want ErrNativeStateConflict", err)
	}
	if got := nativeIssueState(t, pool, inProgress.ID); got != "In Progress" {
		t.Fatalf("wrong-source state = %q, want In Progress", got)
	}
	if got := nativeEventCount(t, pool, inProgress.ID, "state"); got != 0 {
		t.Fatalf("wrong-source wrote %d state events, want 0", got)
	}
	if err := prov.PromoteIssue(ctx, inProgress.ID, "Done"); !errors.Is(err, ErrNativeStateConflict) {
		t.Fatalf("wrong-target PromoteIssue error = %v, want ErrNativeStateConflict", err)
	}
	if err := prov.PromoteIssue(ctx, "does-not-exist", TodoStateName); !errors.Is(err, ErrIssueGone) {
		t.Fatalf("missing PromoteIssue error = %v, want ErrIssueGone", err)
	}
}

func TestNativeProviderSetIssueColumn(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	prov := NewNativeProvider(pool)

	iss := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Projection", State: "Todo",
		Labels: []string{PipelineLabelName},
	})
	cols, err := prov.Columns(ctx, "maq")
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	for _, col := range []Column{ColInProgress, ColInReview, ColChangesRequested,
		ColNeedsHuman, ColReadyToMerge, ColDone, ColBacklog} {
		columnID, ok := cols[col]
		if !ok {
			t.Fatalf("Columns missing %s", col)
		}
		if err := prov.SetIssueColumn(ctx, iss.ID, columnID); err != nil {
			t.Fatalf("SetIssueColumn(%s): %v", columnID, err)
		}
		if got := nativeIssueState(t, pool, iss.ID); got != columnID {
			t.Fatalf("state after SetIssueColumn(%s) = %q", columnID, got)
		}
	}
	if got := nativeEventCount(t, pool, iss.ID, "state"); got != 7 {
		t.Fatalf("state events after 7 writes = %d, want 7", got)
	}
	var actor string
	if err := pool.QueryRow(ctx, `
		SELECT actor FROM issue_events
		WHERE issue_id = $1 AND kind = 'state' ORDER BY id DESC LIMIT 1
	`, iss.ID).Scan(&actor); err != nil {
		t.Fatalf("column event actor: %v", err)
	}
	if actor != "engine" {
		t.Fatalf("column event actor = %q, want engine", actor)
	}

	// Board-only lanes and unknown ids are errors, never a guessed state.
	before := nativeIssueState(t, pool, iss.ID)
	beforeEvents := nativeEventCount(t, pool, iss.ID, "state")
	for _, bad := range []string{"Todo", "Canceled", "Nope", ""} {
		if err := prov.SetIssueColumn(ctx, iss.ID, bad); err == nil {
			t.Fatalf("SetIssueColumn(%q) succeeded, want error", bad)
		}
	}
	if got := nativeIssueState(t, pool, iss.ID); got != before {
		t.Fatalf("rejected writes changed state %q -> %q", before, got)
	}
	if got := nativeEventCount(t, pool, iss.ID, "state"); got != beforeEvents {
		t.Fatalf("rejected writes added events: %d -> %d", beforeEvents, got)
	}
	if err := prov.SetIssueColumn(ctx, "does-not-exist", "In Progress"); !errors.Is(err, ErrIssueGone) {
		t.Fatalf("missing SetIssueColumn error = %v, want ErrIssueGone", err)
	}
}

func TestNativeProviderAddIssueLink(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	prov := NewNativeProvider(pool)

	iss := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Link target", State: "In Progress",
		Labels: []string{PipelineLabelName},
	})
	url := "https://github.com/example/repo/pull/42"
	if err := prov.AddIssueLink(ctx, iss.ID, url); err != nil {
		t.Fatalf("AddIssueLink: %v", err)
	}
	// The seam has no dedupe key, so the raw append happens again. The sync
	// caller's pr_url_synced marker owns exactly-once delivery.
	if err := prov.AddIssueLink(ctx, iss.ID, url); err != nil {
		t.Fatalf("retry AddIssueLink: %v", err)
	}
	rows, err := pool.Query(ctx, `
		SELECT author, body FROM issue_comments
		WHERE issue_id = $1 ORDER BY created_at, id`, iss.ID)
	if err != nil {
		t.Fatalf("read comments: %v", err)
	}
	defer rows.Close()
	var bodies []string
	for rows.Next() {
		var author, body string
		if err := rows.Scan(&author, &body); err != nil {
			t.Fatalf("scan comment: %v", err)
		}
		if author != "engine" {
			t.Fatalf("comment author = %q, want engine", author)
		}
		bodies = append(bodies, body)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("comments rows: %v", err)
	}
	if len(bodies) != 2 {
		t.Fatalf("comments after two raw appends = %d, want 2: %#v", len(bodies), bodies)
	}
	if bodies[0] != "🔗 PR: "+url || bodies[1] != "🔗 PR: "+url {
		t.Fatalf("comment bodies = %#v", bodies)
	}
	if got := nativeEventCount(t, pool, iss.ID, "comment"); got != 2 {
		t.Fatalf("comment events = %d, want 2", got)
	}
	if err := prov.AddIssueLink(ctx, "does-not-exist", url); !errors.Is(err, ErrIssueGone) {
		t.Fatalf("missing AddIssueLink error = %v, want ErrIssueGone", err)
	}
}

func TestNativeProviderIntakeSeesCommittedCardOnly(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	prov := NewNativeProvider(pool)

	before, err := prov.IntakeIssues(ctx, "maq")
	if err != nil {
		t.Fatalf("initial IntakeIssues: %v", err)
	}
	var tasksBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks`).Scan(&tasksBefore); err != nil {
		t.Fatalf("task count before: %v", err)
	}

	// An uncommitted card is not visible to the bridge; a committed one is.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin uncommitted card: %v", err)
	}
	uncommitted, err := db.CreateIssue(ctx, tx, db.CreateIssueParams{
		ProjectID: "maq", Title: "Uncommitted", State: "Todo",
		Labels: []string{PipelineLabelName},
	})
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("create uncommitted card: %v", err)
	}
	during, err := prov.IntakeIssues(ctx, "maq")
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("IntakeIssues during tx: %v", err)
	}
	for _, iss := range during {
		if iss.ID == uncommitted.ID {
			tx.Rollback(ctx)
			t.Fatal("IntakeIssues saw an uncommitted card")
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback uncommitted card: %v", err)
	}

	committed := nativeCreateIssue(t, pool, db.CreateIssueParams{
		ProjectID: "maq", Title: "Committed", State: "Todo",
		Labels: []string{PipelineLabelName},
	})
	after, err := prov.IntakeIssues(ctx, "maq")
	if err != nil {
		t.Fatalf("IntakeIssues after commit: %v", err)
	}
	if len(after) != len(before)+1 {
		t.Fatalf("IntakeIssues size = %d, want %d", len(after), len(before)+1)
	}
	found := false
	for _, iss := range after {
		if iss.ID == committed.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("IntakeIssues did not see committed Todo card %s", committed.Key)
	}
	var tasksAfter int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks`).Scan(&tasksAfter); err != nil {
		t.Fatalf("task count after: %v", err)
	}
	if tasksAfter != tasksBefore {
		t.Fatalf("provider created task rows: %d -> %d", tasksBefore, tasksAfter)
	}
}

func TestNativeProviderHasNoVendorSymbols(t *testing.T) {
	src, err := os.ReadFile("native.go")
	if err != nil {
		t.Fatalf("read native.go: %v", err)
	}
	if len(src) == 0 {
		t.Fatal("native.go is empty")
	}
	for _, banned := range []string{
		"linear", "linearclient", "graphql", "api.linear", "https://",
	} {
		if strings.Contains(strings.ToLower(string(src)), banned) {
			t.Fatalf("native provider file contains forbidden vendor symbol %q", banned)
		}
	}
}
