package relay

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	// PgContainerWithInit retries once on a replacement container when the
	// shared postmaster exits mid-migration (gate infra hiccup).
	return dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		if _, err := db.RunMigrations(pool); err != nil {
			return fmt.Errorf("migrations: %w", err)
		}
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO agents (id, tmux_session, tmux_window) VALUES
				('alpha','s','wa'),
				('beta','s','wb'),
				('gamma','s','wg')
		`); err != nil {
			return fmt.Errorf("seed agents: %w", err)
		}
		return nil
	})
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec: %v", err)
	}
}

// TestProcessOne_FanoutAndMentions drives the full relay TX and verifies:
//   - origin fan-out row created from in_reply_to's inbox row
//   - one delivery per owner/observer binding
//   - duplicate (origin == subscriber) collapsed by UNIQUE
//   - two mentions produce two agent_inbox rows with from_kind='agent'
//   - outbox row ends in 'routed'
func TestProcessOne_FanoutAndMentions(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// Bindings: alpha is owner in (u1, thread-100), gamma observes that thread,
	// and alpha is also owner in (u2, thread-200) — a separate subscriber.
	mustExec(t, pool, `
		INSERT INTO topic_agent_bindings (topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES
			(100, 'alpha',  'owner',    'u1', '100', -1001),
			(100, 'gamma',  'observer', 'u1', '100', -1001),
			(200, 'alpha',  'owner',    'u2', '200', -2002)
	`)

	// Incoming inbox row that triggered alpha's response — comes from (u1, 100).
	inboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_inbox (id, agent_id, from_kind, origin_channel, origin_user_id, origin_thread_id, origin_chat_id, content)
		VALUES ($1, 'alpha', 'user', 'telegram', 'u1', '100', -1001, '{"type":"text","text":"go"}'::jsonb)
	`, inboxID)

	// Outbox message from alpha, mentioning beta and gamma.
	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, in_reply_to, content)
		VALUES ($1, 'alpha', $2, $3::jsonb)
	`, outboxID, inboxID, `{"text":"done; [@beta: please verify] also [@gamma: FYI]"}`)

	ok, err := ProcessOne(ctx, pool, "w1")
	if err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}

	// Outbox now routed.
	var status string
	pool.QueryRow(ctx, `SELECT status FROM agent_outbox WHERE id=$1`, outboxID).Scan(&status)
	if status != "routed" {
		t.Errorf("outbox status=%q, want routed", status)
	}

	// channel_deliveries rows: origin (u1,100) + owner alpha (u1,100 dedup'd) +
	// observer gamma (u1,100 dedup'd by user+thread) + alpha owner (u2,200).
	// UNIQUE (outbox_id, channel, user_id, thread_id) collapses rows sharing
	// the same (u,t). So we expect 2 distinct deliveries by (user,thread):
	//   (u1, 100) — deduped across origin/owner/observer
	//   (u2, 200)
	var dCount int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM channel_deliveries WHERE outbox_id=$1`, outboxID).Scan(&dCount)
	if dCount != 2 {
		t.Errorf("delivery rows = %d, want 2", dCount)
	}

	// Mentions → agent_inbox rows with from_kind='agent'.
	var mentionBeta, mentionGamma int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta'  AND from_kind='agent' AND from_id='alpha'`).Scan(&mentionBeta)
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='gamma' AND from_kind='agent' AND from_id='alpha'`).Scan(&mentionGamma)
	if mentionBeta != 1 {
		t.Errorf("beta inbox rows=%d, want 1", mentionBeta)
	}
	if mentionGamma != 1 {
		t.Errorf("gamma inbox rows=%d, want 1", mentionGamma)
	}
}

// TestProcessOne_ChannelOutboxSkipsTelegramFanout pins the web-channel
// delivery rule: a channel-stamped reply is read by the dashboard directly and
// must not be mirrored to Telegram through the agent's topic bindings.
func TestProcessOne_ChannelOutboxSkipsTelegramFanout(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	mustExec(t, pool, `
		INSERT INTO topic_agent_bindings (topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES (100, 'alpha', 'owner', 'u1', '100', -1001)
	`)
	var channelID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO channels (slug, name, kind, created_by)
		VALUES ('relay-room', 'Relay Room', 'channel', 'operator')
		RETURNING id::text
	`).Scan(&channelID); err != nil {
		t.Fatalf("insert channel: %v", err)
	}

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, channel_id, content)
		VALUES ($1, 'alpha', $2, '{"text":"web only"}'::jsonb)
	`, outboxID, channelID)

	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM channel_deliveries WHERE outbox_id=$1`, outboxID).Scan(&count); err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	if count != 0 {
		t.Errorf("channel outbox delivery rows=%d, want 0 (web-only)", count)
	}
	var status string
	pool.QueryRow(ctx, `SELECT status FROM agent_outbox WHERE id=$1`, outboxID).Scan(&status)
	if status != "routed" {
		t.Errorf("outbox status=%q, want routed", status)
	}
}

