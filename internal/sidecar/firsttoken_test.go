// MAQ-324 tests: the first-token stall watch at the drive path.
//
// AC 1 lives here: a hung-before-first-token leg is repaired IN PLACE (ESC
// cancel + same-prompt re-drive into the same pane) — no new agent id, no
// round, nothing the state machine can see. AC 3 lives here too: a give-up
// files one deduped operator card + task_context stall observations, and the
// card resolves on recovery.

package sidecar

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// stallDriver is the fake PtyDriver: records drives and interrupts. When
// growOnRedrive is set, every drive simulates the model responding (the
// transcript watermark advances right after the re-drive lands — the same
// channel the real monitor writes). The watch only ever performs REPAIR
// drives: the initial drive is the caller's premise in these tests.
type stallDriver struct {
	mu            sync.Mutex
	pool          *pgxpool.Pool
	agentID       string
	drives        []string
	interrupts    int
	growOnRedrive bool
}

func (d *stallDriver) Drive(_ context.Context, text string) error {
	d.mu.Lock()
	d.drives = append(d.drives, text)
	pool, agent, grow := d.pool, d.agentID, d.growOnRedrive
	d.mu.Unlock()
	if grow {
		_, _ = pool.Exec(context.Background(),
			`UPDATE agents SET last_transcript_at = NOW() WHERE id = $1`, agent)
	}
	return nil
}

func (d *stallDriver) Interrupt(_ context.Context) error {
	d.mu.Lock()
	d.interrupts++
	d.mu.Unlock()
	return nil
}

func (d *stallDriver) counts() (drives, interrupts int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.drives), d.interrupts
}

// setupWatch seeds the DB (migrations, one task + one task-scoped pi agent)
// and returns the pool. The agent is 'impl-tw' on task 'tw'.
func setupWatch(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, worktree_path, metadata)
		VALUES ('tw', 'task tw', 'claimed', '/tmp/wt', '{"ticket_issue_id":"uuid-tw"}'::jsonb)
	`); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, cwd,
		                    window_name, started_at, last_seen, stop_requested)
		VALUES ('impl-tw', 'sess', '@9', 'implementor', 'tw', 'running', 'pi', '/tmp/wt',
		        'impl-tw', NOW(), NOW(), FALSE)
	`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	return pool
}

// watchConfig is the fast test watch: 150ms windows, two in-place retries.
func watchConfig(agentID string) Config {
	cfg := DefaultConfig(agentID)
	cfg.FirstTokenTimeout = 150 * time.Millisecond
	cfg.FirstTokenRetries = 2
	return cfg
}

func countRows(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", sql, err)
	}
	return n
}

