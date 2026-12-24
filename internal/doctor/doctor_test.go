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
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/heal"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// Route migration through PgContainerWithInit, not a bare PgContainer:
	// the full chain is the long pole, and a postmaster that exits mid-run
	// surfaces as "unexpected EOF" on whichever migration was in flight
	// (observed at 063). The init seam retries once on a replacement
	// container, so an infra hiccup cannot red the doctor suite (MAQ-456).
	return dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		if _, err := db.RunMigrations(pool); err != nil {
			return fmt.Errorf("RunMigrations: %w", err)
		}
		return nil
	})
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

// seedInboxRow inserts one agent_inbox row in the given delivery state —
// the evidence a hookless empty-session row is judged against.
func seedInboxRow(t *testing.T, p *pgxpool.Pool, agentID, status string, attempts int, lastErr string) {
	t.Helper()
	if _, err := p.Exec(context.Background(), `
		INSERT INTO agent_inbox
			(agent_id, from_kind, origin_channel, external_msg_id, content,
			 status, attempts, max_attempts, last_error, processed_at)
		VALUES ($1, 'system', 'task', 'task:test-' || $2, '{"type":"task"}'::jsonb,
			$3, $4, 5,
			NULLIF($5, ''),
			CASE WHEN $3 = 'processed' THEN NOW() ELSE NULL END)
	`, agentID, agentID+"-"+status, status, attempts, lastErr); err != nil {
		t.Fatalf("seed inbox row %s/%s: %v", agentID, status, err)
	}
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

// Grace + runner premise: a freshly spawned row is inside the hook's
// startup window — never a card; past grace a HOOK row is. A hookless row
// (pi) past grace with no delivery evidence is a pane legitimately waiting
// for its prompt (pi creates its transcript on the first prompt) —
// skipped, not carded; carding it was the 07/12 storm class.
func TestSweep_GraceWindow(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	hook := UnregisteredAgent{
		ID: "t--1003896184686-11499", Role: "user", Runner: "claude",
		Session: "maquinista", Window: "@29", WindowNm: "approvals",
	}
	if _, err := p.Exec(ctx, `
		INSERT INTO agents
			(id, tmux_session, tmux_window, role, status, runner_type,
			 session_id, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ($1, $2, $3, 'user', 'running', $4, NULL, '', $5, NOW(), NOW(), FALSE)
		ON CONFLICT (id) DO NOTHING`,
		hook.ID, hook.Session, hook.Window, hook.Runner, hook.WindowNm); err != nil {
		t.Fatalf("seed fresh hook agent: %v", err)
	}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 0 || res.Opened != 0 {
		t.Fatalf("fresh spawn flagged: %+v — the hook has not had its window", res)
	}

	if _, err := p.Exec(ctx,
		`UPDATE agents SET started_at = NOW() - interval '10 minutes' WHERE id = $1`, hook.ID); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Opened != 1 {
		t.Fatalf("past-grace hook row not flagged: %+v", res)
	}
}

// Hookless premise: a live pi row past grace with an empty session and NO
// delivery evidence is healthy-waiting — detected, skipped, never carded.
// A pending row (delivery mid-retry or not yet attempted) is the same:
// the inbox machinery owns the wait.
func TestSweep_HooklessWaitingIsSkipped(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		// Role implementor — the hookless-waiting premise is role-agnostic,
		// and healers are exempt from the sweep entirely (storm guard).
		ID: "implementor-1b52cc4e-1111-4e0f-9037-6a3f05345611", Role: "implementor", Runner: "pi",
		Session: "maquinista", Window: "@91",
		WindowNm: "implementor-1b52cc4e-1111-4e0f-9037-6a3f05345611",
		CWD:      "/home/u/code/maquinista.maq272",
	}
	seedAgent(t, p, a, "", "running")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Detected != 1 || res.Skipped != 1 || res.Opened != 0 {
		t.Fatalf("result = %+v, want detected=1 skipped=1 opened=0", res)
	}
	if n := countOpen(t, p); n != 0 {
		t.Errorf("open cards = %d, want 0 (waiting pane must not card)", n)
	}
	if n := notifyCount(t, p); n != 0 {
		t.Errorf("pipeline outbox rows = %d, want 0", n)
	}

	// A pending row (claimed once, retrying) is still no evidence.
	seedInboxRow(t, p, a.ID, "pending", 1, "")
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Skipped != 1 || res.Opened != 0 {
		t.Fatalf("result = %+v, want pending row still skipped", res)
	}
}

