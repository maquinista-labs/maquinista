package gateway

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
			 TRUE, TRUE, TRUE, NOW() - INTERVAL '2 hours', NOW()),
			('id-snoozed', 'MAQ-445', 'Deferred decision', 'https://example.test/MAQ-445', 'In Review',
			 TRUE, FALSE, TRUE, NOW() - INTERVAL '1 hour', NOW());
		INSERT INTO tasks (id, title, status, operator_snoozed_until)
		VALUES ('task-snoozed', 'Deferred decision', 'pending_approval', NOW() + INTERVAL '24 hours');
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('id-snoozed', 'MAQ-445', 'team-maq', 'task-snoozed');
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
	// MAQ-445: a snoozed task is deferred out of the operator queue.
	if seen, ok := card["issue_key"].(string); ok && seen == "MAQ-445" {
		t.Fatalf("snoozed card leaked into operator queue: %v", cards)
	}
	labels, _ := card["labels"].([]any)
	if len(labels) != 2 || labels[0] != "operator" || labels[1] != "pipeline/heal" {
		t.Fatalf("labels = %v; want operator + pipeline/heal", card["labels"])
	}
}

// MAQ-477: the Needs-human pill and the Operator page it deep-links to must
// render the same rows. Seed one open operator card that never became a queue
// row plus one queue row: the pill is 2 and the page shows exactly 2 rows.
func TestDashboardNeedsHumanPillMatchesOperatorRows(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO operator_cards (kind, dedup_key, agent_id, issue_id, status)
		VALUES ('first_token_stall', 'stalled-agent', 'stalled-agent', NULL, 'open')
	`)
	mustExec(t, pool, `
		INSERT INTO operator_queue_state
			(issue_id, issue_key, title, url, board_state,
			 operator_label, active, queued_at, last_seen_at)
		VALUES ('queue-card-477', 'MAQ-477', 'Ship the reconciliation',
		        'https://example.test/MAQ-477', 'Todo',
		        TRUE, TRUE, NOW() - INTERVAL '1 hour', NOW())
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})
	resp, fleet := doJSON(t, http.MethodGet, srv.URL+"/api/fleet", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/fleet = %d (%v); want 200", resp.StatusCode, fleet)
	}
	pill, _ := fleet["needs_human"].(float64)

	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/operator", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/operator = %d (%v); want 200", resp.StatusCode, body)
	}
	cards, ok := body["cards"].([]any)
	if !ok {
		t.Fatalf("cards = %v; want an array", body["cards"])
	}
	if int(pill) != len(cards) || len(cards) != 2 {
		t.Fatalf("pill = %v, operator rows = %d (cards %v); want both 2", pill, len(cards), cards)
	}
	sources := map[string]bool{}
	for _, raw := range cards {
		card, _ := raw.(map[string]any)
		sources[fmt.Sprint(card["source"])] = true
	}
	if !sources["card"] || !sources["queue"] {
		t.Fatalf("operator sources = %v; want card + queue legs", sources)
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
	resp, body = doJSON(t, http.MethodGet, readSrv.URL+"/dashboard/fleet", readToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard/fleet = %d (%v); want 200", resp.StatusCode, body)
	}
	if _, ok := body["running"]; !ok {
		t.Fatalf("fleet-pulse payload missing running: %v", body)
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

// TestDashboardFleetPulse pins ADR-0029 D1: /fleet returns exactly the five
// work-state counts, with no cost/token aggregates in the payload. /kpis
// stays on the pre-ADR-0029 cost shape until OS-3 switches the UI.
func TestDashboardFleetPulse(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	// Baseline: the migration seeds synthetic notifiers; make every agent
	// non-live, then seed a live row. beta is a VM whose run dir holds a
	// hibernation snapshot: it keeps a live status in the agents row but has
	// no FC process, so it must not count as running (ADR-0029 D1).
	mustExec(t, pool, `UPDATE agents SET status = 'stopped'`)
	mustExec(t, pool, `UPDATE agents SET status = 'running' WHERE id = 'atlas'`)
	mustExec(t, pool, `UPDATE agents SET status = 'running', runner_type = 'vm', tmux_window = '', instance_ref = 'firecracker:beta' WHERE id = 'beta'`)
	runDir := t.TempDir()
	t.Setenv("MAQUINISTA_SANDBOX_RUN_DIR", runDir)
	if err := os.MkdirAll(filepath.Join(runDir, "beta"), 0o755); err != nil {
		t.Fatalf("mkdir hibernated run dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "beta", "snapshot_vmstate"), []byte("snapshot"), 0o644); err != nil {
		t.Fatalf("write hibernation snapshot marker: %v", err)
	}

	mustExec(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES
			('parked', 'parked', 'pending_approval'),
			('reviewing', 'reviewing', 'review'),
			('merging', 'merging', 'ready_to_merge'),
			('infra-stop', 'infra-stop', 'failed'),
			('failed-plain', 'failed-plain', 'failed'),
			('failed-old', 'failed-old', 'failed'),
			('silent', 'silent', 'done'),
			('retired', 'retired', 'done')
	`)
	mustExec(t, pool, `UPDATE tasks SET status_since = NOW() - INTERVAL '2 days' WHERE id = 'failed-old'`)
	mustExec(t, pool, `UPDATE tasks SET metadata = '{"stop_reason":"infra"}'::jsonb WHERE id = 'infra-stop'`)

	mustExec(t, pool, `
		INSERT INTO operator_cards (kind, dedup_key, agent_id, issue_id, status) VALUES
			('doctor_unregistered_session', 'atlas', 'atlas', NULL, 'open'),
			('doctor_unregistered_session', 'beta', 'beta', NULL, 'open'),
			('doctor_unregistered_session', 'issue-queue', 'atlas', 'queue-card', 'open'),
			('doctor_unregistered_session', 'old', 'atlas', NULL, 'resolved')
	`)
	mustExec(t, pool, `
		INSERT INTO operator_queue_state
			(issue_id, issue_key, title, url, board_state, operator_label, active)
		VALUES ('queue-card', 'MAQ-1', 'gate', 'https://example.test/MAQ-1', 'Todo', TRUE, TRUE)
	`)
	// The parked task, the non-null issue operator card and the operator-queue
	// row are the same ticket: the fleet pulse must count one human decision,
	// not three.
	mustExec(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id)
		VALUES ('queue-card', 'MAQ-1', 'team-1', 'parked')
	`)
	// The infra stop writes a failed task transition AND a watchdog retire
	// observation; failed_24h must count that single event once. The silent
	// success retirement is still a watchdog retirement (ADR-0029 D1), and a
	// plain failed task has no watchdog cover so its own transition counts.
	mustExec(t, pool, `
		INSERT INTO task_context (task_id, kind, content, created_at) VALUES
			('infra-stop', 'observation', 'watchdog: fixer frozen (round 1) — auto-retired', NOW()),
			('silent', 'observation', 'watchdog: reviewer turn-ended without a verdict (round 1) — silent success; auto-retired', NOW()),
			('retired', 'observation', 'watchdog: reviewer frozen (round 1) — auto-retired', NOW()),
			('retired', 'observation', 'watchdog: reviewer frozen (round 1) — old', NOW() - INTERVAL '2 days')
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})
	for _, path := range []string{"/api/fleet", "/dashboard/fleet"} {
		resp, body := doJSON(t, http.MethodGet, srv.URL+path, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d (%v); want 200", path, resp.StatusCode, body)
		}
		want := map[string]float64{
			"running":     1, // atlas only; beta holds a hibernation snapshot
			"needs_human": 3, // parked task/queue/card ticket deduped + 2 open doctor cards
			"in_review":   1,
			"merge_queue": 1,
			"failed_24h":  4, // plain failed task + infra/silent/retired watchdog retirements
		}
		for field, n := range want {
			if got, _ := body[field].(float64); got != n {
				t.Errorf("%s: %s = %v; want %v (body %v)", path, field, body[field], n, body)
			}
		}
		for _, retired := range []string{
			"active_agents", "total_agents", "messages", "tokens_today",
			"cost_today_cents", "cost_month_projected_cents", "cost_by_model",
		} {
			if _, ok := body[retired]; ok {
				t.Errorf("%s: payload still carries retired field %q: %v", path, retired, body)
			}
		}
	}

	// Legacy /kpis keeps the old cost shape for the one-release UI overlap.
	for _, path := range []string{"/api/kpis", "/dashboard/kpis"} {
		resp, body := doJSON(t, http.MethodGet, srv.URL+path, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d (%v); want 200", path, resp.StatusCode, body)
		}
		for _, field := range []string{
			"active_agents", "total_agents", "messages", "tokens_today",
			"cost_today_cents", "cost_month_projected_cents", "cost_by_model",
		} {
			if _, ok := body[field]; !ok {
				t.Errorf("%s: legacy payload missing %q: %v", path, field, body)
			}
		}
		if _, ok := body["running"]; ok {
			t.Errorf("%s: legacy payload unexpectedly carries fleet field running: %v", path, body)
		}
	}

	var audits int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)::int FROM gateway_audit WHERE action = 'GET /fleet' AND ok
	`).Scan(&audits); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	if audits != 2 {
		t.Fatalf("GET /api/fleet + /dashboard/fleet wrote %d successful audit rows; want 2", audits)
	}
}