// TestFirstTokenWatch_HealthyDriveNeverRetires: the watermark advancing
// within the bound (the model responded) means zero retries, zero stall
// rows — the watch is invisible on the happy path.
func TestFirstTokenWatch_HealthyDriveNeverRetires(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`UPDATE agents SET last_transcript_at = NOW() WHERE id = 'impl-tw'`); err != nil {
		t.Fatal(err)
	}
	d := &stallDriver{pool: pool, agentID: "impl-tw"}
	s := New(pool, watchConfig("impl-tw"), d, noopTailer{})

	s.watchFirstToken(ctx, "prompt", watermark{}) // baseline: never streamed

	if drives, interrupts := d.counts(); drives != 0 || interrupts != 0 {
		t.Fatalf("drives = %d interrupts = %d, want 0/0 (healthy leg untouched)", drives, interrupts)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM task_context WHERE cause = 'first_token_stall'`); n != 0 {
		t.Fatalf("stall rows = %d, want 0", n)
	}
}

// TestFirstTokenWatch_StallRepairsInPlace: first window stalls, the ESC
// cancel + re-drive lands, the second window sees growth — exactly one
// in-place repair, one retry observation, no card, no escalation.
func TestFirstTokenWatch_StallRepairsInPlace(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	d := &stallDriver{pool: pool, agentID: "impl-tw", growOnRedrive: true}
	s := New(pool, watchConfig("impl-tw"), d, noopTailer{})

	s.watchFirstToken(ctx, "the prompt", watermark{})

	drives, interrupts := d.counts()
	if drives != 1 || interrupts != 1 {
		t.Fatalf("drives = %d interrupts = %d, want 1/1 (one in-place repair)", drives, interrupts)
	}
	if len(d.drives) > 0 && d.drives[0] != "the prompt" {
		t.Fatalf("re-drive text = %q, want the SAME prompt", d.drives[0])
	}
	// The ledger carries exactly the retry observation — and nothing else:
	// no give-up events (card, note) on a recovered stall.
	if n := countRows(t, pool, `SELECT COUNT(*) FROM task_context WHERE cause = 'first_token_stall'`); n != 1 {
		t.Fatalf("stall rows = %d, want 1", n)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM operator_cards WHERE kind = 'first_token_stall'`); n != 0 {
		t.Fatalf("cards = %d, want 0 (recovered before give-up)", n)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM agent_outbox WHERE agent_id = 'pipeline' AND content->>'text' LIKE '%first token%'`); n != 0 {
		t.Fatalf("escalation notes = %d, want 0", n)
	}
}

// TestFirstTokenWatch_GiveUpIsLoudAndDeduped: every window stalls — two
// in-place repairs then give-up; three stall observations, ONE operator card
// (the open-dedup holds across repeated give-ups), one Pipeline escalation.
func TestFirstTokenWatch_GiveUpIsLoudAndDeduped(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	d := &stallDriver{pool: pool, agentID: "impl-tw"}
	s := New(pool, watchConfig("impl-tw"), d, noopTailer{})

	s.watchFirstToken(ctx, "the prompt", watermark{})
	drives, interrupts := d.counts()
	if drives != 2 || interrupts != 2 {
		t.Fatalf("drives = %d interrupts = %d, want 2/2 (two repairs then give-up)", drives, interrupts)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM task_context WHERE cause = 'first_token_stall'`); n != 3 {
		t.Fatalf("stall rows = %d, want 3 (one per window)", n)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM operator_cards WHERE kind = 'first_token_stall' AND agent_id = 'impl-tw' AND status = 'open'`); n != 1 {
		t.Fatalf("open cards = %d, want 1", n)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM agent_outbox WHERE agent_id = 'pipeline' AND content->>'text' LIKE '%hung before its first token%'`); n != 1 {
		t.Fatalf("escalation notes = %d, want 1", n)
	}

	// A second give-up for the same agent: the card dedup holds.
	s.watchFirstToken(ctx, "the prompt", watermark{})
	if n := countRows(t, pool, `SELECT COUNT(*) FROM operator_cards WHERE kind = 'first_token_stall' AND agent_id = 'impl-tw' AND status = 'open'`); n != 1 {
		t.Fatalf("open cards after second give-up = %d, want 1 (deduped)", n)
	}
}

// TestFirstTokenWatch_RecoveryResolvesCard: after a give-up the endpoint
// unblocks — the next healthy watch resolves the open card (the premise
// stopped holding), mirroring the doctor's self-resolution contract.
func TestFirstTokenWatch_RecoveryResolvesCard(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	d := &stallDriver{pool: pool, agentID: "impl-tw"}
	s := New(pool, watchConfig("impl-tw"), d, noopTailer{})

	s.watchFirstToken(ctx, "the prompt", watermark{}) // give-up → card
	// The endpoint unblocks; the watermark advances.
	if _, err := pool.Exec(ctx,
		`UPDATE agents SET last_transcript_at = NOW() WHERE id = 'impl-tw'`); err != nil {
		t.Fatal(err)
	}
	s.watchFirstToken(ctx, "the prompt", watermark{})

	var status string
	if err := pool.QueryRow(ctx, `
		SELECT status FROM operator_cards WHERE kind = 'first_token_stall' AND agent_id = 'impl-tw'
	`).Scan(&status); err != nil {
		t.Fatalf("card row: %v", err)
	}
	if status != "resolved" {
		t.Fatalf("card status = %q, want resolved (leg recovered)", status)
	}
}

