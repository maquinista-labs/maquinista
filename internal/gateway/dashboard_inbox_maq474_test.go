package gateway

import (
	"net/http"
	"testing"
)

// TestDashboardInboxBadgeMatchesFeed pins MAQ-474: the bottom-nav badge
// (/inbox/count) and /inbox list the same external-signal dataset, while the
// agent-mail backlog moves to /fleet's agent_mail_count.
func TestDashboardInboxBadgeMatchesFeed(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO agent_inbox (agent_id, from_kind, origin_channel, content, status) VALUES
			('atlas', 'webhook',   'webhook',   '{"text":"hook pending"}',    'pending'),
			('atlas', 'scheduled', 'scheduled', '{"text":"cron processing"}', 'processing'),
			('beta',  'webhook',   'webhook',   '{"text":"hook failed"}',     'failed'),
			('beta',  'scheduled', 'scheduled', '{"text":"cron dead"}',       'dead'),
			('atlas', 'webhook',   'webhook',   '{"text":"hook processed"}',  'processed'),
			('atlas', 'user',      'dashboard', '{"text":"user pending"}',    'pending'),
			('beta',  'agent',     'a2a',       '{"text":"agent pending"}',   'pending'),
			('atlas', 'system',    'system',    '{"text":"system pending"}',  'pending')
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/inbox/count", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/inbox/count = %d (%v); want 200", resp.StatusCode, body)
	}
	count, _ := body["count"].(float64)
	if count != 4 {
		t.Fatalf("badge count = %v; want 4 actionable external signals", body["count"])
	}

	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/inbox", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/inbox = %d (%v); want 200", resp.StatusCode, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != int(count) {
		t.Fatalf("/inbox items = %d; badge = %v; must match", len(items), count)
	}
	for _, raw := range items {
		row := raw.(map[string]any)
		if row["status"] == "processed" {
			t.Fatalf("processed external row leaked into default /inbox: %v", row)
		}
		kind, _ := row["from_kind"].(string)
		if kind == "user" || kind == "agent" || kind == "system" {
			t.Fatalf("internal kind %q leaked into /inbox: %v", kind, row)
		}
	}

	// Explicit status history remains available for trigger flows.
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/inbox?status=processed", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/inbox?status=processed = %d (%v); want 200", resp.StatusCode, body)
	}
	history, _ := body["items"].([]any)
	if len(history) != 1 {
		t.Fatalf("processed history items = %d; want 1", len(history))
	}

	// Agent mail = every pending+processing row across all kinds (5 here),
	// not the external actionable count above.
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/fleet", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/fleet = %d (%v); want 200", resp.StatusCode, body)
	}
	mail, _ := body["agent_mail_count"].(float64)
	if mail != 5 {
		t.Fatalf("agent_mail_count = %v; want 5 pending+processing rows", body["agent_mail_count"])
	}
}