// TestProcessOne_CrashMidTx_PreservesPending simulates a mid-TX crash by
// starting a transaction that does the work then rolls back. The outbox row
// should still be 'pending' and the next call processes it exactly once.
func TestProcessOne_CrashMidTx_PreservesPending(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	mustExec(t, pool, `
		INSERT INTO topic_agent_bindings (topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES (100, 'alpha', 'owner', 'u1', '100', -1001)
	`)

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', '{"text":"hi"}'::jsonb)
	`, outboxID)

	// Start a transaction, claim the row, do the work, then ROLL BACK.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Claim + all the work inside tx.
	var gotStatus string
	tx.QueryRow(ctx, `
		UPDATE agent_outbox SET status='routing' WHERE id=$1 RETURNING status
	`, outboxID).Scan(&gotStatus)
	if gotStatus != "routing" {
		t.Fatalf("pre-rollback status=%q", gotStatus)
	}
	_ = tx.Rollback(ctx)

	// After rollback, status must still be 'pending'.
	var status string
	pool.QueryRow(ctx, `SELECT status FROM agent_outbox WHERE id=$1`, outboxID).Scan(&status)
	if status != "pending" {
		t.Fatalf("after rollback status=%q, want pending", status)
	}

	// Now ProcessOne should pick it up and route it exactly once.
	ok, err := ProcessOne(ctx, pool, "w1")
	if err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}
	pool.QueryRow(ctx, `SELECT status FROM agent_outbox WHERE id=$1`, outboxID).Scan(&status)
	if status != "routed" {
		t.Errorf("status=%q, want routed", status)
	}

	// A second call should find nothing (no double-process).
	ok, err = ProcessOne(ctx, pool, "w1")
	if err != nil {
		t.Fatalf("ProcessOne 2: %v", err)
	}
	if ok {
		t.Error("second ProcessOne should find no work")
	}
}

// TestProcessOne_SelfObserverCollapsedByUnique covers the "no deliveries to
// self" requirement: when the agent's own origin topic is also bound as
// observer, the UNIQUE (outbox_id, channel, user_id, thread_id) collapses
// the duplicate row.
func TestProcessOne_SelfObserverCollapsedByUnique(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// alpha observes (u1, 100) — and also responds to an inbox row from
	// (u1, 100). Both paths target the same delivery key.
	mustExec(t, pool, `
		INSERT INTO topic_agent_bindings (topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES (100, 'alpha', 'observer', 'u1', '100', -1001)
	`)

	inboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_inbox (id, agent_id, from_kind, origin_channel, origin_user_id, origin_thread_id, origin_chat_id, content)
		VALUES ($1, 'alpha', 'user', 'telegram', 'u1', '100', -1001, '{"text":"x"}'::jsonb)
	`, inboxID)

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, in_reply_to, content)
		VALUES ($1, 'alpha', $2, '{"text":"reply"}'::jsonb)
	`, outboxID, inboxID)

	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}

	var count int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM channel_deliveries WHERE outbox_id=$1`, outboxID).Scan(&count)
	if count != 1 {
		t.Errorf("delivery rows=%d, want 1 (origin+self-observer dedup)", count)
	}
}

// TestA2A_MentionByHandle_ResolvesCanonicalID verifies that mentions can
// target an agent by its friendly handle (agents.handle) and the
// resulting agent_inbox row is keyed by the canonical agents.id.
func TestA2A_MentionByHandle_ResolvesCanonicalID(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// Give beta a handle.
	mustExec(t, pool, `UPDATE agents SET handle='reviewer' WHERE id='beta'`)

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outboxID, `{"text":"handing off to [@reviewer: check PR #42]"}`)

	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}

	var count int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&count)
	if count != 1 {
		t.Errorf("beta inbox rows = %d, want 1 (handle mention should resolve to canonical id)", count)
	}
}

