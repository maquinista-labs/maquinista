package pipeline

// ADR-0023 M0 admission tests: counters with the flag off, capacity from the
// live-leg source, burst/repeat/idle-fill policy, durable audit rows, and the
// starvation alarm's exactly-once episode.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type fakeLegLister struct {
	legs []string
	err  error
}

func (f fakeLegLister) LiveLegs() ([]string, error) { return f.legs, f.err }

func promoteCfg() TicketsConfig {
	return TicketsConfig{
		TeamID: "team-maq",
		Promote: PromoteConfig{
			Enabled:      true,
			Interval:     60 * time.Second,
			BurstCap:     3,
			RepeatWindow: 24 * time.Hour,
			IdleFill:     30 * time.Minute,
			Alarm:        2 * time.Hour,
			MaxLive:      8,
		},
		LiveLegs: fakeLegLister{legs: []string{"vm-a", "vm-b"}},
	}
}

func backlogIssue(n, priority int, desc string) Issue {
	iss := seedIssue(n)
	iss.Priority = priority
	iss.Description = desc
	iss.CreatedAt = time.Now().Add(-time.Duration(n) * time.Minute)
	return iss
}

// validBacklogDescription builds a spec that clears the engine readiness gate:
// all three sections plus the ~500-character floor.
func validBacklogDescription(detail string) string {
	body := strings.Repeat("Concrete implementation detail for the plan. ", 16)
	return "## Problem\n" + detail + "\n\n" + body + "\n## Acceptance criteria\n- the change works\n## Out of scope\n- unrelated work\n"
}

func promotionHeartbeat(t *testing.T, pool *pgxpool.Pool) (candidates, promoted, free int, hold string) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT promote_candidates, promote_promoted, promote_free_slots, promote_hold_reason
		FROM bridge_heartbeat WHERE id = 1`).Scan(&candidates, &promoted, &free, &hold)
	if err != nil {
		t.Fatalf("promotion heartbeat: %v", err)
	}
	return
}

func countPromotions(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM promotions`).Scan(&n); err != nil {
		t.Fatalf("count promotions: %v", err)
	}
	return n
}

