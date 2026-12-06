package pipeline

// Bridge intake heartbeat tests (MAQ-93, root cause D): the heartbeat row is
// the bridge's queryable liveness — a stall is COALESCE(last_ok_at,
// born_at) past the stall bound, never a Todo issue's age (the MAQ-60
// operator-card false positive). These tests pin the writer's semantics, the
// exactly-once stall alarm, and the disabled-bridge no-op.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func heartbeatRow(t *testing.T, pool *pgxpool.Pool) (provider string, interval int64, lastOK *time.Time, seen int, claims int64, lastErr *string) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT provider, poll_interval, last_ok_at, issues_seen, claims_total, last_error
		FROM bridge_heartbeat WHERE id = 1`).
		Scan(&provider, &interval, &lastOK, &seen, &claims, &lastErr)
	if err != nil {
		t.Fatalf("heartbeat row: %v", err)
	}
	return
}

// TestBridgeHeartbeat_TickOutcome pins the writer: an ok tick stamps
// last_ok_at + issues_seen, an error tick keeps last_ok_at and carries the
// diagnosis, the next ok tick clears it, and claims accumulate.
func TestBridgeHeartbeat_TickOutcome(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 3, 1, nil)
	provider, interval, lastOK, seen, claims, lastErr := heartbeatRow(t, pool)
	if provider != "linear" || interval != 60 {
		t.Fatalf("provider/interval = %s/%d, want linear/60", provider, interval)
	}
	if lastOK == nil || seen != 3 || claims != 1 || lastErr != nil {
		t.Fatalf("ok tick: lastOK=%v seen=%d claims=%d lastErr=%v", lastOK, seen, claims, lastErr)
	}

	// A failing tick: last_ok_at must stay (the staleness IS the signal),
	// the error diagnosis lands, claims don't move.
	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 0, 0, errors.New("linear api status 502"))
	_, _, lastOK2, _, claims2, lastErr2 := heartbeatRow(t, pool)
	if lastOK2 == nil || !lastOK2.Equal(*lastOK) {
		t.Fatalf("failed tick must keep last_ok_at: got %v want %v", lastOK2, lastOK)
	}
	if claims2 != 1 {
		t.Fatalf("failed tick must not add claims: got %d", claims2)
	}
	if lastErr2 == nil || !strings.Contains(*lastErr2, "502") {
		t.Fatalf("failed tick must record the error, got %v", lastErr2)
	}

	// Recovery: the error clears, claims keep accumulating.
	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 2, 4, nil)
	_, _, _, seen3, claims3, lastErr3 := heartbeatRow(t, pool)
	if lastErr3 != nil {
		t.Fatalf("ok tick must clear last_error, got %v", lastErr3)
	}
	if seen3 != 2 || claims3 != 5 {
		t.Fatalf("recovery tick: seen=%d claims=%d, want 2/5", seen3, claims3)
	}
}

// TestBridgeStallBound: three missed polls with a 10m floor.
func TestBridgeStallBound(t *testing.T) {
	if got := BridgeStallBound(60 * time.Second); got != 10*time.Minute {
		t.Fatalf("60s poll bound = %s, want 10m", got)
	}
	if got := BridgeStallBound(5 * time.Minute); got != 15*time.Minute {
		t.Fatalf("5m poll bound = %s, want 15m", got)
	}
	if got := BridgeStallBound(time.Second); got != 10*time.Minute {
		t.Fatalf("1s poll bound = %s, want 10m floor", got)
	}
}

// backdateHeartbeatAge sets last_ok_at/last_poll_at to an arbitrary age —
// the tick writer always stamps NOW(), so tests reach back by hand.
func backdateHeartbeatAge(t *testing.T, pool *pgxpool.Pool, age time.Duration) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE bridge_heartbeat
		 SET last_ok_at = NOW() - make_interval(secs => $1),
		     last_poll_at = NOW() - make_interval(secs => $1)
		 WHERE id = 1`, age.Seconds()); err != nil {
		t.Fatalf("backdate: %v", err)
	}
}