// Hookless + dead inbox row: the prompt never arrived — the honest card.
// Body, board title and Pipeline announce all name the delivery stall;
// the card resolves healed when the prompt finally delivers.
func TestSweep_HooklessDeadInboxCardsUndeliveredPrompt(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		// Role is reviewer, NOT healer: healers are never carded (the storm
		// guard below); the id stays healer-shaped to keep asserting the
		// sanctioned-chain spawn path (MAQ-286).
		ID: "healer-d93a51d2-5c09-476e-ae1c-a7ed7bad396d", Role: "reviewer", Runner: "pi",
		Session: "maquinista", Window: "@207",
		WindowNm: "healer-d93a51d2-5c09-476e-ae1c-a7ed7bad396d",
		CWD:      "/home/u/code/maquinista.maq272",
	}
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "dead", 5, "lease expired before send-keys")
	filer := &fakeFiler{}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Opened != 1 {
		t.Fatalf("opened = %d, want 1", res.Opened)
	}
	if len(filer.files) != 1 {
		t.Fatalf("board filings = %d, want 1", len(filer.files))
	}
	if !strings.Contains(filer.files[0], "undelivered prompt") {
		t.Errorf("board title = %q, want delivery-stall headline", filer.files[0])
	}
	if !strings.Contains(filer.files[0], "delivery attempts exhausted") || !strings.Contains(filer.files[0], "lease expired") {
		t.Errorf("board body missing diagnosis/evidence: %q", filer.files[0])
	}
	if !strings.Contains(filer.files[0], "spawned outside") && !strings.Contains(filer.files[0], "SpawnFresh") {
		t.Errorf("expected spawn path must name the sanctioned chain for healer ids: %q", filer.files[0])
	}
	if n := notifyCount(t, p); n != 1 {
		t.Fatalf("pipeline outbox rows = %d, want 1", n)
	}

	// The delivery recovers (daemon restart), prompt re-runs, session
	// registers — the card auto-resolves healed.
	if _, err := p.Exec(ctx, `UPDATE agents SET session_id = 'pi-session-1' WHERE id = $1`, a.ID); err != nil {
		t.Fatalf("heal: %v", err)
	}
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Healed != 1 {
		t.Fatalf("healed = %d, want 1", res.Healed)
	}
	if len(filer.closed) != 1 {
		t.Errorf("board closures = %v, want the card closed", filer.closed)
	}
}

// Hookless + processed inbox row (prompt delivered, no transcript ever):
// the runner took the keys and produced nothing — carded as runner-start
// failure, not env injection.
func TestSweep_HooklessProcessedInboxCardsNoSession(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		// Role reviewer — see the note in TestSweep_HooklessDeadInboxCardsUndeliveredPrompt.
		ID: "healer-5f69c9f4-ddec-436f-8c0d-b46fd0258553", Role: "reviewer", Runner: "pi",
		Session: "maquinista", Window: "@92",
		WindowNm: "healer-5f69c9f4-ddec-436f-8c0d-b46fd0258553",
	}
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "processed", 1, "")
	filer := &fakeFiler{}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Opened != 1 {
		t.Fatalf("opened = %d, want 1", res.Opened)
	}
	if !strings.Contains(filer.files[0], "never started a session") {
		t.Errorf("board title = %q, want runner-start headline", filer.files[0])
	}
	if !strings.Contains(filer.files[0], "delivered") {
		t.Errorf("board body missing delivered-prompt evidence: %q", filer.files[0])
	}
}