// TestPromoteBacklog_FlagOffObservesOnly is the M0 contract: with the flag
// off, the pass reports candidates/free slots but writes neither the board nor
// the promotions table.
func TestPromoteBacklog_FlagOffObservesOnly(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	cfg := promoteCfg()
	cfg.Promote.Enabled = false
	prov := &fakeTickets{backlog: []Issue{backlogIssue(10, 1, validBacklogDescription("a ready spec"))}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.Candidates != 1 || res.Promoted != 0 || res.FreeSlots != 6 {
		t.Fatalf("result = %+v, want candidates=1 promoted=0 free=6", res)
	}
	if len(prov.promotes) != 0 {
		t.Fatalf("provider promotions = %v, want none with the flag off", prov.promotes)
	}
	if n := countPromotions(t, pool); n != 0 {
		t.Fatalf("promotions rows = %d, want 0", n)
	}

	recordPromotionTick(ctx, pool, res)
	candidates, promoted, free, hold := promotionHeartbeat(t, pool)
	if candidates != 1 || promoted != 0 || free != 6 || hold != "" {
		t.Fatalf("heartbeat = (%d,%d,%d,%q), want (1,0,6,\"\")", candidates, promoted, free, hold)
	}
}

// TestPromoteBacklog_PromotesInPriorityOrderUnderBurstCap pins the admission
// decision: p1 before p2, oldest first, at most the burst cap, each move
// audited with actor=engine.
func TestPromoteBacklog_PromotesInPriorityOrderUnderBurstCap(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	cfg := promoteCfg()
	cfg.Promote.BurstCap = 2
	prov := &fakeTickets{backlog: []Issue{
		backlogIssue(20, 2, validBacklogDescription("p2 spec")),
		backlogIssue(21, 1, validBacklogDescription("p1 newer")),
		backlogIssue(22, 1, validBacklogDescription("p1 older")),
		backlogIssue(23, 2, validBacklogDescription("another p2")),
	}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.Promoted != 2 {
		t.Fatalf("promoted = %d, want 2 (burst cap)", res.Promoted)
	}
	if len(prov.promotes) != 2 {
		t.Fatalf("provider promotions = %v, want 2", prov.promotes)
	}
	// seedIssue(22) has the smaller n => older CreatedAt among the p1 pair.
	if prov.promotes[0].issueID != "uuid-22" || prov.promotes[0].columnID != TodoStateName {
		t.Fatalf("first promotion = %+v, want oldest p1 uuid-22 -> Todo", prov.promotes[0])
	}
	if prov.promotes[1].issueID != "uuid-21" {
		t.Fatalf("second promotion = %+v, want uuid-21", prov.promotes[1])
	}
	var actors []string
	rows, err := pool.Query(ctx, `SELECT actor FROM promotions ORDER BY id`)
	if err != nil {
		t.Fatalf("promotions rows: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatalf("scan actor: %v", err)
		}
		actors = append(actors, a)
	}
	if len(actors) != 2 || actors[0] != "engine" || actors[1] != "engine" {
		t.Fatalf("actors = %v, want two engine rows", actors)
	}
}

// TestPromoteBacklog_RepeatWindowIsDurable: a promoted card is held for the
// window, then becomes eligible when the row ages past it.
func TestPromoteBacklog_RepeatWindowIsDurable(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	cfg := promoteCfg()
	cfg.Promote.BurstCap = 1
	prov := &fakeTickets{backlog: []Issue{backlogIssue(30, 1, validBacklogDescription("ready"))}}
	now := time.Now()

	if _, err := promoteBacklog(ctx, pool, prov, cfg, 0, now); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if n := countPromotions(t, pool); n != 1 {
		t.Fatalf("promotions = %d, want 1", n)
	}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if res.Promoted != 0 || res.HoldReason != PromoteHoldRepeatWindow {
		t.Fatalf("second pass = %+v, want hold %q", res, PromoteHoldRepeatWindow)
	}
	if len(prov.promotes) != 1 {
		t.Fatalf("provider promotes = %d, want the repeat window to block a second move", len(prov.promotes))
	}

	// Age the audit row past the 24h window.
	if _, err := pool.Exec(ctx, `UPDATE promotions SET promoted_at = NOW() - INTERVAL '25 hours'`); err != nil {
		t.Fatalf("age promotion: %v", err)
	}
	res, err = promoteBacklog(ctx, pool, prov, cfg, 0, now.Add(26*time.Hour))
	if err != nil {
		t.Fatalf("third pass: %v", err)
	}
	if res.Promoted != 1 {
		t.Fatalf("third pass promoted = %d, want 1 after the window", res.Promoted)
	}
}

// TestPromoteBacklog_NoCapacityHolds: a full engine admits nothing and names
// the reason.
func TestPromoteBacklog_NoCapacityHolds(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	cfg := promoteCfg()
	cfg.LiveLegs = fakeLegLister{legs: []string{"a", "b", "c", "d", "e", "f", "g", "h"}}
	prov := &fakeTickets{backlog: []Issue{backlogIssue(40, 1, validBacklogDescription("ready"))}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.FreeSlots != 0 || res.HoldReason != PromoteHoldNoCapacity || res.Promoted != 0 {
		t.Fatalf("result = %+v, want 0 free/no_capacity/no promote", res)
	}
}

// TestPromoteBacklog_IdleFillPromotesOldestP3: after the empty-intake window,
// p3 fills the slots the p1/p2 lane left free.
func TestPromoteBacklog_IdleFillPromotesOldestP3(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// The idle anchor lives on the heartbeat; seed it 31m in the past.
	recordPromotionTick(ctx, pool, PromoteResult{IntakeEmptySince: timePtr(time.Now().Add(-31 * time.Minute))})

	cfg := promoteCfg()
	// backlogIssue stamps CreatedAt as now-n minutes, so pin the pair
	// explicitly: uuid-50 must be the older card regardless of its key.
	older := backlogIssue(50, 3, validBacklogDescription("p3 older"))
	older.CreatedAt = time.Now().Add(-2 * time.Hour)
	newer := backlogIssue(51, 3, validBacklogDescription("p3 newer"))
	newer.CreatedAt = time.Now().Add(-1 * time.Hour)
	prov := &fakeTickets{backlog: []Issue{newer, older}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.Promoted != 1 {
		t.Fatalf("promoted = %d, want the oldest p3", res.Promoted)
	}
	if prov.promotes[0].issueID != "uuid-50" {
		t.Fatalf("idle-fill promoted %s, want oldest uuid-50", prov.promotes[0].issueID)
	}

	// p4 never enters the lane, even when idle.
	p4 := promoteCfg()
	p4Prov := &fakeTickets{backlog: []Issue{backlogIssue(52, 4, "p4 shelf")}}
	rec, err := promoteBacklog(ctx, pool, p4Prov, p4, 0, time.Now())
	if err != nil {
		t.Fatalf("p4 pass: %v", err)
	}
	if rec.Promoted != 0 || rec.HoldReason != PromoteHoldNoCandidates {
		t.Fatalf("p4 pass = %+v, want no_candidates", rec)
	}
}

// TestPromoteBacklog_CapacityFromLiveLegs: the reported free-slot count is
// the motor's own live-leg enumeration, never a ps/board guess. Ready inflight
// is subtracted from the admission limit, not from the reported free slots
// (ADR-0023 Layer 1.5).
func TestPromoteBacklog_CapacityFromLiveLegs(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('ready-1', 'queued', 'ready')`)
	cfg := promoteCfg()
	cfg.LiveLegs = fakeLegLister{legs: []string{"vm-a", "vm-b", "vm-c"}}
	prov := &fakeTickets{}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	// 8 max - 3 live = 5 free; the 1 ready task is inflight for admission.
	if res.FreeSlots != 5 {
		t.Fatalf("free slots = %d, want 5", res.FreeSlots)
	}
}

// TestPromoteBacklog_InflightClampsAdmission: a ready task consumes a slot the
// promoter must not spend, even though the motor still reports the slot free.
func TestPromoteBacklog_InflightClampsAdmission(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('ready-1', 'queued', 'ready')`)
	cfg := promoteCfg()
	cfg.Promote.BurstCap = 5 // do not let the burst cap mask the inflight clamp
	cfg.LiveLegs = fakeLegLister{legs: []string{"vm-a", "vm-b", "vm-c"}}
	prov := &fakeTickets{backlog: []Issue{
		backlogIssue(70, 1, validBacklogDescription("one")),
		backlogIssue(71, 1, validBacklogDescription("two")),
		backlogIssue(72, 1, validBacklogDescription("three")),
		backlogIssue(73, 1, validBacklogDescription("four")),
		backlogIssue(74, 1, validBacklogDescription("five")),
	}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.FreeSlots != 5 || res.Promoted != 4 {
		t.Fatalf("result = %+v, want free_slots=5 promoted=4 (5 free - 1 ready)", res)
	}
}

// TestPromoteBacklog_ClaimedWithoutLiveAgentIsInflight: the scheduler commits
// 'claimed' before EnsureAgent boots the VM/agent. That row is in the
// queued-to-leg window but is neither a ready task nor a live leg, so the
// admission pass must subtract it from the slot count.
func TestPromoteBacklog_ClaimedWithoutLiveAgentIsInflight(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('claimed-1', 'booting', 'claimed')`)
	cfg := promoteCfg()
	cfg.Promote.BurstCap = 5 // do not let the burst cap mask the inflight clamp
	cfg.LiveLegs = fakeLegLister{legs: []string{"vm-a", "vm-b", "vm-c"}}
	prov := &fakeTickets{backlog: []Issue{
		backlogIssue(80, 1, validBacklogDescription("one")),
		backlogIssue(81, 1, validBacklogDescription("two")),
		backlogIssue(82, 1, validBacklogDescription("three")),
		backlogIssue(83, 1, validBacklogDescription("four")),
		backlogIssue(84, 1, validBacklogDescription("five")),
	}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.FreeSlots != 5 || res.Promoted != 4 {
		t.Fatalf("result = %+v, want free_slots=5 promoted=4 (5 free - 1 claimed-not-live)", res)
	}
}

// TestLegPathHold_UsesBoardPriority pins the ADR-0023 Layer 1.6 guard against
// the real claim shape: a non-heal pipeline task is written at
// DefaultClaimPriority (5), while the board priority that made it a p1/p2
// Needs Human card lives in metadata.board_priority. The hold evidence is an
// engine-written park cause, never the card's prose.
func TestLegPathHold_UsesBoardPriority(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('legpath-p1', 'spawn failed', 'pending_approval', 5,
		        '{"board_priority": 1}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('legpath-p1', 'observation', 'first token never streamed', $1)`, CauseFirstTokenStall)
	held, err := legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold: %v", err)
	}
	if !held {
		t.Fatal("board p1 native leg-path card did not hold admission (engine priority 5 masked it)")
	}

	execOK(t, pool, `DELETE FROM tasks WHERE id = 'legpath-p1'`)
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('legpath-p3', 'spawn failed', 'pending_approval', 1,
		        '{"board_priority": 3}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('legpath-p3', 'observation', 'first token never streamed', $1)`, CauseFirstTokenStall)
	held, err = legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold p3: %v", err)
	}
	if held {
		t.Fatal("board p3 leg-path card held admission (board priority must win over engine priority)")
	}
}

// TestLegPathHold_ReadsNativeParkReasonNotBoardProse pins G4's observer
// change: a Needs Human card whose Linear title/body says "broken leg path"
// is NOT evidence. Only the motor's own park ledger is.
func TestLegPathHold_ReadsNativeParkReasonNotBoardProse(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `
		INSERT INTO tasks (id, title, body, status, priority, metadata)
		VALUES ('prose-only', 'broken leg path', 'the prompt was submitted but the leg path never started',
		        'pending_approval', 5, '{"board_priority": 1}'::jsonb)`)
	held, err := legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold: %v", err)
	}
	if held {
		t.Fatal("board prose alone held admission; G4 requires engine-native park evidence")
	}

	// A non-leg native park cause (reviewer request_changes at the round cap)
	// is not a broken leg path either.
	execOK(t, pool, `UPDATE tasks SET title = 'review cap' WHERE id = 'prose-only'`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('prose-only', 'verdict', 'VERDICT: request_changes', 'round_cap')`)
	held, err = legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold non-leg cause: %v", err)
	}
	if held {
		t.Fatal("a non-leg park cause held admission")
	}

	// The engine's freeze/egress/prompt cause does hold.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('prose-only', 'observation', 'guest never started', $1)`, CauseFirstTokenStall)
	held, err = legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold native cause: %v", err)
	}
	if !held {
		t.Fatal("engine-native first_token_stall park did not hold admission")
	}

	// Leaving Needs Human clears the hold automatically on the next pass.
	execOK(t, pool, `UPDATE tasks SET status = 'ready' WHERE id = 'prose-only'`)
	held, err = legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold cleared: %v", err)
	}
	if held {
		t.Fatal("hold survived the parked task leaving Needs Human")
	}
}

