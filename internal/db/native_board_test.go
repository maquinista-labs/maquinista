package db

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func TestMigration080_NativeBoardSchema(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	var key string
	var next int64
	if err := pool.QueryRow(ctx,
		`SELECT key, next_issue_number FROM projects WHERE id = 'maq'`).Scan(&key, &next); err != nil {
		t.Fatalf("seed project lookup: %v", err)
	}
	if key != "MAQ" || next != 1 {
		t.Fatalf("seed project = (%q, %d), want (MAQ, 1)", key, next)
	}

	columns := []struct {
		table, column, dataType string
	}{
		{"projects", "archived_at", "timestamp with time zone"},
		{"projects", "next_issue_number", "bigint"},
		{"issues", "id", "text"},
		{"issues", "archived_at", "timestamp with time zone"},
		{"issues", "priority", "smallint"},
		{"issue_comments", "id", "text"},
		{"issue_events", "before", "jsonb"},
		{"issue_events", "after", "jsonb"},
	}
	for _, c := range columns {
		var got string
		if err := pool.QueryRow(ctx, `
			SELECT data_type FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2
		`, c.table, c.column).Scan(&got); err != nil {
			t.Errorf("%s.%s missing: %v", c.table, c.column, err)
			continue
		}
		if got != c.dataType {
			t.Errorf("%s.%s type = %q, want %q", c.table, c.column, got, c.dataType)
		}
	}

	for _, idx := range []string{
		"idx_issues_project_state_priority",
		"idx_issues_labels",
		"idx_issue_relations_blocked",
		"idx_issue_comments_issue_created",
		"idx_issues_project_archived",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_indexes WHERE schemaname = 'public' AND indexname = $1
			)
		`, idx).Scan(&exists); err != nil {
			t.Fatalf("index lookup %s: %v", idx, err)
		}
		if !exists {
			t.Errorf("index %s missing", idx)
		}
	}
}

func TestNativeBoardConstraintsAndEvents(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	a := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "A", CreatedBy: "operator"})
	b := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "B", CreatedBy: "operator"})

	// State/priority CHECKs.
	expectExecError(t, ctx, pool, `UPDATE issues SET state = 'Nope' WHERE id = $1`, a.ID)
	expectExecError(t, ctx, pool, `UPDATE issues SET priority = 5 WHERE id = $1`, a.ID)
	// Malformed key and self-edge are refused by the DB.
	expectExecError(t, ctx, pool, `
		INSERT INTO issues (id, project_id, key, title)
		VALUES ('bad-key', 'maq', 'not-a-key', 'bad')`)
	expectExecError(t, ctx, pool, `
		INSERT INTO issue_relations (blocker_id, blocked_id) VALUES ($1, $1)`, a.ID)

	// Duplicate relation insert is idempotent through the helper and records
	// exactly one relation event.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin relation tx: %v", err)
	}
	inserted, err := AddIssueRelation(ctx, tx, a.ID, b.ID, "operator")
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("add relation: %v", err)
	}
	if !inserted {
		tx.Rollback(ctx)
		t.Fatal("first relation insert reported no row")
	}
	inserted, err = AddIssueRelation(ctx, tx, a.ID, b.ID, "operator")
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("duplicate relation: %v", err)
	}
	if inserted {
		tx.Rollback(ctx)
		t.Fatal("duplicate relation insert reported a row")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit relation tx: %v", err)
	}
	if got := countEvents(t, ctx, pool, b.ID, "relation"); got != 1 {
		t.Fatalf("relation events for blocked issue = %d, want 1", got)
	}

	// A no-op update neither bumps updated_at nor writes an event.
	before := readIssue(t, ctx, pool, a.ID)
	eventsBefore := countEvents(t, ctx, pool, a.ID, "")
	time.Sleep(10 * time.Millisecond)
	title := before.Title
	if _, err := updateIssue(t, ctx, pool, a.ID, "engine", IssuePatch{Title: &title}); err != nil {
		t.Fatalf("no-op update: %v", err)
	}
	after := readIssue(t, ctx, pool, a.ID)
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("no-op update bumped updated_at: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
	if got := countEvents(t, ctx, pool, a.ID, ""); got != eventsBefore {
		t.Errorf("no-op update wrote an event: %d -> %d", eventsBefore, got)
	}

	// A real state change bumps updated_at and writes exactly one event with
	// before/after state.
	state := "In Progress"
	if _, err := updateIssue(t, ctx, pool, a.ID, "engine", IssuePatch{State: &state}); err != nil {
		t.Fatalf("state update: %v", err)
	}
	changed := readIssue(t, ctx, pool, a.ID)
	if !changed.UpdatedAt.After(before.UpdatedAt) {
		t.Errorf("state update did not bump updated_at: %v -> %v", before.UpdatedAt, changed.UpdatedAt)
	}
	if got := countEvents(t, ctx, pool, a.ID, "state"); got != 1 {
		t.Fatalf("state events = %d, want 1", got)
	}
	var actor string
	var beforeState, afterState string
	if err := pool.QueryRow(ctx, `
		SELECT actor, before->>'state', after->>'state'
		FROM issue_events WHERE issue_id = $1 AND kind = 'state'
		ORDER BY id DESC LIMIT 1
	`, a.ID).Scan(&actor, &beforeState, &afterState); err != nil {
		t.Fatalf("state event lookup: %v", err)
	}
	if actor != "engine" || beforeState != "Backlog" || afterState != "In Progress" {
		t.Errorf("state event = actor %q, %q -> %q; want engine, Backlog -> In Progress", actor, beforeState, afterState)
	}

	// Priority and label changes each record one event.
	priority := int16(2)
	if _, err := updateIssue(t, ctx, pool, a.ID, "operator", IssuePatch{Priority: &priority}); err != nil {
		t.Fatalf("priority update: %v", err)
	}
	labels := []string{"pipeline", "repo:maquinista"}
	if _, err := updateIssue(t, ctx, pool, a.ID, "operator", IssuePatch{Labels: &labels}); err != nil {
		t.Fatalf("labels update: %v", err)
	}
	if got := countEvents(t, ctx, pool, a.ID, "priority"); got != 1 {
		t.Errorf("priority events = %d, want 1", got)
	}
	if got := countEvents(t, ctx, pool, a.ID, "labels"); got != 1 {
		t.Errorf("labels events = %d, want 1", got)
	}

	// Direct SQL is not the supported path, but the trigger still keeps the
	// audit durable (the finding that motivated trigger enforcement).
	directEvents := countEvents(t, ctx, pool, b.ID, "state")
	if _, err := pool.Exec(ctx, `UPDATE issues SET state = 'Todo' WHERE id = $1`, b.ID); err != nil {
		t.Fatalf("direct state update: %v", err)
	}
	if got := countEvents(t, ctx, pool, b.ID, "state"); got != directEvents+1 {
		t.Errorf("direct state update events = %d, want %d", got, directEvents+1)
	}
	var directActor string
	if err := pool.QueryRow(ctx, `
		SELECT actor FROM issue_events
		WHERE issue_id = $1 AND kind = 'state' ORDER BY id DESC LIMIT 1
	`, b.ID).Scan(&directActor); err != nil {
		t.Fatalf("direct event actor: %v", err)
	}
	if directActor != "system" {
		t.Errorf("direct SQL event actor = %q, want system", directActor)
	}

	// issue_events is append-only, including direct DELETE while the card
	// still exists (only the FK cascade after deleting the card may remove
	// rows).
	expectExecError(t, ctx, pool, `UPDATE issue_events SET actor = 'tampered' WHERE issue_id = $1`, a.ID)
	expectExecError(t, ctx, pool, `DELETE FROM issue_events WHERE issue_id = $1`, a.ID)

	// Deleting a card cascades comments/relations/events but leaves the other
	// card and its rows intact.
	c := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "C", CreatedBy: "operator"})
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin cascade tx: %v", err)
	}
	if _, err := AddIssueRelation(ctx, tx, c.ID, a.ID, "operator"); err != nil {
		tx.Rollback(ctx)
		t.Fatalf("cascade relation: %v", err)
	}
	if err := AddIssueComment(ctx, tx, "comment-c", c.ID, "operator", "hello", "operator"); err != nil {
		tx.Rollback(ctx)
		t.Fatalf("cascade comment: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit cascade tx: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM issues WHERE id = $1`, c.ID); err != nil {
		t.Fatalf("delete issue: %v", err)
	}
	for table, where := range map[string]string{
		"issue_comments":  `issue_id = $1`,
		"issue_relations": `blocker_id = $1 OR blocked_id = $1`,
		"issue_events":    `issue_id = $1`,
	} {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` WHERE `+where, c.ID).Scan(&n); err != nil {
			t.Fatalf("count %s after cascade: %v", table, err)
		}
		if n != 0 {
			t.Errorf("%s rows survived cascade: %d", table, n)
		}
	}
	var exists int
	if err := pool.QueryRow(ctx, `SELECT 1 FROM issues WHERE id = $1`, a.ID).Scan(&exists); err != nil {
		t.Fatalf("unrelated issue lost: %v", err)
	}
}

