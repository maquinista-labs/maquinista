package gateway

import (
	"context"
	"net/http"
	"testing"
)

// TestDashboardRoutes_ReadActAndAudit pins the MAQ-87 contract at the HTTP
// edge: the dashboard routes exist (both /api aliases and canonical paths),
// reads require dashboard:read, mutations require dashboard:act, and every
// call lands exactly one gateway_audit row.
func TestDashboardOperatorQueue(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO operator_queue_state
			(issue_id, issue_key, title, url, board_state,
			 operator_label, pipeline_label, active, queued_at, last_seen_at)
		VALUES
			('id-1', 'MAQ-1', 'Review this', 'https://example.test/MAQ-1', 'In Review',
			 TRUE, TRUE, TRUE, NOW() - INTERVAL '2 hours', NOW())
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})
	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/operator", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/operator = %d (%v); want 200", resp.StatusCode, body)
	}
	cards, ok := body["cards"].([]any)
	if !ok || len(cards) != 1 {
		t.Fatalf("cards = %v; want one operator card", body["cards"])
	}
	card, _ := cards[0].(map[string]any)
	if card["issue_key"] != "MAQ-1" || card["last_event"] != "queue-entry" {
		t.Fatalf("card = %v; want MAQ-1/queue-entry", card)
	}
	labels, _ := card["labels"].([]any)
	if len(labels) != 2 || labels[0] != "operator" || labels[1] != "pipeline/heal" {
		t.Fatalf("labels = %v; want operator + pipeline/heal", card["labels"])
	}
}

func TestDashboardRoutes_ReadActAndAudit(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	readToken, readClient, readSrv := harness(t, pool, []string{ScopeDashboardRead})

	// GET /api/agents — the router strips /api; the gateway also accepts the
	// browser alias directly. Both must return the fleet.
	resp, body := doJSON(t, http.MethodGet, readSrv.URL+"/api/agents", readToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/agents = %d (%v); want 200", resp.StatusCode, body)
	}
	agents, ok := body["agents"].([]any)
	if !ok {
		t.Fatalf("agents payload = %v; want an agents array", body)
	}
	// Migrations seed synthetic notifier agents, so assert the fixture agents
	// are present rather than pinning the fleet to exactly two rows.
	seen := map[string]bool{}
	for _, raw := range agents {
		row, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := row["id"].(string); id != "" {
			seen[id] = true
		}
	}
	for _, want := range []string{"atlas", "beta"} {
		if !seen[want] {
			t.Fatalf("agents payload = %v; missing seeded agent %q", body, want)
		}
	}

	// /dashboard/* is the explicit UI alias for the same canonical surface.
	resp, body = doJSON(t, http.MethodGet, readSrv.URL+"/dashboard/kpis", readToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard/kpis = %d (%v); want 200", resp.StatusCode, body)
	}
	if _, ok := body["active_agents"]; !ok {
		t.Fatalf("KPI payload missing active_agents: %v", body)
	}

	// Reads cannot mutate.
	resp, _ = doJSON(t, http.MethodPost, readSrv.URL+"/api/agents/atlas/kill", readToken, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST kill with dashboard:read = %d; want 403", resp.StatusCode)
	}

	// Exactly one audit row for the alias-normalized read; the action carries
	// the canonical path, not /api/agents.
	var audits int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)::int FROM gateway_audit
		WHERE client_id = $1 AND action = 'GET /agents'
	`, readClient).Scan(&audits); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	if audits != 1 {
		t.Fatalf("GET /api/agents wrote %d audit rows; want 1", audits)
	}
	var okRow bool
	if err := pool.QueryRow(ctx, `
		SELECT ok FROM gateway_audit
		WHERE client_id = $1 AND action = 'GET /agents'
		ORDER BY at DESC LIMIT 1
	`, readClient).Scan(&okRow); err != nil {
		t.Fatalf("audit read: %v", err)
	}
	if !okRow {
		t.Fatal("successful dashboard read audited as failed")
	}

	// The mutation scope is the inverse: act can kill but cannot read.
	actToken, actClient, actSrv := harness(t, pool, []string{ScopeDashboardAct})
	resp, body = doJSON(t, http.MethodPost, actSrv.URL+"/api/agents/atlas/kill", actToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST kill with dashboard:act = %d (%v); want 200", resp.StatusCode, body)
	}
	resp, _ = doJSON(t, http.MethodGet, actSrv.URL+"/api/agents", actToken, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /api/agents with dashboard:act = %d; want 403", resp.StatusCode)
	}
	var stopRequested bool
	if err := pool.QueryRow(ctx,
		`SELECT stop_requested FROM agents WHERE id = 'atlas'`).Scan(&stopRequested); err != nil {
		t.Fatalf("read stop_requested: %v", err)
	}
	if !stopRequested {
		t.Fatal("kill did not set stop_requested")
	}
	var actAudits int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)::int FROM gateway_audit
		WHERE client_id = $1 AND action = 'POST /agents/atlas/kill' AND ok
	`, actClient).Scan(&actAudits); err != nil {
		t.Fatalf("act audit count: %v", err)
	}
	if actAudits != 1 {
		t.Fatalf("kill wrote %d successful audit rows; want 1", actAudits)
	}
}