// TestLegPathHold_IgnoresStaleCause: an old leg-path observation must not
// hold admission for a task parked later for an unrelated reason. The cause
// branch carries the same 24h recency bound as the liveness/watchdog evidence.
func TestLegPathHold_IgnoresStaleCause(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('stale-legpath', 'later review park', 'pending_approval', 5,
		        '{"board_priority": 1}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause, created_at)
		VALUES ('stale-legpath', 'observation', 'old freeze', $1, NOW() - INTERVAL '48 hours')`,
		CauseFirstTokenStall)
	held, err := legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold: %v", err)
	}
	if held {
		t.Fatal("stale leg-path cause held a newly parked task past the 24h window")
	}

	// A fresh leg-path cause still holds.
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('stale-legpath', 'observation', 'fresh freeze', $1)`, CauseTrueFreeze)
	held, err = legPathHold(ctx, pool)
	if err != nil {
		t.Fatalf("legPathHold fresh: %v", err)
	}
	if !held {
		t.Fatal("fresh leg-path cause did not hold admission")
	}
}

// TestPromoteHoldPass_AnnouncesOncePer24h: the hold is never silent, but a
// persistent hold re-announces only after the 24h window.
func TestPromoteHoldPass_AnnouncesOncePer24h(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('hold-note', 'spawn failed', 'pending_approval', 5, '{"board_priority": 2}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('hold-note', 'observation', 'upstream egress lost', $1)`, CauseEgressLoss)

	cfg := promoteCfg()
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("first hold pass: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "leg-path") || !strings.Contains(notes[0], "egress_loss") {
		t.Fatalf("want one leg-path hold note naming the native cause, got %v", notes)
	}
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("second hold pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("same 24h window fired again, notes = %d", n)
	}

	// Age the announcement past the window: the persistent hold speaks again.
	execOK(t, pool, `UPDATE bridge_heartbeat SET promote_hold_notified_at = NOW() - INTERVAL '25 hours' WHERE id = 1`)
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("third hold pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 2 {
		t.Fatalf("hold was silent after the 24h window, notes = %d", n)
	}

	// Clearing the parked card clears the hold anchor.
	execOK(t, pool, `UPDATE tasks SET status = 'ready' WHERE id = 'hold-note'`)
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("clear pass: %v", err)
	}
	var since *time.Time
	if err := pool.QueryRow(ctx, `SELECT promote_hold_since FROM bridge_heartbeat WHERE id = 1`).Scan(&since); err != nil {
		t.Fatalf("read hold since: %v", err)
	}
	if since != nil {
		t.Fatalf("promote_hold_since = %v after clear, want NULL", since)
	}
}

