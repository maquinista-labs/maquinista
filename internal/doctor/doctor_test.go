package doctor

// Unit tests for the ADR-0018 D5 sweep (acceptance criteria):
//
//	empty session  → one operator card per agent
//	filled session → no card
//	existing card  → no duplicate (dedup until resolved)
//
// plus the sweep's supporting arms: grace window, auto-resolve on heal /
// on agent-gone, board filing + the retry path, and the expected-spawn
// inference. Postgres is the system of record, so the tests run against a
// real one (dbtest container + full migration chain).

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return pool
}

func seedAgent(t *testing.T, p *pgxpool.Pool, a UnregisteredAgent, session, status string) {
	t.Helper()
	if _, err := p.Exec(context.Background(), `
		INSERT INTO agents
			(id, tmux_session, tmux_window, role, status, runner_type,
			 session_id, handle, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10,
		        NOW() - interval '10 minutes', NOW(), FALSE)
		ON CONFLICT (id) DO UPDATE SET
			session_id = EXCLUDED.session_id,
			handle = EXCLUDED.handle,
			status = EXCLUDED.status,
			started_at = EXCLUDED.started_at`,
		a.ID, a.Session, a.Window, a.Role, status, a.Runner,
		nilIfEmpty(session), nilIfEmpty(a.Handle), a.CWD, a.WindowNm,
	); err != nil {
		t.Fatalf("seed agent %s: %v", a.ID, err)
	}
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// allCards returns every doctor-kind card with its dedup/status shape.
func allCards(t *testing.T, p *pgxpool.Pool) []map[string]any {
	t.Helper()
	rows, err := p.Query(context.Background(), `
		SELECT dedup_key, agent_id, agent_handle, issue_key, status, resolved_by
		FROM operator_cards WHERE kind = $1 ORDER BY id`, Kind)
	if err != nil {
		t.Fatalf("query cards: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var dedup, agentID, handle, status string
		var issueKey, resolvedBy *string
		if err := rows.Scan(&dedup, &agentID, &handle, &issueKey, &status, &resolvedBy); err != nil {
			t.Fatalf("scan: %v", err)
		}
		// Dereference NULLables: a typed-nil *string inside any never == nil.
		ik, rb := "", ""
		if issueKey != nil {
			ik = *issueKey
		}
		if resolvedBy != nil {
			rb = *resolvedBy
		}
		out = append(out, map[string]any{
			"dedup": dedup, "agent_id": agentID, "handle": handle,
			"issue_key": ik, "status": status, "resolved_by": rb,
		})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// countOpen counts OPEN cards of the doctor kind (the dedup-visible state).
func countOpen(t *testing.T, p *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(),
		`SELECT count(*) FROM operator_cards WHERE kind = $1 AND status = 'open'`, Kind).Scan(&n); err != nil {
		t.Fatalf("count open: %v", err)
	}
	return n
}

func notifyCount(t *testing.T, p *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(),
		`SELECT count(*) FROM agent_outbox WHERE agent_id = $1`, pipeline.NotifyAgentID).Scan(&n); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	return n
}

func p0Agent() UnregisteredAgent {
	return UnregisteredAgent{
		ID: "blazing-comet-drift", Handle: "blazing-comet-drift",
		Role: "user", Runner: "claude",
		Session: "maquinista", Window: "@28", WindowNm: "blazing-comet-drift",
		CWD: "/home/barceloneta/code/maquinista", StartedAt: time.Now().Add(-time.Hour),
	}
}

// fakeFiler records filings; FileFails makes the first N file calls fail
// (the retry-path test).
type fakeFiler struct {
	attempts   int // every FileCard call, failed or not
	files      []string
	closed     []string
	FileFails  int
	FailWith   error
	nextIssued int
}

func (f *fakeFiler) FileCard(ctx context.Context, title, body string) (string, string, string, error) {
	f.attempts++
	if f.FileFails > 0 {
		f.FileFails--
		return "", "", "", f.FailWith
	}
	f.nextIssued++
	f.files = append(f.files, title+"|"+body)
	return "iss-" + strconv.Itoa(f.nextIssued), "MAQ-9" + strconv.Itoa(f.nextIssued), "https://linear.app/maq/MAQ-9" + strconv.Itoa(f.nextIssued), nil
}

func (f *fakeFiler) CloseCard(ctx context.Context, issueID string) error {
	f.closed = append(f.closed, issueID)
	return nil
}

// AC 1 + AC 2: empty session → card; existing card → no duplicate; the
// announcement reaches the Pipeline topic (never log-only).
func TestSweep_EmptySessionOpensCardAndDedups(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "running")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 1 || res.Opened != 1 {
		t.Fatalf("result = %+v, want detected=1 opened=1", res)
	}
	cards := allCards(t, p)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want 1", len(cards))
	}
	c := cards[0]
	if c["dedup"] != "blazing-comet-drift" || c["handle"] != "blazing-comet-drift" {
		t.Errorf("dedup/handle = %v/%v, keyed by handle", c["dedup"], c["handle"])
	}
	if c["status"] != "open" {
		t.Errorf("status = %v", c["status"])
	}

	// Second sweep: same broken agent, same single card.
	res2, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res2.Opened != 0 {
		t.Errorf("second sweep opened %d cards, want 0 (dedup por handle enquanto vazio)", res2.Opened)
	}
	if n := countOpen(t, p); n != 1 {
		t.Errorf("open cards after re-sweep = %d, want 1", n)
	}

	// The alert must reach a human queue, not just the daemon log: exactly
	// one Pipeline-topic outbox row despite the repeat sweep.
	if n := notifyCount(t, p); n != 1 {
		t.Errorf("pipeline outbox rows = %d, want 1 (announced once)", n)
	}
}