// backdateBorn moves the row's birth back. born_at is stamped once by the
// first insert and never refreshed, so this is how tests simulate bound
// elapse for a bridge that has never succeeded — while last_poll_at stays
// fresh (a live, failing poller), the exact shape hand-backdating
// last_poll_at used to hide.
func backdateBorn(t *testing.T, pool *pgxpool.Pool, age time.Duration) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE bridge_heartbeat
		 SET born_at = NOW() - make_interval(secs => $1)
		 WHERE id = 1`, age.Seconds()); err != nil {
		t.Fatalf("backdate born: %v", err)
	}
}

func outboxPipelineNotes(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT content->>'text' FROM agent_outbox WHERE agent_id = 'pipeline' ORDER BY created_at`)
	if err != nil {
		t.Fatalf("outbox query: %v", err)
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

// TestBridgeStallAlarm_ExactlyOncePerEpisode: a stale heartbeat fires one 🆘
// on the Pipeline topic; the next pass is silent; a fresh successful poll
// re-arms; a new stall fires fresh.
func TestBridgeStallAlarm_ExactlyOncePerEpisode(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 2, 0, nil)
	backdateHeartbeatAge(t, pool, 15*time.Minute) // past the 10m bound

	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("first pass: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 {
		t.Fatalf("want exactly one stall note, got %d", len(notes))
	}
	if !strings.Contains(notes[0], "bridge stalled") {
		t.Fatalf("note should name the stall, got %q", notes[0])
	}

	// Same staleness, no new poll: exactly-once keeps it silent.
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("second pass must not re-fire, got %d notes", n)
	}

	// A fresh successful poll ends the episode; the next staleness is a new
	// episode and fires fresh. (The clock is moved by hand: an ok tick
	// stamps NOW, so the test backdates the anchor to simulate the bound
	// elapsing, then pushes the previous notification further back than the
	// anchor — the exact ordering a second episode has in real time.)
	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 1, 0, nil)
	backdateHeartbeatAge(t, pool, 20*time.Minute)
	if _, err := pool.Exec(ctx,
		`UPDATE bridge_heartbeat
		 SET stall_notified_at = NOW() - make_interval(secs => $1)
		 WHERE id = 1`, (25 * time.Minute).Seconds()); err != nil {
		t.Fatalf("backdate notification: %v", err)
	}
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("third pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 2 {
		t.Fatalf("re-armed stall must fire once more, got %d notes", n)
	}
}

// TestBridgeStallAlarm_BoundTracksRecordedInterval: the claim SQL derives
// the bound from the row's own poll_interval (GREATEST(3× interval, 10m)),
// not from a compile-time default — a documented MAQUINISTA_TICKETS_POLL of
// 5m must get a 15m bound. 12m of staleness sits past the 10m default floor
// but inside that 15m bound: the pre-fix alarm (constant 10m) fired here and
// re-introduced exactly the premature-stall false positive MAQ-93 removes.
func TestBridgeStallAlarm_BoundTracksRecordedInterval(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordBridgeTick(ctx, pool, "linear", 5*time.Minute, 1, 0, nil) // poll_interval recorded = 300s

	backdateHeartbeatAge(t, pool, 12*time.Minute)
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("pass inside the recorded-interval bound: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 0 {
		t.Fatalf("12m staleness must not alarm a 5m-interval bridge (bound 15m), got %d notes", n)
	}

	backdateHeartbeatAge(t, pool, 16*time.Minute)
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("pass past the recorded-interval bound: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "bridge stalled") {
		t.Fatalf("want one stall note past the 15m bound, got %v", notes)
	}
	if !strings.Contains(notes[0], "over 15m") {
		t.Fatalf("note must name the bound derived from the row (15m), got %q", notes[0])
	}
}