// Hook premise wins over inbox evidence: a claude row's hook fires at
// startup regardless of prompts, so a dead inbox row cannot excuse an
// empty session — still the env-injection card.
func TestSweep_HookRunnerPremiseWinsOverInboxEvidence(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent() // runner claude
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "dead", 5, "stalled")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Opened != 1 || res.Skipped != 0 {
		t.Fatalf("result = %+v, want one env-class card", res)
	}
	cards := allCards(t, p)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want 1", len(cards))
	}
	var detail string
	if err := p.QueryRow(ctx, `SELECT detail FROM operator_cards WHERE kind = $1`, Kind).Scan(&detail); err != nil {
		t.Fatalf("read detail: %v", err)
	}
	if !strings.Contains(detail, "runner hook") || !strings.Contains(detail, "AGENT_ID/DATABASE_URL") {
		t.Errorf("card body = %q, want the env-injection diagnosis", detail)
	}
}

// Healers are never flagged, even with the strongest carding evidence
// there is (a dead inbox row — for any other role this is the
// prompt-undelivered card): the healer is the doctor's own remedy path,
// and flagging one mints another — the storm loop. The tier-1 attempt
// budget bounds fixes per finding, but each stalled healer row is a NEW
// dedup key, so without the role exemption a chain of stalled healers
// would still mint one card after another. A stuck healer is the
// watchdog's + attempt-cap's problem (the reaper re-dispatched this very
// task five times on 07/12), not a new card.
func TestSweep_HealerRowsNeverFlagged(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "healer-7171fe9b-5c21-45c6-8293-22889eb10122-r6", Role: "healer",
		Runner: "pi", Session: "maquinista", Window: "@203",
		WindowNm: "healer-7171fe9b-5c21-45c6-8293-22889eb10122-r6",
	}
	seedAgent(t, p, a, "", "running") // empty session, 10 min old, no outbox
	seedInboxRow(t, p, a.ID, "dead", 5, "lease expired before send-keys")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Opened != 0 || res.Skipped != 1 {
		t.Fatalf("healer row flagged: %+v — the doctor must not feed on its own remedy", res)
	}
	if n := countOpen(t, p); n != 0 {
		t.Errorf("open cards = %d, want 0", n)
	}
}

// Outbox vitality: the card's premise is "zero outbox rows, zero errors
// anywhere" — a live session-less row that HAS produced outbox rows is
// not silent, its monitor pairing is lagging, its voice is not. Carding a
// talking agent prescribes a re-spawn that kills a working pane, so a
// row with delivery evidence AND output skips too; the gate reopens once
// the row truly goes silent.
func TestSweep_OutboxVitalitySuppressesCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "reviewer-02594cf5-82cd-44b4-8b7e-74ed7a5afc16-r85", Role: "reviewer", Runner: "pi",
		Session: "maquinista", Window: "@203",
		WindowNm: "reviewer-02594cf5-82cd-44b4-8b7e-74ed7a5afc16-r85",
	}
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "processed", 1, "") // alone: the runner-start card
	if _, err := p.Exec(ctx,
		`INSERT INTO agent_outbox (agent_id, content) VALUES ($1, '{"type":"message","text":"working"}'::jsonb)`, a.ID); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Opened != 0 || res.Skipped != 1 {
		t.Fatalf("talking row flagged: %+v — outbox output contradicts the silent-black-hole premise", res)
	}
	if n := countOpen(t, p); n != 0 {
		t.Errorf("open cards = %d, want 0", n)
	}

	// The row goes silent: the very same evidence now cards — the guard
	// gates on vitality, not on the evidence existing.
	if _, err := p.Exec(ctx, `DELETE FROM agent_outbox WHERE agent_id = $1`, a.ID); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Opened != 1 {
		t.Fatalf("silent row not flagged: %+v", res)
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
// (pipeline workers never do). Hookless runner with dead-inbox evidence:
// the cardable hookless path also dedups by agent id.
func TestSweep_NoHandle_DedupByAgentID(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "implementor-700dcfd2-e6fa-4638-9b60-cfbfdfe867f6", Role: "implementor",
		Runner: "pi", Session: "maquinista", Window: "@57",
		WindowNm: "implementor-700dcfd2-e6fa-4638-9b60-cfbfdfe867f6",
	}
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "dead", 5, "stalled sidecar")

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