// TestA2A_UnknownMention_SilentlyDropped: a mention of a non-existent
// agent must not FK-fail the relay — it's silently skipped.
func TestA2A_UnknownMention_SilentlyDropped(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outboxID, `{"text":"hey [@ghost: hi] and [@beta: real one]"}`)

	ok, err := ProcessOne(ctx, pool, "w1")
	if err != nil || !ok {
		t.Fatalf("ProcessOne failed on unknown mention: ok=%v err=%v", ok, err)
	}

	var betaCount, ghostCount int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta'`).Scan(&betaCount)
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='ghost'`).Scan(&ghostCount)
	if betaCount != 1 {
		t.Errorf("beta inbox count = %d, want 1", betaCount)
	}
	if ghostCount != 0 {
		t.Errorf("ghost inbox count = %d, want 0 (should be silently skipped)", ghostCount)
	}
}

// TestA2A_SelfMention_Skipped: an agent mentioning its own id shouldn't
// enqueue a message to itself — loop guard.
func TestA2A_SelfMention_Skipped(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outboxID, `{"text":"note to self: [@alpha: remember]"}`)

	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}

	var selfCount int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='alpha' AND from_kind='agent' AND from_id='alpha'`).Scan(&selfCount)
	if selfCount != 0 {
		t.Errorf("alpha → alpha inbox count = %d, want 0 (self-mention must be skipped)", selfCount)
	}
}

// TestA2A_ConversationThreading: the first mention alpha→beta creates a
// kind='a2a' conversation with participants={alpha,beta}. A second
// mention on the same chain should reuse that conversation id.
func TestA2A_ConversationThreading(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// Round 1.
	outbox1 := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outbox1, `{"text":"[@beta: round 1]"}`)
	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("round 1 ProcessOne: ok=%v err=%v", ok, err)
	}

	// Round 2 — a fresh outbox from alpha mentioning beta again.
	outbox2 := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outbox2, `{"text":"[@beta: round 2]"}`)
	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("round 2 ProcessOne: ok=%v err=%v", ok, err)
	}

	var convos int
	pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM conversations
		WHERE kind = 'a2a'
		  AND participants @> ARRAY['alpha','beta']::text[]
		  AND participants <@ ARRAY['alpha','beta']::text[]
	`).Scan(&convos)
	if convos != 1 {
		t.Errorf("got %d a2a conversations for {alpha,beta}, want exactly 1 (thread should reuse)", convos)
	}

	// Both inbox rows should carry the same conversation_id.
	var distinct int
	pool.QueryRow(ctx, `
		SELECT COUNT(DISTINCT conversation_id) FROM agent_inbox
		WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'
	`).Scan(&distinct)
	if distinct != 1 {
		t.Errorf("inbox rows thread via %d distinct convo ids, want 1", distinct)
	}
}

// TestA2A_ConversationDistinctPerParticipantSet: alpha→beta vs alpha→gamma
// must get separate conversations.
func TestA2A_ConversationDistinctPerParticipantSet(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	outbox1 := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outbox1, `{"text":"[@beta: to beta] [@gamma: to gamma]"}`)
	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("ProcessOne: ok=%v err=%v", ok, err)
	}

	var convos int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM conversations WHERE kind='a2a'`).Scan(&convos)
	if convos != 2 {
		t.Errorf("want 2 distinct a2a convos (alpha,beta) + (alpha,gamma); got %d", convos)
	}
}

// TestA2A_Idempotent_ReplaySameOutbox: if the relay replays the same
// outbox row (e.g. after a crash), the mention fanout must not
// double-deliver. Uses the (origin_channel, external_msg_id) UNIQUE.
func TestA2A_Idempotent_ReplaySameOutbox(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	outboxID := uuid.New()
	mustExec(t, pool, `
		INSERT INTO agent_outbox (id, agent_id, content)
		VALUES ($1, 'alpha', $2::jsonb)
	`, outboxID, `{"text":"[@beta: please verify]"}`)

	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("first ProcessOne: ok=%v err=%v", ok, err)
	}

	// Force the outbox row back to pending so ProcessOne sees it again.
	mustExec(t, pool, `UPDATE agent_outbox SET status='pending' WHERE id=$1`, outboxID)
	if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
		t.Fatalf("second ProcessOne: ok=%v err=%v", ok, err)
	}

	var count int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&count)
	if count != 1 {
		t.Errorf("beta inbox count after replay = %d, want 1 (unique(origin_channel,external_msg_id) must dedupe)", count)
	}
}