// TestBridgeStallAlarm_NeverOK: a live bridge that polls and fails every
// tick (bad token from boot, wrong team id, egress blocked) is still a
// stall. The anchor is the immutable born_at, not the per-tick-refreshed
// last_poll_at — a pre-fix claim anchored on last_poll_at would keep this
// bridge perpetually fresh (every failed tick re-stamped the anchor) and
// never alarm, contradicting the migration's liveness-signal contract.
// A continuing never-ok outage stays one note: born_at never advances past
// the notification, so only a first success re-arms.
func TestBridgeStallAlarm_NeverOK(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	bridgePollStart(ctx, pool) // row born now
	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 0, 0, errors.New("boom"))

	// Born moments ago, inside the 10m bound: no alarm yet — even though the
	// bridge has never succeeded.
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("fresh never-ok pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 0 {
		t.Fatalf("a just-born never-ok bridge must not alarm, got %d notes", n)
	}

	// The bridge keeps polling-and-failing past the bound: a live tick
	// refreshes last_poll_at to NOW right before the pass, but birth
	// recedes past the bound — the alarm must fire off born_at alone.
	bridgePollStart(ctx, pool)
	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 0, 0, errors.New("boom"))
	backdateBorn(t, pool, 15*time.Minute)

	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("pass: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "last ok never") {
		t.Fatalf("want one never-ok stall note despite a fresh last_poll_at, got %v", notes)
	}

	// Still failing, still polling: the anchor (born_at) is immutable and
	// does not advance past the notification — the continuing outage stays
	// exactly one note.
	bridgePollStart(ctx, pool)
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("second pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("continuing never-ok outage must not re-fire, got %d notes", n)
	}
}

// TestBridgeStallAlarm_DisabledBridge: no heartbeat row (tickets disabled)
// is a no-op — healthy by definition, never a note.
func TestBridgeStallAlarm_DisabledBridge(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("disabled bridge pass must be a no-op, got %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 0 {
		t.Fatalf("disabled bridge must not notify, got %d notes", n)
	}
}

// TestBridgeStallAlarm_HealthyBridge: a fresh heartbeat never fires.
func TestBridgeStallAlarm_HealthyBridge(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 1, 0, nil)
	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("healthy pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 0 {
		t.Fatalf("healthy bridge must not notify, got %d notes", n)
	}
}

// TestClaimReady_HeartbeatCounts: the tick writer folds the tick's numbers
// into the heartbeat — seen = intake queue size, claimed = rows created.
// Re-claims (already-mapped issues) are no-ops and never re-count.
func TestClaimReady_HeartbeatCounts(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	prov := &fakeTickets{todo: []Issue{seedIssue(1), seedIssue(2)}}
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa", Interval: time.Minute}

	seen, claimed, err := claimReady(ctx, pool, prov, cfg)
	if err != nil {
		t.Fatalf("claimReady: %v", err)
	}
	if seen != 2 || claimed != 2 {
		t.Fatalf("seen/claimed = %d/%d, want 2/2", seen, claimed)
	}
	recordBridgeTick(ctx, pool, cfg.Provider, cfg.Interval, seen, claimed, err)
	_, _, _, hbSeen, hbClaims, _ := heartbeatRow(t, pool)
	if hbSeen != 2 || hbClaims != 2 {
		t.Fatalf("heartbeat seen/claims = %d/%d, want 2/2", hbSeen, hbClaims)
	}

	seen2, claimed2, err := claimReady(ctx, pool, prov, cfg)
	if err != nil {
		t.Fatalf("re-claim: %v", err)
	}
	if seen2 != 2 || claimed2 != 0 {
		t.Fatalf("re-claim seen/claimed = %d/%d, want 2/0", seen2, claimed2)
	}
	recordBridgeTick(ctx, pool, cfg.Provider, cfg.Interval, seen2, claimed2, err)
	_, _, _, _, hbClaims2, _ := heartbeatRow(t, pool)
	if hbClaims2 != 2 {
		t.Fatalf("re-claims must not count, claims_total = %d, want 2", hbClaims2)
	}
}

// TestBridgeStallAlarm_FetchErrorStaysFresh: a tick whose FETCH fails right
// after a successful one is not a stall — the anchor (last_ok_at) is fresh;
// the error only becomes a stall once success itself goes stale.
func TestBridgeStallAlarm_FetchErrorStaysFresh(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 1, 0, nil) // ok
	recordBridgeTick(ctx, pool, "linear", 60*time.Second, 0, 0, errors.New("fetch failed: 502"))

	if err := bridgeLivenessPass(ctx, pool); err != nil {
		t.Fatalf("pass: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 0 {
		t.Fatalf("one failed fetch right after an ok tick is not a stall, got %d notes", n)
	}
}