// MAQ-477: the janitor is kind-agnostic. A first_token_stall card (filed by
// the sidecar give-up path, never touched by the session sweep's kind filter)
// whose agent is dead must auto-resolve. This test fails on origin/main:
// there, resolveHealed binds WHERE oc.kind = doctor_unregistered_session.
func TestSweep_DeadAgentResolvesAnyAgentBoundCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const agentID = "implementor-maq477-dead"
	seedAgent(t, p, UnregisteredAgent{
		ID: agentID, Role: "implementor", Runner: "pi",
		Session: "maquinista", Window: "@477", WindowNm: agentID,
	}, "old-session", "dead")
	if _, err := p.Exec(ctx, `
		INSERT INTO operator_cards (kind, dedup_key, agent_id, detail)
		VALUES ($1, $2, $3, 'never streamed')
	`, pipeline.StallCardKind, agentID, agentID); err != nil {
		t.Fatalf("seed stall card: %v", err)
	}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Gone != 1 {
		t.Fatalf("gone = %d, want 1 (agent-bound janitor)", res.Gone)
	}
	var status, resolvedBy string
	if err := p.QueryRow(ctx, `
		SELECT status, resolved_by FROM operator_cards
		WHERE kind = $1 AND dedup_key = $2`,
		pipeline.StallCardKind, agentID).Scan(&status, &resolvedBy); err != nil {
		t.Fatalf("read stall card: %v", err)
	}
	if status != "resolved" || resolvedBy != resolvedGone {
		t.Fatalf("stall card = %s/%s, want resolved/%s", status, resolvedBy, resolvedGone)
	}
}

