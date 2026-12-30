package gateway

import (
	"net/http"
	"net/url"
	"testing"
)

// TestDashboardAgentsPagedFilteredSearch pins the ADR-0029 / MAQ-457 list
// contract: keyset paging over (last_seen, id), filtered total, state/role
// filters and handle search composing in one read.
func TestDashboardAgentsPagedFilteredSearch(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role, status, last_seen) VALUES
			('zz-impl-1', 's', 'w', 'implementer-zz1', 'implementer', 'running', NOW()),
			('zz-impl-2', 's', 'w', 'implementer-zz2', 'implementer', 'running', NOW() - INTERVAL '1 minute'),
			('zz-rev-1',  's', 'w', 'reviewer-zz1',    'reviewer',    'idle',    NOW() - INTERVAL '2 minutes'),
			('zz-fix-1',  's', 'w', 'fixer-zz1',       'fixer',       'dead',    NOW() - INTERVAL '3 minutes'),
			('zz-oth-1',  's', 'w', 'atlas-zz',        'user',        'stopped', NOW() - INTERVAL '4 minutes'),
			('zz-arch-1', 's', 'w', 'reviewer-zzarch', 'reviewer',    'archived', NOW() - INTERVAL '5 minutes')
	`)
	mustExec(t, pool, `
		INSERT INTO agent_outbox (agent_id, content) VALUES
			('zz-impl-1', '{"text":"page one message"}'),
			('zz-arch-1', '{"text":"archived message"}')
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		u := srv.URL + "/api/agents?q=zz&limit=2"
		if cursor != "" {
			u += "&cursor=" + url.QueryEscape(cursor)
		}
		resp, body := doJSON(t, http.MethodGet, u, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page %d: %d %v", pages+1, resp.StatusCode, body)
		}
		pages++
		if total, _ := body["total"].(float64); total != 5 {
			t.Fatalf("page %d total = %v; want 5 (archived excluded by default)", pages, body["total"])
		}
		for _, raw := range body["agents"].([]any) {
			id := raw.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate agent %s across pages", id)
			}
			seen[id] = true
		}
		cursor, _ = body["next_cursor"].(string)
		if cursor == "" {
			break
		}
		if pages > 10 {
			t.Fatal("pagination does not terminate")
		}
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("paged %d agents in %d pages; want 5 in 3", len(seen), pages)
	}

	cases := []struct {
		query string
		total float64
		id    string
	}{
		{"q=zz&state=idle", 1, "zz-rev-1"},
		{"q=zz&state=failed", 1, "zz-fix-1"},
		{"q=zz&state=archived", 1, "zz-arch-1"},
		{"q=zz&role=implementer", 2, ""},
		{"q=zz&role=reviewer", 1, "zz-rev-1"},
		{"q=zz&role=reviewer&state=archived", 1, "zz-arch-1"},
		{"q=zz&role=other", 1, "zz-oth-1"},
	}
	for _, tc := range cases {
		resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents?"+tc.query, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", tc.query, resp.StatusCode, body)
		}
		if got, _ := body["total"].(float64); got != tc.total {
			t.Fatalf("%s: total = %v; want %v", tc.query, body["total"], tc.total)
		}
		if tc.id != "" {
			agents := body["agents"].([]any)
			if len(agents) != 1 || agents[0].(map[string]any)["id"] != tc.id {
				t.Fatalf("%s: agents = %v; want %s", tc.query, body["agents"], tc.id)
			}
		}
	}

	// The last-message excerpt is attached to the page row that has one.
	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents?q=zz&state=running", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("running filter: %d %v", resp.StatusCode, body)
	}
	agents := body["agents"].([]any)
	if len(agents) != 2 {
		t.Fatalf("running rows = %v; want 2", body["agents"])
	}
	if agents[0].(map[string]any)["last_outbox_excerpt"] != "page one message" {
		t.Fatalf("last_outbox_excerpt = %v", agents[0].(map[string]any)["last_outbox_excerpt"])
	}
}

// TestDashboardAgentsSearchByIdentifier broadens ADR-0029 D2's handle search
// to the identifiers an operator actually sees on a card: the stable agent id,
// the task id, and the ticket key (e.g. MAQ-499). The task legs must compose
// with the other filters without duplicating a row in the page or the count.
func TestDashboardAgentsSearchByIdentifier(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO tasks (id, title, status, metadata) VALUES
			('zz-search-task', 'identifier search task', 'review', '{"issue_key":"MAQ-777"}'::jsonb)
	`)
	mustExec(t, pool, `
		INSERT INTO agents
			(id, tmux_session, tmux_window, task_id, handle, role, status, last_seen)
		VALUES
			('zz-id-only',      's', 'w', NULL,             'worker-one',   'implementer', 'running', NOW()),
			('plain-handle',    's', 'w', NULL,             'zz-handle',    'implementer', 'running', NOW() - INTERVAL '1 minute'),
			('zz-task-leg',     's', 'w', 'zz-search-task', 'worker-two',   'reviewer',    'running', NOW() - INTERVAL '2 minutes')
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	cases := []struct {
		query string
		id    string
	}{
		{"q=zz-id-only", "zz-id-only"},
		{"q=zz-id-only&state=running", "zz-id-only"},
		{"q=zz-handle", "plain-handle"},
		{"q=zz-search-task", "zz-task-leg"},
		{"q=MAQ-777", "zz-task-leg"},
	}
	for _, tc := range cases {
		resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents?"+tc.query, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", tc.query, resp.StatusCode, body)
		}
		if total, _ := body["total"].(float64); total != 1 {
			t.Fatalf("%s: total = %v; want 1", tc.query, body["total"])
		}
		agents := body["agents"].([]any)
		if len(agents) != 1 || agents[0].(map[string]any)["id"] != tc.id {
			t.Fatalf("%s: agents = %v; want %s", tc.query, body["agents"], tc.id)
		}
	}
}

