package gateway

import (
	"context"
	"net/http"
	"testing"
)

// TestDashboardTranscripts pins the ADR-0032 read path: list metadata without
// content, fetch one version's raw JSONL scoped by agent, and 404 for a
// transcript id under the wrong agent.
func TestDashboardTranscripts(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	ctx := context.Background()

	raw := `{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}` + "\n"
	var id string
	if err := pool.QueryRow(ctx, `
		INSERT INTO transcripts (agent_id, task_id, runner, round, path, byte_size, sha256, content, capture_reason)
		VALUES ('atlas', 'task-1', 'pi', 2, '/run/atlas/transcript/s.jsonl', $1, $2, $3, 'stop')
		RETURNING id::text
	`, int64(len(raw)), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", []byte(raw)).Scan(&id); err != nil {
		t.Fatalf("seed transcript: %v", err)
	}

	token, _, srv := harness(t, pool, []string{ScopeDashboardRead})

	resp, body := doJSON(t, http.MethodGet, srv.URL+"/api/agents/atlas/transcripts", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d (%v)", resp.StatusCode, body)
	}
	rows, _ := body["transcripts"].([]any)
	if len(rows) != 1 {
		t.Fatalf("transcripts = %v; want one", body["transcripts"])
	}
	row, _ := rows[0].(map[string]any)
	if row["capture_reason"] != "stop" || row["runner"] != "pi" || row["byte_size"] != float64(len(raw)) {
		t.Fatalf("list row = %v", row)
	}
	if _, hasContent := row["content"]; hasContent {
		t.Fatal("list must not carry content")
	}

	// R1: the list is bounded and paged. Seed two more versions and ask for
	// one per page; the first page must report has_more without leaking the
	// second row.
	for i := 0; i < 2; i++ {
		if _, err := pool.Exec(ctx, `
			INSERT INTO transcripts (agent_id, runner, path, byte_size, sha256, content, capture_reason)
			VALUES ('atlas', 'pi', $1, 1, $2, 'x', 'stop')
		`, "/run/atlas/transcript/p"+string(rune('a'+i))+".jsonl", "sha"+string(rune('a'+i))); err != nil {
			t.Fatalf("seed extra transcript: %v", err)
		}
	}
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/agents/atlas/transcripts?limit=1", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("paged list = %d (%v)", resp.StatusCode, body)
	}
	paged, _ := body["transcripts"].([]any)
	if len(paged) != 1 || body["has_more"] != true || body["limit"] != float64(1) {
		t.Fatalf("paged list = %v; want one row, has_more=true", body)
	}
	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/agents/atlas/transcripts?limit=1&offset=1", token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("offset list = %d (%v)", resp.StatusCode, body)
	}
	paged, _ = body["transcripts"].([]any)
	if len(paged) != 1 || body["offset"] != float64(1) {
		t.Fatalf("offset list = %v; want one row at offset 1", body)
	}

	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/agents/atlas/transcripts/"+id, token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("content = %d (%v)", resp.StatusCode, body)
	}
	if body["content"] != raw {
		t.Fatalf("content = %q; want %q", body["content"], raw)
	}

	resp, body = doJSON(t, http.MethodGet, srv.URL+"/api/agents/beta/transcripts/"+id, token, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong agent = %d (%v); want 404", resp.StatusCode, body)
	}

	deniedToken, _, deniedSrv := harness(t, pool, []string{ScopeInboxWrite})
	resp, _ = doJSON(t, http.MethodGet, deniedSrv.URL+"/api/agents/atlas/transcripts", deniedToken, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("scope denial = %d; want 403", resp.StatusCode)
	}
}