// MAQ-477 negative: a live agent still owns its card — the janitor must not
// resolve a card whose subject is in the canonical live set.
func TestSweep_LiveAgentKeepsAgentBoundCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const agentID = "implementor-maq477-live"
	seedAgent(t, p, UnregisteredAgent{
		ID: agentID, Role: "implementor", Runner: "pi",
		Session: "maquinista", Window: "@478", WindowNm: agentID,
	}, "live-session", "running")
	if _, err := p.Exec(ctx, `
		INSERT INTO operator_cards (kind, dedup_key, agent_id, detail)
		VALUES ($1, $2, $3, 'still working')
	`, pipeline.StallCardKind, agentID, agentID); err != nil {
		t.Fatalf("seed stall card: %v", err)
	}

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Gone != 0 {
		t.Fatalf("gone = %d, want 0 (live agent owns its card)", res.Gone)
	}
	var status string
	if err := p.QueryRow(ctx, `
		SELECT status FROM operator_cards WHERE kind = $1 AND dedup_key = $2`,
		pipeline.StallCardKind, agentID).Scan(&status); err != nil {
		t.Fatalf("read stall card: %v", err)
	}
	if status != "open" {
		t.Fatalf("live-agent card status = %q, want open", status)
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

// expectedSpawn inference (AC 3) — healers included (the heal queue
// spawns them through the sanctioned chain; omitting the role made the
// 07/12 cards accuse sanctioned spawns of being unsanctioned).
func TestExpectedSpawn(t *testing.T) {
	mint := UnregisteredAgent{ID: "reviewer-32f232c7-c727-47b6-8653-901d0938a6f0"}
	if got := expectedSpawn(mint); !strings.Contains(got, "agentspawn.SpawnFresh") {
		t.Errorf("pipeline mint → %q", got)
	}
	healer := UnregisteredAgent{ID: "healer-fdba192d-0038-45b1-9777-dbe80882861c", Role: "healer"}
	if got := expectedSpawn(healer); !strings.Contains(got, "agentspawn.SpawnFresh") {
		t.Errorf("healer mint → %q — pipeline-minted healers are sanctioned spawns (MAQ-286 shipped the misdiagnosis)", got)
	}
	healerRound := UnregisteredAgent{ID: "healer-2a3d7f42-4b52-4482-8fab-a2c162c2129e-r2", Role: "healer"}
	if got := expectedSpawn(healerRound); !strings.Contains(got, "agentspawn.SpawnFresh") {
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

// The classify split itself: hook runners and unknown names take the env
// premise; hookless runners need delivery evidence, else skip.
func TestClassify(t *testing.T) {
	hook := UnregisteredAgent{ID: "x", Runner: "claude"}
	if got := classify(hook, inboxEvidence{}); got != classEnvFailure {
		t.Errorf("hook runner with no evidence → %v, want classEnvFailure", got)
	}
	unknown := UnregisteredAgent{ID: "x", Runner: "no-such-runner"}
	if got := classify(unknown, inboxEvidence{}); got != classEnvFailure {
		t.Errorf("unknown runner → %v, want classEnvFailure (spawn fallback is claude)", got)
	}
	hookless := UnregisteredAgent{ID: "x", Runner: "pi"}
	if got := classify(hookless, inboxEvidence{}); got != classSkip {
		t.Errorf("hookless, no evidence → %v, want classSkip", got)
	}
	if got := classify(hookless, inboxEvidence{DeadRows: 1, DeadAttempts: 5, LastError: "boom"}); got != classPromptUndelivered {
		t.Errorf("hookless, dead row → %v, want classPromptUndelivered", got)
	}
	if got := classify(hookless, inboxEvidence{ProcessedRows: 2}); got != classPromptedNoSession {
		t.Errorf("hookless, processed row → %v, want classPromptedNoSession", got)
	}
	if got := classify(hookless, inboxEvidence{DeadRows: 1, ProcessedRows: 3}); got != classPromptUndelivered {
		t.Errorf("hookless, dead beats processed → %v, want classPromptUndelivered", got)
	}
	// Storm guard 1 (MAQ-269): healer-role rows are never carded, whatever
	// the evidence — flagging the remedy mints another remedy.
	healer := UnregisteredAgent{ID: "healer-x", Role: "healer", Runner: "pi"}
	if got := classify(healer, inboxEvidence{DeadRows: 5, DeadAttempts: 5}); got != classSkip {
		t.Errorf("healer with dead evidence → %v, want classSkip (never flag the remedy)", got)
	}
	// Storm guard 2 (MAQ-269): outbox vitality contradicts the silent-
	// black-hole premise — a talking row is not cardable, whatever family.
	if got := classify(hookless, inboxEvidence{ProcessedRows: 2, OutboxRows: 7}); got != classSkip {
		t.Errorf("hookless with outbox output → %v, want classSkip (not silent)", got)
	}
	if got := classify(hook, inboxEvidence{OutboxRows: 3}); got != classSkip {
		t.Errorf("hooked with outbox output → %v, want classSkip (a working pane must not be re-spawned)", got)
	}
}

// ---- tier-1: the deterministic heal seam (MAQ-273) --------------------------

// stubHealFix is a registry fix that reports applied but clears nothing —
// the persistent-finding arm of the tier-1 tests.
type stubHealFix struct{ applications int }

func (f *stubHealFix) ID() string { return "stub_never_clears" }

func (f *stubHealFix) Apply(ctx context.Context, fd heal.Finding) (heal.Outcome, error) {
	f.applications++
	return heal.Outcome{Detail: "stub: applied, cleared nothing"}, nil
}

// AC 1: a known transient finding (the storm class — dead prompt rows)
// self-heals with ZERO cards filed: tier-1 requeues in place, logs the
// outcome, and the episode closes cleanly when the row heals.
func TestSweep_Tier1RequeueSelfHealsWithoutCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "implementor-a1111111-1111-4111-8111-111111111111", Role: "implementor", Runner: "pi",
		Session: "maquinista", Window: "@301", WindowNm: "implementor-a1111111-1111-4111-8111-111111111111",
	}
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "dead", 5, "lease expired before send-keys")
	filer := &fakeFiler{}
	cfg := Config{Grace: DefaultGrace, Filer: filer, Registry: heal.DefaultRegistry(p)}

	res, err := SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.AutoHealed != 1 {
		t.Fatalf("auto-healed = %d, want 1", res.AutoHealed)
	}
	if res.Opened != 0 || countOpen(t, p) != 0 {
		t.Fatalf("tier-1 must file no card (opened=%d, open rows=%d)", res.Opened, countOpen(t, p))
	}
	if len(filer.files) != 0 {
		t.Fatalf("board filings = %d, want 0", len(filer.files))
	}
	if n := notifyCount(t, p); n != 0 {
		t.Fatalf("pipeline notifies = %d, want 0 (a successful self-heal is log evidence, not an alert)", n)
	}
	var status string
	var attempts int
	if err := p.QueryRow(ctx, `SELECT status, attempts FROM agent_inbox WHERE agent_id = $1`, a.ID).
		Scan(&status, &attempts); err != nil {
		t.Fatalf("read inbox: %v", err)
	}
	if status != "pending" || attempts != 0 {
		t.Fatalf("dead row must be requeued (status=%s attempts=%d)", status, attempts)
	}
	if n, _, err := heal.AttemptsFor(ctx, p, heal.FindingPromptUndelivered, a.dedupKey()); err != nil || n != 1 {
		t.Fatalf("episode attempts = %d err=%v, want 1", n, err)
	}

	// Next sweep: the row sits pending (healthy-waiting, skip class) but is
	// still detected — the episode must SURVIVE the skip sweep (a persistent
	// stall dead-letters again within the minute; erasing the count there
	// would loop tier-1 forever without escalating).
	res, err = SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.Skipped != 1 {
		t.Fatalf("pending row must be skipped as healthy-waiting, skipped=%d", res.Skipped)
	}
	if n, _, _ := heal.AttemptsFor(ctx, p, heal.FindingPromptUndelivered, a.dedupKey()); n != 1 {
		t.Fatalf("episode must survive a skip sweep, attempts = %d", n)
	}

	// Delivery succeeds, the runner starts, the monitor binds the session —
	// the episode ends with zero cards ever filed and the counter reset.
	if _, err := p.Exec(ctx, `UPDATE agent_inbox SET status='processed', processed_at=NOW() WHERE agent_id=$1`, a.ID); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if _, err := p.Exec(ctx, `UPDATE agents SET session_id='pi-session-1' WHERE id=$1`, a.ID); err != nil {
		t.Fatalf("heal: %v", err)
	}
	res, err = SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce #3: %v", err)
	}
	if res.Detected != 0 || res.Opened != 0 || countOpen(t, p) != 0 {
		t.Fatalf("healed row must stay cardless (detected=%d opened=%d open=%d)", res.Detected, res.Opened, countOpen(t, p))
	}
	if n, _, _ := heal.AttemptsFor(ctx, p, heal.FindingPromptUndelivered, a.dedupKey()); n != 0 {
		t.Fatalf("finished episode must reset the counter, attempts = %d", n)
	}
}