// MAQ-284: under the firecracker backend the sweep must not run at all.
// The hook/env premise does not hold for VM-backed panes (P4 withholds
// DATABASE_URL by design; transcripts ride the guest mirror), so a live
// row with an empty session_id is infra, not a lost spawn — and carding
// it breeds the storm (each heal card spawns a healer on the same
// backend, reproducing the condition). Empty Result, no cards, no
// announcements — even with a textbook broken agent past grace.
func TestSweep_FirecrackerBackendDisablesDetection(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "running")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, SandboxBackend: "firecracker"})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 0 || res.Opened != 0 || res.Healed != 0 || res.Gone != 0 {
		t.Fatalf("result = %+v, want empty (sweep must be a no-op under firecracker)", res)
	}
	if n := countOpen(t, p); n != 0 {
		t.Errorf("open cards = %d, want 0", n)
	}
	if n := notifyCount(t, p); n != 0 {
		t.Errorf("pipeline outbox rows = %d, want 0", n)
	}
}

// AC 2: filled session → nothing.
func TestSweep_FilledSessionOpensNothing(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "sess-uuid-1", "running")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 0 || res.Opened != 0 {
		t.Fatalf("result = %+v, want nothing detected", res)
	}
	if n := countOpen(t, p); n != 0 {
		t.Errorf("open cards = %d, want 0", n)
	}
	if n := notifyCount(t, p); n != 0 {
		t.Errorf("pipeline outbox rows = %d, want 0", n)
	}
}

// Grace: a freshly spawned row is inside the hook's startup window — never
// a card; past grace it is.
func TestSweep_GraceWindow(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "t--1003896184686-11499", Role: "user", Runner: "pi",
		Session: "maquinista", Window: "@29", WindowNm: "approvals",
	}
	if _, err := p.Exec(ctx, `
		INSERT INTO agents
			(id, tmux_session, tmux_window, role, status, runner_type,
			 session_id, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ($1, $2, $3, 'user', 'running', $4, NULL, '', $5, NOW(), NOW(), FALSE)
		ON CONFLICT (id) DO NOTHING`,
		a.ID, a.Session, a.Window, a.Runner, a.WindowNm); err != nil {
		t.Fatalf("seed fresh agent: %v", err)
	}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 0 || res.Opened != 0 {
		t.Fatalf("fresh spawn flagged: %+v — the hook has not had its window", res)
	}

	if _, err := p.Exec(ctx,
		`UPDATE agents SET started_at = NOW() - interval '10 minutes' WHERE id = $1`, a.ID); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Opened != 1 {
		t.Fatalf("past-grace row not flagged: %+v", res)
	}
}

// Non-live rows are not the failure class: a dead/stopped row's empty
// session is inert.
func TestSweep_DeadRowsIgnored(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "dead")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 0 {
		t.Fatalf("dead row detected: %+v", res)
	}
}

// Dedup key falls back to the raw id when the row carries no handle
// (pipeline workers never do).
func TestSweep_NoHandle_DedupByAgentID(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "implementor-700dcfd2-e6fa-4638-9b60-cfbfdfe867f6", Role: "implementor",
		Runner: "pi", Session: "maquinista", Window: "@57",
		WindowNm: "implementor-700dcfd2-e6fa-4638-9b60-cfbfdfe867f6",
	}
	seedAgent(t, p, a, "", "running")

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	cards := allCards(t, p)
	if len(cards) != 1 || cards[0]["dedup"] != a.ID {
		t.Fatalf("cards = %+v, want one keyed by agent id", cards)
	}
}