// TestFirstTokenWatch_UserPaneNotWatched: task-less agents (human chats)
// keep today's behavior — no watch, no retries, no stall rows.
func TestFirstTokenWatch_UserPaneNotWatched(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, status, runner_type, window_name, started_at, last_seen, stop_requested)
		VALUES ('user-1', 'sess', '@10', 'user', 'running', 'pi', 'user-1', NOW(), NOW(), FALSE)
	`); err != nil {
		t.Fatal(err)
	}
	d := &stallDriver{pool: pool, agentID: "user-1"}
	s := New(pool, watchConfig("user-1"), d, noopTailer{})

	s.watchFirstToken(ctx, "hey", watermark{})
	if drives, _ := d.counts(); drives != 0 {
		t.Fatalf("drives = %d, want 0 (human pane untouched)", drives)
	}
	if n := countRows(t, pool, `SELECT COUNT(*) FROM task_context WHERE cause = 'first_token_stall'`); n != 0 {
		t.Fatalf("stall rows = %d, want 0", n)
	}
}

// TestFirstTokenWatch_NoInterrupterObservesOnly: a driver without the
// Interrupter capability cannot cancel the hung request, so a re-drive would
// only queue behind it — the watch reports the stall once (give-up on the
// FIRST window) and never pretends to retry.
func TestFirstTokenWatch_NoInterrupterObservesOnly(t *testing.T) {
	pool := setupWatch(t)
	ctx := context.Background()
	d := &stallDriver{pool: pool, agentID: "impl-tw"}
	s := New(pool, watchConfig("impl-tw"), PtyDriverFunc(func(ctx context.Context, text string) error {
		return d.Drive(ctx, text)
	}), noopTailer{})

	s.watchFirstToken(ctx, "the prompt", watermark{})
	if drives, interrupts := d.counts(); drives != 0 || interrupts != 0 {
		t.Fatalf("drives = %d interrupts = %d, want 0/0 (no fake retry)", drives, interrupts)
	}
	var content string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context WHERE cause = 'first_token_stall'
	`).Scan(&content); err != nil {
		t.Fatalf("stall row: %v", err)
	}
	if !strings.Contains(content, "cannot interrupt") {
		t.Fatalf("stall row = %q, want the observe-only reason", content)
	}
}

// TestFirstTokenPollInterval: clamped poll cadence — never faster than 50ms
// (query storm) nor slower than 3s (the monitor's throttled watermark can't
// use a lazier check inside a 120s window).
func TestFirstTokenPollInterval(t *testing.T) {
	cases := []struct{ timeout, want time.Duration }{
		{150 * time.Millisecond, 50 * time.Millisecond},
		{time.Second, 250 * time.Millisecond},
		{2 * time.Minute, 3 * time.Second},
		{time.Hour, 3 * time.Second},
	}
	for _, c := range cases {
		if got := firstTokenPollInterval(c.timeout); got != c.want {
			t.Fatalf("poll(%s) = %s, want %s", c.timeout, got, c.want)
		}
	}
}

// TestFirstTokenWatchFromEnv covers the knob parsing (defaults, valid,
// malformed → default).
func TestFirstTokenWatchFromEnv(t *testing.T) {
	t.Setenv("MAQUINISTA_FIRST_TOKEN_TIMEOUT", "90s")
	t.Setenv("MAQUINISTA_FIRST_TOKEN_RETRIES", "1")
	timeout, retries := FirstTokenWatchFromEnv()
	if timeout != 90*time.Second || retries != 1 {
		t.Fatalf("env watch = (%s, %d), want (90s, 1)", timeout, retries)
	}
	t.Setenv("MAQUINISTA_FIRST_TOKEN_TIMEOUT", "bogus")
	t.Setenv("MAQUINISTA_FIRST_TOKEN_RETRIES", "-4")
	timeout, retries = FirstTokenWatchFromEnv()
	if timeout != DefaultFirstTokenTimeout || retries != DefaultFirstTokenRetries {
		t.Fatalf("malformed env watch = (%s, %d), want defaults", timeout, retries)
	}
}