// AC 2: a persistently recurring finding produces exactly ONE heal card,
// after the tier-1 budget, with the attempt history embedded in the card
// metadata (and the board body) — and stops burning fix attempts once
// escalated.
func TestSweep_Tier1RecurringFindingEscalatesToOneCardWithHistory(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := UnregisteredAgent{
		ID: "implementor-b2222222-2222-4222-8222-222222222222", Role: "implementor", Runner: "pi",
		Session: "maquinista", Window: "@302", WindowNm: "implementor-b2222222-2222-4222-8222-222222222222",
	}
	seedAgent(t, p, a, "", "running")
	seedInboxRow(t, p, a.ID, "dead", 5, "daemon-wide delivery stall")
	filer := &fakeFiler{}
	fix := &stubHealFix{}
	reg := heal.NewRegistry()
	reg.Register(heal.FindingPromptUndelivered, fix)
	cfg := Config{Grace: DefaultGrace, Filer: filer, Registry: reg, MaxAutoHeals: 2}

	for sweep := 1; sweep <= 2; sweep++ {
		res, err := SweepOnce(ctx, p, cfg)
		if err != nil {
			t.Fatalf("SweepOnce #%d: %v", sweep, err)
		}
		if res.Opened != 0 || res.AutoHealed != 1 {
			t.Fatalf("sweep %d: opened=%d auto-healed=%d, want 0/1 (within budget)", sweep, res.Opened, res.AutoHealed)
		}
	}
	if fix.applications != 2 {
		t.Fatalf("fix applications = %d, want 2", fix.applications)
	}

	// Third sweep: budget spent, finding still detected — exactly one card.
	res, err := SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce #3: %v", err)
	}
	if res.Opened != 1 || countOpen(t, p) != 1 {
		t.Fatalf("escalation must file exactly one card (opened=%d open=%d)", res.Opened, countOpen(t, p))
	}
	if len(filer.files) != 1 {
		t.Fatalf("board filings = %d, want 1", len(filer.files))
	}
	if n := notifyCount(t, p); n != 1 {
		t.Fatalf("pipeline notifies = %d, want 1", n)
	}

	// The card embeds the attempt history in metadata AND in the filed body.
	var stored map[string]autoHealMeta
	var metaRaw []byte
	if err := p.QueryRow(ctx, `SELECT metadata FROM operator_cards WHERE kind=$1 AND dedup_key=$2 AND status='open'`,
		Kind, a.dedupKey()).Scan(&metaRaw); err != nil {
		t.Fatalf("read card metadata: %v", err)
	}
	if err := json.Unmarshal(metaRaw, &stored); err != nil {
		t.Fatalf("metadata must be the {auto_heal: ...} envelope: %v (%s)", err, metaRaw)
	}
	ah, ok := stored["auto_heal"]
	if !ok {
		t.Fatalf("metadata missing auto_heal key: %s", metaRaw)
	}
	if ah.Kind != heal.FindingPromptUndelivered || ah.Fix != "stub_never_clears" || ah.Attempts != 2 || len(ah.History) != 2 {
		t.Fatalf("auto_heal metadata = %+v", ah)
	}
	for _, section := range []string{filer.files[0], "Tier-1 auto-heal (MAQ-273)", "stub: applied, cleared nothing"} {
		if !strings.Contains(filer.files[0], section) {
			t.Errorf("board body must carry the tier-1 history, missing %q in: %.200s", section, filer.files[0])
		}
	}

	// Once escalated, the doctor stops applying fixes and the dedup holds:
	// further sweeps neither re-fix nor re-card.
	before := fix.applications
	res, err = SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce #4: %v", err)
	}
	if res.AutoHealed != 0 || fix.applications != before {
		t.Fatalf("post-escalation sweeps must not re-apply the fix (applications=%d)", fix.applications)
	}
	if res.Opened != 0 || countOpen(t, p) != 1 {
		t.Fatalf("post-escalation sweeps must not re-card (opened=%d open=%d)", res.Opened, countOpen(t, p))
	}
}