func TestA2A_LoopGuardTripsAtCapAndResetsOnOtherParty(t *testing.T) {
	t.Setenv("MAQUINISTA_A2A_LOOP_GUARD", "on")
	t.Setenv("MAQUINISTA_A2A_LOOP_MAX", "3")
	pool := setup(t)
	ctx := context.Background()

	send := func(from, to string) {
		t.Helper()
		outboxID := uuid.New()
		mustExec(t, pool, `
			INSERT INTO agent_outbox (id, agent_id, content)
			VALUES ($1, $2, $3::jsonb)
		`, outboxID, from, `{"text":"[@`+to+`: ping]"}`)
		if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
			t.Fatalf("%s→%s ProcessOne: ok=%v err=%v", from, to, ok, err)
		}
	}

	// Two consecutive alpha→beta messages are under the cap of 3.
	send("alpha", "beta")
	send("alpha", "beta")
	var delivered int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&delivered)
	if delivered != 2 {
		t.Fatalf("delivered before cap = %d, want 2", delivered)
	}

	// The third trips the cap: blocked, not delivered, visible system event.
	send("alpha", "beta")
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&delivered)
	if delivered != 2 {
		t.Errorf("delivered at cap = %d, want 2 (third blocked)", delivered)
	}
	var systemEvents, convoIDNotNull int
	pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(conversation_id)
		FROM agent_inbox
		WHERE from_kind='system' AND from_id='a2a-loop-guard'
		  AND agent_id='beta' AND status='processed'
		  AND content->>'event' = 'a2a_loop_guard'
	`).Scan(&systemEvents, &convoIDNotNull)
	if systemEvents != 1 {
		t.Errorf("visible system events = %d, want 1", systemEvents)
	}
	if convoIDNotNull != 1 {
		t.Errorf("system event without conversation_id: %d, want 1", convoIDNotNull)
	}

	// The other party sends: counter resets, so alpha→beta is allowed again.
	send("beta", "alpha")
	send("alpha", "beta")
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&delivered)
	if delivered != 3 {
		t.Errorf("delivered after reset = %d, want 3", delivered)
	}
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE from_kind='system' AND from_id='a2a-loop-guard'`).Scan(&systemEvents)
	if systemEvents != 1 {
		t.Errorf("system events after resume = %d, want 1", systemEvents)
	}
}

func TestA2A_LoopGuardFlagWithoutRedeploy(t *testing.T) {
	t.Setenv("MAQUINISTA_A2A_LOOP_MAX", "2")
	t.Setenv("MAQUINISTA_A2A_LOOP_GUARD", "off")
	pool := setup(t)
	ctx := context.Background()

	send := func(from, to string) {
		t.Helper()
		outboxID := uuid.New()
		mustExec(t, pool, `
			INSERT INTO agent_outbox (id, agent_id, content)
			VALUES ($1, $2, $3::jsonb)
		`, outboxID, from, `{"text":"[@`+to+`: ping]"}`)
		if ok, err := ProcessOne(ctx, pool, "w1"); err != nil || !ok {
			t.Fatalf("%s→%s ProcessOne: ok=%v err=%v", from, to, ok, err)
		}
	}

	// Flag off: three consecutive messages pass despite cap 2.
	send("alpha", "beta")
	send("alpha", "beta")
	send("alpha", "beta")
	var delivered int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&delivered)
	if delivered != 3 {
		t.Fatalf("flag off delivered = %d, want 3", delivered)
	}

	// Flip the flag in-process (no rebuild/redeploy): next delivery trips.
	t.Setenv("MAQUINISTA_A2A_LOOP_GUARD", "on")
	send("alpha", "beta")
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE agent_id='beta' AND from_kind='agent' AND from_id='alpha'`).Scan(&delivered)
	if delivered != 3 {
		t.Errorf("flag on delivered = %d, want 3 (blocked)", delivered)
	}
	var systemEvents int
	pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_inbox WHERE from_kind='system' AND from_id='a2a-loop-guard'`).Scan(&systemEvents)
	if systemEvents != 1 {
		t.Errorf("system events after flag on = %d, want 1", systemEvents)
	}
}