// TestPromoteHoldPass_NewEpisodeWithin24hAnnouncesAgain: clearing a hold ends
// the episode and resets both anchors, so a fresh hold inside the previous
// 24h announcement window is announced rather than silently suppressed.
func TestPromoteHoldPass_NewEpisodeWithin24hAnnouncesAgain(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('ep-a', 'spawn failed', 'pending_approval', 5, '{"board_priority": 1}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('ep-a', 'observation', 'upstream egress lost', $1)`, CauseEgressLoss)

	cfg := promoteCfg()
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("episode A announce: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("episode A notes = %d, want 1", n)
	}

	// Episode A ends: the parked card leaves Needs Human.
	execOK(t, pool, `UPDATE tasks SET status = 'ready' WHERE id = 'ep-a'`)
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("episode A clear: %v", err)
	}
	var since, notified *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT promote_hold_since, promote_hold_notified_at
		FROM bridge_heartbeat WHERE id = 1`).Scan(&since, &notified); err != nil {
		t.Fatalf("read hold anchors: %v", err)
	}
	if since != nil || notified != nil {
		t.Fatalf("anchors after clear = (%v, %v), want both NULL", since, notified)
	}

	// Episode B starts immediately (inside the 24h window from A's note).
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('ep-b', 'spawn failed', 'pending_approval', 5, '{"board_priority": 1}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('ep-b', 'observation', 'prompt parked', $1)`, CausePromptParked)
	if err := promoteHoldPass(ctx, pool, cfg.Promote); err != nil {
		t.Fatalf("episode B announce: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 2 {
		t.Fatalf("new episode inside 24h was silent, notes = %d, want 2", n)
	}
}