// Heal: session registers after the card opened (late hook, or the
// operator bound manually) → auto-resolve, no human needed, board copy
// closed best-effort.
func TestSweep_HealResolvesCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "running")
	filer := &fakeFiler{}

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(filer.files) != 1 {
		t.Fatalf("board filings = %d, want 1", len(filer.files))
	}
	if !strings.Contains(filer.files[0], "blazing-comet-drift") || !strings.Contains(filer.files[0], "maquinista:@28") {
		t.Errorf("card body missing handle/pane: %q", filer.files[0])
	}

	// The hook finally fires.
	if _, err := p.Exec(ctx, `UPDATE agents SET session_id = 'late-session' WHERE id = $1`, a.ID); err != nil {
		t.Fatalf("heal: %v", err)
	}
	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Healed != 1 {
		t.Fatalf("healed = %d, want 1", res.Healed)
	}
	cards := allCards(t, p)
	if cards[0]["status"] != "resolved" || cards[0]["resolved_by"] != resolvedHealed {
		t.Errorf("card = %+v, want resolved/doctor:healed", cards[0])
	}
	if len(filer.closed) != 1 || filer.closed[0] != "iss-1" {
		t.Errorf("board closures = %v, want [iss-1]", filer.closed)
	}

	// Resolved cards dedup-stop: a re-break of the same agent opens a NEW
	// card (the premise re-arose) — resolve-then-open, never stuck.
	seedAgent(t, p, a, "", "running")
	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce #3: %v", err)
	}
	if n := countOpen(t, p); n != 1 {
		t.Errorf("open cards after re-break = %d, want 1 (fresh card)", n)
	}
}

// Agent-gone: the row leaves the live set → card resolves so it cannot
// linger as stale debt.
func TestSweep_AgentGoneResolvesCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "running")

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if _, err := p.Exec(ctx, `UPDATE agents SET status = 'dead' WHERE id = $1`, a.ID); err != nil {
		t.Fatalf("kill: %v", err)
	}
	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Gone != 1 {
		t.Fatalf("gone = %d, want 1", res.Gone)
	}
	cards := allCards(t, p)
	if cards[0]["status"] != "resolved" || cards[0]["resolved_by"] != resolvedGone {
		t.Errorf("card = %+v, want resolved/doctor:agent-gone", cards[0])
	}
}

// Board filing failure is not an alert failure: the card row stays
// issue-less, the local alert shipped, the retry lands on a later sweep.
func TestSweep_FileFailureRetriesNextSweep(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "running")
	filer := &fakeFiler{FileFails: 1, FailWith: context.DeadlineExceeded}

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce (failing filer): %v", err)
	}
	cards := allCards(t, p)
	if len(cards) != 1 || cards[0]["issue_key"] != "" {
		t.Fatalf("card after failed filing = %+v, want open + issue-less", cards[0])
	}

	// Retry sweep: filing lands, issue fields stamp the row.
	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce (retry): %v", err)
	}
	if filer.attempts != 2 {
		t.Fatalf("board filing attempts = %d, want 2 (fail then retry)", filer.attempts)
	}
	if len(filer.files) != 1 {
		t.Fatalf("landed filings = %d, want 1", len(filer.files))
	}
	cards = allCards(t, p)
	if cards[0]["issue_key"] != "MAQ-91" {
		t.Errorf("issue_key = %v, want MAQ-91", cards[0]["issue_key"])
	}
}

// No filer configured: cards still open and announce (local system of
// record + Pipeline topic), no board copy.
func TestSweep_NoFiler_StillCardsAndAnnounces(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent()
	seedAgent(t, p, a, "", "running")

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if n := countOpen(t, p); n != 1 {
		t.Fatalf("open cards = %d, want 1", n)
	}
	if n := notifyCount(t, p); n != 1 {
		t.Errorf("pipeline outbox rows = %d, want 1", n)
	}
}

// expectedSpawn inference (AC 3).
func TestExpectedSpawn(t *testing.T) {
	mint := UnregisteredAgent{ID: "reviewer-32f232c7-c727-47b6-8653-901d0938a6f0"}
	if got := expectedSpawn(mint); !strings.Contains(got, "internal/pipeline/dispatch.go") {
		t.Errorf("pipeline mint → %q", got)
	}
	healer := UnregisteredAgent{ID: "healer-fdba192d-0038-45b1-9777-dbe80882861c", Role: "healer"}
	if got := expectedSpawn(healer); !strings.Contains(got, "internal/pipeline/dispatch.go") {
		t.Errorf("healer mint → %q — pipeline-minted healers are sanctioned spawns (MAQ-286 shipped the misdiagnosis)", got)
	}
	healerRound := UnregisteredAgent{ID: "healer-2a3d7f42-4b52-4482-8fab-a2c162c2129e-r2", Role: "healer"}
	if got := expectedSpawn(healerRound); !strings.Contains(got, "internal/pipeline/dispatch.go") {
		t.Errorf("healer mint (-rN) → %q", got)
	}
	tier3 := UnregisteredAgent{ID: "t--1003896184686-11499"}
	if got := expectedSpawn(tier3); !strings.Contains(got, "spawn_topic_agent.go") {
		t.Errorf("tier-3 → %q", got)
	}
	user := UnregisteredAgent{ID: "blazing-comet-drift", Role: "user"}
	if got := expectedSpawn(user); !strings.Contains(got, "internal/agent/agent.go") {
		t.Errorf("user agent → %q", got)
	}
	manual := UnregisteredAgent{ID: "random-pane", Role: "hook"}
	if got := expectedSpawn(manual); !strings.Contains(got, "sanctioned spawn paths") {
		t.Errorf("unknown → %q", got)
	}
}