// An unknown finding (no registry entry for its kind) skips tier-1 and
// cards immediately with empty metadata — the seam never blocks tier-2.
func TestSweep_Tier1UnknownFindingCardsImmediately(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	a := p0Agent() // hook runner (claude) — env_failure has no registry fix
	seedAgent(t, p, a, "", "running")
	filer := &fakeFiler{}
	cfg := Config{Grace: DefaultGrace, Filer: filer, Registry: heal.DefaultRegistry(p)}

	res, err := SweepOnce(ctx, p, cfg)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.Opened != 1 || res.AutoHealed != 0 {
		t.Fatalf("unknown finding must card immediately (opened=%d auto-healed=%d)", res.Opened, res.AutoHealed)
	}
	var metaRaw []byte
	if err := p.QueryRow(ctx, `SELECT metadata FROM operator_cards WHERE kind=$1 AND dedup_key=$2 AND status='open'`,
		Kind, a.dedupKey()).Scan(&metaRaw); err != nil {
		t.Fatalf("read card metadata: %v", err)
	}
	if string(metaRaw) != "{}" {
		t.Fatalf("card that never saw tier-1 must store empty metadata, got %s", metaRaw)
	}
	if strings.Contains(filer.files[0], "Tier-1 auto-heal") {
		t.Fatalf("card without tier-1 history must not render the section: %.200s", filer.files[0])
	}
}
