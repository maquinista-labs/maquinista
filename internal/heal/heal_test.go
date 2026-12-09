package heal

// Tests for the MAQ-273 tier-1 registry + attempt counter. Postgres is the
// system of record (counter lives in heal_attempts), so the counter and the
// production fix run against a real one (dbtest container + full migration
// chain). The guard is structural: TestGuard_NoProcessSurface asserts the
// package never grows an exec/process surface.

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return pool
}

func seedAgentRow(t *testing.T, p *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := p.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, role, status, started_at, last_seen)
		VALUES ($1, 'maquinista', '@1', 'healer', 'running', NOW() - interval '10 minutes', NOW())
		ON CONFLICT (id) DO NOTHING`, id); err != nil {
		t.Fatalf("seed agent %s: %v", id, err)
	}
}

func seedInboxRow(t *testing.T, p *pgxpool.Pool, agentID, tag, status string, attempts int) {
	t.Helper()
	if _, err := p.Exec(context.Background(), `
		INSERT INTO agent_inbox
			(agent_id, from_kind, origin_channel, external_msg_id, content, status, attempts, max_attempts)
		VALUES ($1, 'system', 'task', 'task:' || $2, '{"type":"task"}'::jsonb, $3, $4, 5)
	`, agentID, agentID+"-"+tag, status, attempts); err != nil {
		t.Fatalf("seed inbox row %s/%s: %v", agentID, tag, err)
	}
}

func inboxStatuses(t *testing.T, p *pgxpool.Pool, agentID string) []string {
	t.Helper()
	rows, err := p.Query(context.Background(),
		`SELECT status || ':' || attempts::text FROM agent_inbox WHERE agent_id = $1 ORDER BY enqueued_at`, agentID)
	if err != nil {
		t.Fatalf("query inbox: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}
		out = append(out, s)
	}
	return out
}

func TestGuard_NoProcessSurface(t *testing.T) {
	// The r1-suicide guard is binding, not prose: the heal package must
	// never carry an exec/process surface — fixes are database-scoped
	// remediations on finding-scoped rows. If this test ever goes red, the
	// fix belongs in the heal queue (tier-2), not here.
	out, err := exec.Command("go", "list", "-f", "{{join .Imports \"\\n\"}}", "github.com/maquinista-labs/maquinista/internal/heal").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, imp := range strings.Fields(string(out)) {
		if imp == "os/exec" || imp == "syscall" {
			t.Fatalf("heal package imports %s — the registry has no process surface by guard (package comment)", imp)
		}
	}
}

func TestRegistry_MatchByKind(t *testing.T) {
	r := NewRegistry()
	r.Register(FindingPromptUndelivered, &stubFix{id: "fix-a"})
	if _, ok := r.Match(FindingPromptUndelivered); !ok {
		t.Fatal("registered kind did not match")
	}
	if _, ok := r.Match(FindingEnvFailure); ok {
		t.Fatal("unregistered kind matched")
	}
}

type stubFix struct{ id string }

func (f *stubFix) ID() string { return f.id }
func (f *stubFix) Apply(ctx context.Context, fd Finding) (Outcome, error) {
	return Outcome{Touched: 1, Detail: "stub applied"}, nil
}

func TestRecordAttempt_CountsAndKeepsHistory(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	f := Finding{Kind: FindingPromptUndelivered, DedupKey: "healer-x", AgentID: "healer-x"}

	n, err := RecordAttempt(ctx, p, f, "requeue_dead_inbox", Outcome{Touched: 2, Detail: "requeued 2 rows"}, nil)
	if err != nil || n != 1 {
		t.Fatalf("attempt 1: n=%d err=%v", n, err)
	}
	n, err = RecordAttempt(ctx, p, f, "requeue_dead_inbox", Outcome{}, context.DeadlineExceeded)
	if err != nil || n != 2 {
		t.Fatalf("attempt 2: n=%d err=%v", n, err)
	}

	attempts, history, err := AttemptsFor(ctx, p, f.Kind, f.DedupKey)
	if err != nil {
		t.Fatalf("AttemptsFor: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if len(history) != 2 {
		t.Fatalf("history = %d entries, want 2", len(history))
	}
	if history[0].Fix != "requeue_dead_inbox" || history[0].Outcome != "requeued 2 rows" {
		t.Errorf("history[0] = %+v", history[0])
	}
	if !strings.Contains(history[1].Outcome, "context deadline exceeded") {
		t.Errorf("failed attempt must record the error, got %+v", history[1])
	}

	// A different finding instance (other dedup key) starts at zero — the
	// counter is per finding, not per kind alone.
	other := Finding{Kind: f.Kind, DedupKey: "healer-y", AgentID: "healer-y"}
	if n, _, _ := AttemptsFor(ctx, p, other.Kind, other.DedupKey); n != 0 {
		t.Fatalf("fresh finding attempts = %d, want 0", n)
	}
}

func TestResetQuiet_EndsQuietEpisodes(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	noisy := Finding{Kind: FindingPromptUndelivered, DedupKey: "still-there", AgentID: "still-there"}
	quiet := Finding{Kind: FindingPromptUndelivered, DedupKey: "healed-away", AgentID: "healed-away"}
	for _, f := range []Finding{noisy, quiet} {
		if _, err := RecordAttempt(ctx, p, f, "requeue_dead_inbox", Outcome{Detail: "x"}, nil); err != nil {
			t.Fatalf("RecordAttempt: %v", err)
		}
	}

	if n, err := ResetQuiet(ctx, p, noisy.Kind, map[string]bool{noisy.DedupKey: true}); err != nil || n != 1 {
		t.Fatalf("ResetQuiet: n=%d err=%v", n, err)
	}
	if n, _, _ := AttemptsFor(ctx, p, noisy.Kind, noisy.DedupKey); n != 1 {
		t.Fatalf("seen episode must survive, attempts = %d", n)
	}
	if n, _, _ := AttemptsFor(ctx, p, quiet.Kind, quiet.DedupKey); n != 0 {
		t.Fatalf("quiet episode must be deleted, attempts = %d", n)
	}
	// Another kind's episodes are untouched.
	if _, err := RecordAttempt(ctx, p, Finding{Kind: FindingEnvFailure, DedupKey: "still-there"}, "x", Outcome{}, nil); err != nil {
		t.Fatalf("RecordAttempt: %v", err)
	}
	if n, _, _ := AttemptsFor(ctx, p, FindingEnvFailure, "still-there"); n != 1 {
		t.Fatalf("other-kind episode deleted: attempts = %d", n)
	}
}

func TestRequeueDeadInbox_FlipsDeadRowsPending(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	seedAgentRow(t, p, "healer-abc")
	seedInboxRow(t, p, "healer-abc", "dead-1", "dead", 5)
	seedInboxRow(t, p, "healer-abc", "dead-2", "dead", 5)
	seedInboxRow(t, p, "healer-abc", "done", "processed", 1) // untouched — not the finding's rows

	fix := NewRequeueDeadInbox(p)
	o, err := fix.Apply(ctx, Finding{Kind: FindingPromptUndelivered, DedupKey: "healer-abc", AgentID: "healer-abc"})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if o.Touched != 2 {
		t.Fatalf("touched = %d, want 2", o.Touched)
	}
	got := inboxStatuses(t, p, "healer-abc")
	want := []string{"pending:0", "pending:0", "processed:1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("inbox rows = %v, want %v", got, want)
	}

	// Idempotent: a re-application on the remediated state touches nothing.
	o, err = fix.Apply(ctx, Finding{Kind: FindingPromptUndelivered, DedupKey: "healer-abc", AgentID: "healer-abc"})
	if err != nil {
		t.Fatalf("re-Apply: %v", err)
	}
	if o.Touched != 0 {
		t.Fatalf("re-apply touched = %d, want 0 (idempotent)", o.Touched)
	}
}
