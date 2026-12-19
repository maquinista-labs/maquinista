package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
)

// TestDashboardChannels_CreateJoinMessageAndReply pins the S-3a contract:
// channel messages are agent_inbox/agent_outbox rows stamped with channel_id,
// replies inherit the stamp from in_reply_to, membership is the F-1/F-5
// universe, and channel timelines merge both directions with attribution.
func TestDashboardChannels_CreateJoinMessageAndReply(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead, ScopeDashboardAct})

	// Create a channel with atlas as an explicit agent member.
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/api/channels", token, map[string]any{
		"name":        "General Chat",
		"description": "shared room",
		"agent_ids":   []string{"atlas"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/channels = %d (%v); want 201", resp.StatusCode, body)
	}
	ch, _ := body["channel"].(map[string]any)
	if ch["slug"] != "general-chat" || ch["name"] != "General Chat" {
		t.Fatalf("channel = %v; want slug general-chat", ch)
	}
	channelID, _ := ch["id"].(string)
	if channelID == "" {
		t.Fatal("channel id missing")
	}
	members, _ := ch["members"].([]any)
	if len(members) != 2 {
		t.Fatalf("members = %v; want owner user + atlas", members)
	}

	// List includes it.
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/channels", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/channels = %d (%v); want 200", resp.StatusCode, body)
	}
	channels, _ := body["channels"].([]any)
	if len(channels) != 1 {
		t.Fatalf("channels = %v; want 1", channels)
	}

	// Join/leave a human membership, and add beta as an agent member.
	resp, body = doJSON(t, http.MethodDelete, srv.URL+"/api/channels/general-chat/members/user/operator", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE member = %d (%v); want 200", resp.StatusCode, body)
	}
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/api/channels/general-chat/join", token, map[string]any{})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST join = %d (%v); want 200", resp.StatusCode, body)
	}
	if joined, _ := body["channel"].(map[string]any)["joined"].(bool); !joined {
		t.Fatalf("join did not set joined: %v", body)
	}
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/api/channels/general-chat/members", token, map[string]any{
		"agent_id": "beta",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST member = %d (%v); want 200", resp.StatusCode, body)
	}

	// Post a message: one inbox row per member agent, with the channel stamp.
	resp, body = doJSON(t, http.MethodPost, srv.URL+"/api/channels/general-chat/messages", token, map[string]any{
		"text": "hello channel",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST message = %d (%v); want 201", resp.StatusCode, body)
	}
	inboxIDs, _ := body["inbox_ids"].([]any)
	if len(inboxIDs) != 2 {
		t.Fatalf("inbox_ids = %v; want 2 (atlas+beta)", inboxIDs)
	}
	var atlasInbox string
	if err := pool.QueryRow(ctx, `
		SELECT id::text FROM agent_inbox
		WHERE channel_id = $1 AND agent_id = 'atlas'
	`, channelID).Scan(&atlasInbox); err != nil {
		t.Fatalf("channel inbox row: %v", err)
	}
	var stamped, origin string
	if err := pool.QueryRow(ctx, `
		SELECT channel_id::text, origin_channel FROM agent_inbox WHERE id = $1
	`, atlasInbox).Scan(&stamped, &origin); err != nil {
		t.Fatalf("read inbox stamp: %v", err)
	}
	if stamped != channelID || origin != "dashboard" {
		t.Fatalf("inbox stamp=%q origin=%q; want %q/dashboard", stamped, origin, channelID)
	}

	// The agent's reply goes through mailbox.AppendOutbox (the same seam the
	// sidecar + monitor use) and must inherit channel_id from in_reply_to.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	inboxUUID := uuid.MustParse(atlasInbox)
	replyID, err := mailbox.AppendOutbox(ctx, tx, mailbox.OutboxMessage{
		AgentID:   "atlas",
		InReplyTo: &inboxUUID,
		Content:   []byte(`{"type":"text","text":"hi from atlas"}`),
	})
	if err != nil {
		t.Fatalf("append outbox: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	var replyChannel *string
	if err := pool.QueryRow(ctx, `
		SELECT channel_id::text FROM agent_outbox WHERE id = $1
	`, replyID).Scan(&replyChannel); err != nil {
		t.Fatalf("read reply stamp: %v", err)
	}
	if replyChannel == nil || *replyChannel != channelID {
		t.Fatalf("reply channel_id = %v; want %s", replyChannel, channelID)
	}

	// Channel timeline merges inbox + outbox with agent attribution. The one
	// operator post fans out to atlas+beta inbox rows but must render once.
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/channels/general-chat/timeline", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline = %d (%v); want 200", resp.StatusCode, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("timeline items = %v; want deduped inbox(1)+outbox(1)", items)
	}
	operatorPosts := 0
	foundReply := false
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		if it["kind"] == "inbox" && it["excerpt"] == "hello channel" {
			operatorPosts++
			if it["from_kind"] != "user" || it["from_id"] != "operator" {
				t.Fatalf("inbox attribution = %v/%v; want user/operator", it["from_kind"], it["from_id"])
			}
			if it["message_id"] == nil || it["message_id"] == "" {
				t.Fatalf("fan-out inbox row has no message_id: %v", it)
			}
		}
		if it["kind"] == "outbox" && it["excerpt"] == "hi from atlas" {
			foundReply = true
			if it["agent_handle"] != "atlas" {
				t.Fatalf("outbox attribution = %v; want atlas", it["agent_handle"])
			}
		}
	}
	if operatorPosts != 1 {
		t.Fatalf("operator message rendered %d times; want 1 across both agents: %v", operatorPosts, items)
	}
	if !foundReply {
		t.Fatalf("timeline missing agent reply: %v", items)
	}

	// An A2A row stamped into the channel is attributed to the sending agent,
	// not rendered as if the operator wrote it.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_inbox
			(agent_id, from_kind, from_id, origin_channel, external_msg_id,
			 content, status, channel_id)
		VALUES ('atlas', 'agent', 'beta', 'a2a', 'a2a-msg:atlas',
		        '{"type":"text","text":"a2a hello"}'::jsonb, 'pending', $1)
	`, channelID); err != nil {
		t.Fatalf("seed a2a inbox: %v", err)
	}
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/channels/general-chat/timeline", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline after a2a = %d (%v); want 200", resp.StatusCode, body)
	}
	items, _ = body["items"].([]any)
	foundA2A := false
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		if it["excerpt"] == "a2a hello" {
			foundA2A = true
			if it["from_kind"] != "agent" || it["from_id"] != "beta" {
				t.Fatalf("a2a attribution = %v/%v; want agent/beta", it["from_kind"], it["from_id"])
			}
		}
	}
	if !foundA2A {
		t.Fatalf("timeline missing a2a row: %v", items)
	}
}

// TestDashboardChannels_TelegramStaysUnstamped is the regression guard for
// Telegram topics: a reply to a Telegram-origin inbox row must keep
// channel_id NULL so relay/dispatcher behavior is unchanged.
func TestDashboardChannels_TelegramStaysUnstamped(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	var inboxID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO agent_inbox
			(agent_id, from_kind, origin_channel, origin_user_id, origin_thread_id,
			 origin_chat_id, content, status)
		VALUES ('atlas', 'user', 'telegram', 'u1', '100', -1001,
		        '{"type":"text","text":"from telegram"}'::jsonb, 'pending')
		RETURNING id::text
	`).Scan(&inboxID); err != nil {
		t.Fatalf("seed telegram inbox: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	inboxUUID := uuid.MustParse(inboxID)
	replyID, err := mailbox.AppendOutbox(ctx, tx, mailbox.OutboxMessage{
		AgentID:   "atlas",
		InReplyTo: &inboxUUID,
		Content:   []byte(`{"type":"text","text":"telegram reply"}`),
	})
	if err != nil {
		t.Fatalf("append outbox: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	var replyChannel *string
	if err := pool.QueryRow(ctx, `
		SELECT channel_id::text FROM agent_outbox WHERE id = $1
	`, replyID).Scan(&replyChannel); err != nil {
		t.Fatalf("read reply stamp: %v", err)
	}
	if replyChannel != nil {
		t.Fatalf("Telegram reply channel_id = %q; want NULL", *replyChannel)
	}
}

// TestDashboardChannels_TimelineReturnsNewest guards the chat-surface window:
// the timeline must take the latest N rows per direction, then render them
// oldest-first. A plain ASC LIMIT permanently stops at the oldest rows once a
// channel outgrows the window.
func TestDashboardChannels_TimelineReturnsNewest(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead, ScopeDashboardAct})

	var channelID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO channels (slug, name, kind)
		VALUES ('newest-window', 'Newest Window', 'channel')
		RETURNING id::text
	`).Scan(&channelID); err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	// Five rows per direction; a window of 3 must keep the newest three,
	// not the oldest three.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_inbox
			(agent_id, from_kind, origin_channel, content, status, enqueued_at, channel_id)
		SELECT 'atlas', 'user', 'dashboard',
		       jsonb_build_object('type', 'text', 'text', 'inbox ' || i),
		       'pending', NOW() + make_interval(secs => i), $1
		FROM generate_series(0, 4) AS i
	`, channelID); err != nil {
		t.Fatalf("seed inbox: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_outbox (agent_id, content, created_at, channel_id)
		SELECT 'atlas',
		       jsonb_build_object('type', 'text', 'text', 'outbox ' || i),
		       NOW() + make_interval(secs => i), $1
		FROM generate_series(0, 4) AS i
	`, channelID); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}

	resp, body := doJSON(t, http.MethodGet,
		srv.URL+"/api/channels/newest-window/timeline?limit=3", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET timeline = %d (%v); want 200", resp.StatusCode, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 6 {
		t.Fatalf("timeline items = %d (%v); want 6 (3 per direction)", len(items), items)
	}
	seen := map[string]bool{}
	var excerpts []string
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		excerpt, _ := it["excerpt"].(string)
		excerpts = append(excerpts, excerpt)
		seen[excerpt] = true
	}
	for _, old := range []string{"inbox 0", "inbox 1", "outbox 0", "outbox 1"} {
		if seen[old] {
			t.Fatalf("timeline kept stale row %q: %v", old, excerpts)
		}
	}
	for _, newest := range []string{"inbox 4", "outbox 4"} {
		if !seen[newest] {
			t.Fatalf("timeline missing newest row %q: %v", newest, excerpts)
		}
	}
	if excerpts[0] != "inbox 2" && excerpts[0] != "outbox 2" {
		t.Fatalf("timeline is not oldest-first within the window: %v", excerpts)
	}
}
