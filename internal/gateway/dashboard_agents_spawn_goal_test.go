package gateway

import (
	"context"
	"net/http"
	"testing"
)

// TestDashboardAgentSpawnGoal pins MAQ-498: an optional goal on POST /agents
// binds exactly one pending operator inbox row (visible on the agent timeline)
// while an omitted goal leaves the spawn unchanged.
func TestDashboardAgentSpawnGoal(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead, ScopeDashboardAct})

	t.Run("goal becomes the first pending inbox message", func(t *testing.T) {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/api/agents", token, map[string]any{
			"handle":        "goal-coder",
			"runner":        "claude",
			"model":         "claude-opus-4-7",
			"soul_template": "coder",
			"goal":          "  Ship the spawn goal binding  ",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("spawn with goal = %d (%v); want 201", resp.StatusCode, body)
		}

		var fromKind, originChannel, originUser, status, text string
		err := pool.QueryRow(context.Background(), `
			SELECT from_kind, origin_channel, COALESCE(origin_user_id, ''), status, content->>'text'
			FROM agent_inbox WHERE agent_id = 'goal-coder'
		`).Scan(&fromKind, &originChannel, &originUser, &status, &text)
		if err != nil {
			t.Fatalf("goal inbox row: %v", err)
		}
		if fromKind != "user" || originChannel != "dashboard" || originUser != "hermes" || status != "pending" {
			t.Fatalf("goal inbox row = %s/%s/%s/%s; want user/dashboard/hermes/pending", fromKind, originChannel, originUser, status)
		}
		if text != "Ship the spawn goal binding" {
			t.Fatalf("goal text = %q; want trimmed goal", text)
		}

		// The timeline read is what the dashboard renders after boot.
		resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/agents/goal-coder/timeline", token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("timeline = %d (%v); want 200", resp.StatusCode, body)
		}
		items, _ := body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("timeline items = %v; want one goal message", body["items"])
		}
		item := items[0].(map[string]any)
		if item["kind"] != "inbox" || item["excerpt"] != "Ship the spawn goal binding" {
			t.Fatalf("timeline item = %v; want inbox goal message", item)
		}
	})

	t.Run("omitted goal keeps an idle spawn", func(t *testing.T) {
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/api/agents", token, map[string]any{
			"handle":        "no-goal-coder",
			"runner":        "claude",
			"model":         "claude-opus-4-7",
			"soul_template": "coder",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("spawn without goal = %d (%v); want 201", resp.StatusCode, body)
		}
		var count int
		if err := pool.QueryRow(context.Background(),
			`SELECT COUNT(*)::int FROM agent_inbox WHERE agent_id = 'no-goal-coder'`).Scan(&count); err != nil {
			t.Fatalf("count inbox rows: %v", err)
		}
		if count != 0 {
			t.Fatalf("inbox rows without goal = %d; want 0", count)
		}
	})
}