// TestDashboardAgentsPaginationBoundaries pins bounded page size and the
// keyset tail (including NULL last_seen, which sorts last): a max-clamped
// limit still walks every row exactly once and stops without a cursor.
func TestDashboardAgentsPaginationBoundaries(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role, status, last_seen)
		SELECT 'pp-' || g, 's', 'w', 'pp-' || g, 'implementer', 'running',
		       CASE WHEN g <= 2 THEN NULL ELSE NOW() - (g || ' seconds')::interval END
		FROM generate_series(1, 103) g
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		u := srv.URL + "/api/agents?q=pp&limit=999"
		if cursor != "" {
			u += "&cursor=" + url.QueryEscape(cursor)
		}
		resp, body := doJSON(t, http.MethodGet, u, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page %d: %d %v", pages+1, resp.StatusCode, body)
		}
		pages++
		if total, _ := body["total"].(float64); total != 103 {
			t.Fatalf("page %d total = %v; want 103", pages, body["total"])
		}
		agents := body["agents"].([]any)
		if len(agents) > 100 {
			t.Fatalf("page %d returned %d agents; limit must clamp to 100", pages, len(agents))
		}
		for _, raw := range agents {
			id := raw.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate agent %s across pages", id)
			}
			seen[id] = true
		}
		cursor, _ = body["next_cursor"].(string)
		if cursor == "" {
			break
		}
		if pages > 5 {
			t.Fatal("pagination does not terminate")
		}
	}
	if len(seen) != 103 || pages != 2 {
		t.Fatalf("paged %d agents in %d pages; want 103 in 2", len(seen), pages)
	}
}

// TestDashboardAgentsSeenSince keeps the OS-4 default view bounded: the UI
// sends seen_since=7d so week-old terminated sessions do not sit on page 1,
// while a search/filter can still reach them without a time window.
func TestDashboardAgentsSeenSince(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role, status, last_seen) VALUES
			('zz-fresh', 's', 'w', 'zz-fresh', 'implementer', 'running', NOW()),
			('zz-old',   's', 'w', 'zz-old',    'reviewer',    'stopped', NOW() - INTERVAL '30 days')
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents?q=zz&seen_since=7d", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seen_since: %d %v", resp.StatusCode, body)
	}
	if total, _ := body["total"].(float64); total != 1 {
		t.Fatalf("seen_since total = %v; want 1", body["total"])
	}
	agents := body["agents"].([]any)
	if len(agents) != 1 || agents[0].(map[string]any)["id"] != "zz-fresh" {
		t.Fatalf("seen_since agents = %v; want zz-fresh", body["agents"])
	}

	// Searching for the terminated handle deliberately drops the window.
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/agents?q=zz-old", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search: %d %v", resp.StatusCode, body)
	}
	agents = body["agents"].([]any)
	if len(agents) != 1 || agents[0].(map[string]any)["id"] != "zz-old" {
		t.Fatalf("search agents = %v; want zz-old", body["agents"])
	}
}

// TestDashboardAgentsTaskStatusFilter pins the Fleet Pulse deep-link contract:
// In review / Merge queue tiles pass task_status=review|ready_to_merge and the
// agents list narrows through agents.task_id instead of ignoring the query.
func TestDashboardAgentsTaskStatusFilter(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES
			('zz-rev-task',   'review task', 'review'),
			('zz-merge-task', 'merge task',  'ready_to_merge'),
			('zz-done-task',  'done task',   'done')
	`)
	mustExec(t, pool, `
		INSERT INTO agents
			(id, tmux_session, tmux_window, task_id, handle, role, status, last_seen)
		VALUES
			('zz-rev-agent',   's', 'w', 'zz-rev-task',   'reviewer-zz1',   'reviewer', 'running', NOW()),
			('zz-merge-agent', 's', 'w', 'zz-merge-task', 'merger-zz1',     'merger',   'running', NOW() - INTERVAL '1 minute'),
			('zz-done-agent',  's', 'w', 'zz-done-task',  'implementer-zz1','implementer','running', NOW() - INTERVAL '2 minutes'),
			('zz-no-task',     's', 'w', NULL,            'atlas-zz',       'user',     'running', NOW() - INTERVAL '3 minutes')
	`)

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	cases := []struct {
		query string
		total float64
		ids   []string
	}{
		{"q=zz&task_status=review", 1, []string{"zz-rev-agent"}},
		{"q=zz&task_status=ready_to_merge", 1, []string{"zz-merge-agent"}},
		{"q=zz&task_status=review,ready_to_merge", 2, []string{"zz-rev-agent", "zz-merge-agent"}},
		{"q=zz&task_status=done", 1, []string{"zz-done-agent"}},
		{"q=zz&task_status=does_not_exist", 0, nil},
	}
	for _, tc := range cases {
		resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents?"+tc.query, token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", tc.query, resp.StatusCode, body)
		}
		if got, _ := body["total"].(float64); got != tc.total {
			t.Fatalf("%s: total = %v; want %v", tc.query, body["total"], tc.total)
		}
		seen := map[string]bool{}
		for _, raw := range body["agents"].([]any) {
			seen[raw.(map[string]any)["id"].(string)] = true
		}
		for _, id := range tc.ids {
			if !seen[id] {
				t.Fatalf("%s: agents = %v; want %s", tc.query, body["agents"], id)
			}
		}
		if len(seen) != len(tc.ids) {
			t.Fatalf("%s: agents = %v; want %v", tc.query, body["agents"], tc.ids)
		}
	}
}