// TestPromoteBacklog_LegPathHoldOverride: the explicit --force equivalent
// bypasses the hold, reports it, and admits the candidate.
func TestPromoteBacklog_LegPathHoldOverride(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, priority, metadata)
		VALUES ('hold-force', 'spawn failed', 'pending_approval', 5, '{"board_priority": 1}'::jsonb)`)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, kind, content, cause)
		VALUES ('hold-force', 'observation', 'prompt parked', $1)`, CausePromptParked)

	cfg := promoteCfg()
	cfg.Promote.ForceLegPath = true
	prov := &fakeTickets{backlog: []Issue{backlogIssue(90, 1, validBacklogDescription("ready"))}}
	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog override: %v", err)
	}
	if !res.HoldOverridden || res.Promoted != 1 {
		t.Fatalf("result = %+v, want hold_overridden=true promoted=1", res)
	}
}

// TestBacklogSpecReady pins the engine-owned readiness gate: all three
// sections plus the script-parity character floor are required (MAQ-482).
func TestBacklogSpecReady(t *testing.T) {
	valid := Issue{Key: "MAQ-1", Description: validBacklogDescription("ready")}
	if err := ValidateBacklogIssue(valid); err != nil {
		t.Fatalf("ready spec rejected: %v", err)
	}
	if !BacklogSpecReady(valid) {
		t.Error("boolean readiness disagrees with the validator")
	}

	for _, tc := range []struct {
		name string
		desc string
	}{
		{"empty", "   "},
		{"placeholder", "TBD"},
		{"short with all sections", "## Problem\nx\n## Acceptance criteria\ny\n## Out of scope\nz"},
		{"missing problem", strings.Replace(valid.Description, "## Problem", "## Context", 1)},
		{"missing acceptance criteria", strings.Replace(valid.Description, "## Acceptance criteria", "## Notes", 1)},
		{"missing out of scope", strings.Replace(valid.Description, "## Out of scope", "## Follow-ups", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateBacklogIssue(Issue{Key: "MAQ-2", Description: tc.desc}); err == nil {
				t.Fatalf("unready spec accepted: %q", tc.desc)
			}
		})
	}
}