func TestNativeBoardKeyAllocation(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	const workers = 16
	keys := make([]string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tx, err := pool.Begin(ctx)
			if err != nil {
				errs <- err
				return
			}
			defer tx.Rollback(ctx)
			issue, err := CreateIssue(ctx, tx, CreateIssueParams{
				ProjectID: "maq",
				Title:     "concurrent",
				CreatedBy: "engine",
			})
			if err != nil {
				errs <- err
				return
			}
			if err := tx.Commit(ctx); err != nil {
				errs <- err
				return
			}
			keys[i] = issue.Key
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent allocation: %v", err)
	}

	// Sort by the numeric suffix, not lexically: MAQ-10 must follow MAQ-9.
	sort.Slice(keys, func(i, j int) bool {
		a, _ := strconv.Atoi(strings.TrimPrefix(keys[i], "MAQ-"))
		b, _ := strconv.Atoi(strings.TrimPrefix(keys[j], "MAQ-"))
		return a < b
	})
	for i, key := range keys {
		want := "MAQ-" + strconv.Itoa(i+1)
		if key != want {
			t.Fatalf("keys[%d] = %q, want %q (all: %v)", i, key, want, keys)
		}
	}

	// A failed insert burns its number: the sequence advance is not rolled
	// back with the transaction, so the next successful card skips it rather
	// than reusing a key (TB-01).
	first := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "first"})
	if first.Key != "MAQ-17" {
		t.Fatalf("first post-concurrency key = %q, want MAQ-17", first.Key)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin failed-insert tx: %v", err)
	}
	key, _, err := AllocateIssueKey(ctx, tx, "maq")
	if err != nil {
		tx.Rollback(ctx)
		t.Fatalf("allocate before failed insert: %v", err)
	}
	if key != "MAQ-18" {
		tx.Rollback(ctx)
		t.Fatalf("allocated key = %q, want MAQ-18", key)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO issues (id, project_id, key, title)
		VALUES ('duplicate-key', 'maq', $1, 'duplicate')
	`, first.Key); err == nil {
		tx.Rollback(ctx)
		t.Fatal("duplicate key insert unexpectedly succeeded")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback failed insert: %v", err)
	}
	next := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "after rollback"})
	if next.Key != "MAQ-19" {
		t.Fatalf("key after rolled-back insert = %q, want MAQ-19 (MAQ-18 burned, never reused)", next.Key)
	}
}

func TestMigration080_ExistingDataAndReapply(t *testing.T) {
	const name = "080_native_board.sql"
	ctx := context.Background()

	// Build a pre-080 database carrying the bridge's existing tasks/map rows,
	// then roll an 080 attempt back and apply it for real. This is the TB-01
	// acceptance path (existing data + rollback/reapply), not just the fresh
	// full migration chain.
	pool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		if err := applyMigrationsBefore(pool, name); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO tasks (id, title) VALUES ('pre080-task', 'pre-080 task')
		`); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
			VALUES ('pre080-issue', 'MAQ-999', 'maq', 'pre080-task')
		`); err != nil {
			return err
		}

		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Rollback(ctx); err != nil {
			return err
		}

		if _, err := RunMigrations(pool); err != nil {
			return err
		}
		// Reapply over the now-existing board schema/data (idempotent).
		if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
			return err
		}
		return nil
	})

	var tasks, maps int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM tasks WHERE id = 'pre080-task'),
		       (SELECT count(*) FROM ticket_issue_map WHERE issue_id = 'pre080-issue')
	`).Scan(&tasks, &maps); err != nil {
		t.Fatalf("existing bridge rows lookup: %v", err)
	}
	if tasks != 1 || maps != 1 {
		t.Fatalf("pre-080 rows = tasks:%d maps:%d, want 1/1", tasks, maps)
	}

	first := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "after existing data"})
	if first.Key != "MAQ-1" {
		t.Fatalf("first key after 080 on existing data = %q, want MAQ-1", first.Key)
	}

	// A second reapply with a card already present must not reset the
	// allocator or duplicate the seed. The next card increments normally.
	sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
	if err != nil {
		t.Fatalf("read migration 080: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
		t.Fatalf("reapply 080 with existing card: %v", err)
	}
	second := mustCreateIssue(t, ctx, pool, CreateIssueParams{ProjectID: "maq", Title: "after reapply"})
	if second.Key != "MAQ-2" {
		t.Fatalf("key after reapply = %q, want MAQ-2", second.Key)
	}
	var projects int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projects WHERE id = 'maq'`).Scan(&projects); err != nil {
		t.Fatalf("seed project count: %v", err)
	}
	if projects != 1 {
		t.Fatalf("seed project rows = %d, want 1", projects)
	}
}

// applyMigrationsBefore applies the embedded migration chain strictly before
// stopAt, leaving schema_migrations ready for RunMigrations to continue.
func applyMigrationsBefore(pool *pgxpool.Pool, stopAt string) error {
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			filename   TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)
	`); err != nil {
		return err
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if name >= stopAt {
			break
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (filename) VALUES ($1)`, name); err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

func mustCreateIssue(t *testing.T, ctx context.Context, pool *pgxpool.Pool, p CreateIssueParams) Issue {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin create issue: %v", err)
	}
	defer tx.Rollback(ctx)
	issue, err := CreateIssue(ctx, tx, p)
	if err != nil {
		t.Fatalf("create issue: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit create issue: %v", err)
	}
	return issue
}

func updateIssue(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id, actor string, patch IssuePatch) (Issue, error) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin update issue: %v", err)
	}
	defer tx.Rollback(ctx)
	issue, err := UpdateIssue(ctx, tx, id, actor, patch)
	if err != nil {
		return Issue{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit update issue: %v", err)
	}
	return issue, nil
}

func readIssue(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) Issue {
	t.Helper()
	issue, err := scanIssue(pool.QueryRow(ctx, `SELECT `+issueColumns+` FROM issues WHERE id = $1`, id))
	if err != nil {
		t.Fatalf("read issue %s: %v", id, err)
	}
	return issue
}

func countEvents(t *testing.T, ctx context.Context, pool *pgxpool.Pool, issueID, kind string) int {
	t.Helper()
	var n int
	var err error
	if kind == "" {
		err = pool.QueryRow(ctx, `SELECT count(*) FROM issue_events WHERE issue_id = $1`, issueID).Scan(&n)
	} else {
		err = pool.QueryRow(ctx, `SELECT count(*) FROM issue_events WHERE issue_id = $1 AND kind = $2`, issueID, kind).Scan(&n)
	}
	if err != nil {
		t.Fatalf("count events for %s: %v", issueID, err)
	}
	return n
}

func expectExecError(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err == nil {
		t.Fatalf("expected SQL error for %q", sql)
	}
}