// TestPromoteBacklog_NotRunnableHold distinguishes a board full of unfit
// Backlog cards from genuine starvation (MAQ-482 AC3).
func TestPromoteBacklog_NotRunnableHold(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := promoteCfg()
	prov := &fakeTickets{backlog: []Issue{
		backlogIssue(90, 1, "title only"),
		backlogIssue(91, 2, "## Problem\nshort\n## Acceptance criteria\nalso short\n## Out of scope\nshort"),
	}}

	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("promoteBacklog: %v", err)
	}
	if res.Promoted != 0 || res.Candidates != 0 {
		t.Fatalf("result = %+v, want no promotions and no runnable candidates", res)
	}
	if res.HoldReason != PromoteHoldNotRunnable {
		t.Fatalf("hold = %q, want %q (not-runnable must not read as starvation)", res.HoldReason, PromoteHoldNotRunnable)
	}

	recordPromotionTick(ctx, pool, res)
	_, _, _, hold := promotionHeartbeat(t, pool)
	if hold != PromoteHoldNotRunnable {
		t.Fatalf("heartbeat hold = %q, want %q", hold, PromoteHoldNotRunnable)
	}
}

// TestPromoteStarvationAlarm_ExactlyOncePerEpisode: no candidates with free
// slots past the window fires one note; the same episode stays silent; a fresh
// no-candidate episode re-arms.
func TestPromoteStarvationAlarm_ExactlyOncePerEpisode(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	since := time.Now().Add(-3 * time.Hour)
	recordPromotionTick(ctx, pool, PromoteResult{
		Candidates:        0,
		FreeSlots:         4,
		HoldReason:        PromoteHoldNoCandidates,
		NoCandidatesSince: &since,
	})
	if err := promoteStarvationPass(ctx, pool, 2*time.Hour); err != nil {
		t.Fatalf("first alarm pass: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "promotion starved") || !strings.Contains(notes[0], "4 sandbox slot") {
		t.Fatalf("want one starvation note, got %v", notes)
	}
	if err := promoteStarvationPass(ctx, pool, 2*time.Hour); err != nil {
		t.Fatalf("second alarm pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("same episode fired again, notes = %d", n)
	}

	// New episode: the anchor must be strictly newer than the previous alarm
	// (promote_alarm_at < promote_no_candidates_since is the re-arm invariant)
	// and older than the alarm window. Move both clocks as if the previous
	// episode had alarmed four hours ago and a fresh starvation began an hour
	// later.
	if _, err := pool.Exec(ctx, `
		UPDATE bridge_heartbeat
		SET promote_no_candidates_since = NOW() - INTERVAL '3 hours',
		    promote_alarm_at = NOW() - INTERVAL '4 hours'
		WHERE id = 1`); err != nil {
		t.Fatalf("re-arm episode: %v", err)
	}
	if err := promoteStarvationPass(ctx, pool, 2*time.Hour); err != nil {
		t.Fatalf("third alarm pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 2 {
		t.Fatalf("fresh episode must fire once more, notes = %d", n)
	}
}

// TestPromoteConfigFromEnv pins the documented defaults and the interval
// floor / idle-fill zero-off switch.
func TestPromoteConfigFromEnv(t *testing.T) {
	for _, k := range []string{
		"MAQUINISTA_PROMOTE", "MAQUINISTA_PROMOTE_INTERVAL", "MAQUINISTA_PROMOTE_BURST_CAP",
		"MAQUINISTA_PROMOTE_REPEAT_WINDOW", "MAQUINISTA_PROMOTE_DRY_RUN",
		"MAQUINISTA_PROMOTE_IDLE_FILL", "MAQUINISTA_PROMOTE_ALARM",
		"MAQUINISTA_PROMOTE_FORCE", "MAQUINISTA_PROMOTE_FORCE_LEG_PATH",
		"MAQUINISTA_INFLIGHT_FALLBACK_WINDOW",
		"SANDBOX_MAX_VMS", "MAQUINISTA_SANDBOX_MAX_LIVE_VMS",
	} {
		t.Setenv(k, "")
	}
	c := PromoteConfigFromEnv()
	if c.Enabled || c.DryRun {
		t.Fatalf("flags default = enabled=%v dry=%v, want both off", c.Enabled, c.DryRun)
	}
	if c.Interval != time.Minute || c.BurstCap != 3 || c.RepeatWindow != 24*time.Hour ||
		c.IdleFill != 30*time.Minute || c.Alarm != 2*time.Hour || c.MaxLive != 8 ||
		c.InflightFallback != 10*time.Minute {
		t.Fatalf("defaults = %+v", c)
	}

	t.Setenv("MAQUINISTA_PROMOTE", "on")
	t.Setenv("MAQUINISTA_PROMOTE_INTERVAL", "5s")
	t.Setenv("MAQUINISTA_PROMOTE_IDLE_FILL", "0")
	t.Setenv("MAQUINISTA_PROMOTE_FORCE_LEG_PATH", "1")
	t.Setenv("SANDBOX_MAX_VMS", "12")
	c = PromoteConfigFromEnv()
	if !c.Enabled || c.Interval != 30*time.Second || c.IdleFill != 0 || c.MaxLive != 12 || !c.ForceLegPath {
		t.Fatalf("override config = %+v, want on/30s/idle-off/max 12/force", c)
	}
}
