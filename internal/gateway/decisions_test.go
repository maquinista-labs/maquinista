package gateway

// MAQ-433: the decision surface must enforce decisions:write, route into the
// existing pipeline transition arms, and audit both successes and denials.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
)

func TestDecision_RequiresScope(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	token, _, srv := harness(t, pool, []string{ScopeInboxWrite})

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/decision", token, map[string]any{
		"task_id": "t-x", "verb": "approve",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("decision without decisions:write: %d, want 403", resp.StatusCode)
	}
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM gateway_audit WHERE error = 'scope_denied:decisions:write'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("scope denial audited %d times (err %v), want 1", n, err)
	}
}

func TestDecision_Verbs(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	token, _, srv := harness(t, pool, []string{ScopeDecisionsWrite})

	cases := []struct {
		name, verb, want string
	}{
		{"approve", "approve", "ready_to_merge"},
		{"resume", "resume", "ready"},
		{"reject", "reject", "rejected"},
		{"cancel", "cancel", "rejected"},
	}
	for i, tc := range cases {
		taskID := fmt.Sprintf("gate-decision-%d", i)
		mustExec(t, pool, `
			INSERT INTO tasks (id, title, status) VALUES ($1, 'parked', 'pending_approval')
		`, taskID)
		resp, body := doJSON(t, http.MethodPost, srv.URL+"/decision", token, map[string]any{
			"task_id": taskID,
			"verb":    tc.verb,
			"reason":  "test decision",
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d (%v)", tc.name, resp.StatusCode, body)
		}
		if body["task_id"] != taskID || body["verb"] != tc.verb || body["status"] != tc.want {
			t.Fatalf("%s: body %v, want task_id=%s verb=%s status=%s", tc.name, body, taskID, tc.verb, tc.want)
		}
		var status string
		if err := pool.QueryRow(context.Background(), `SELECT status FROM tasks WHERE id = $1`, taskID).Scan(&status); err != nil || status != tc.want {
			t.Fatalf("%s: task status %q (err %v), want %q", tc.name, status, err, tc.want)
		}
		var audit int
		if err := pool.QueryRow(context.Background(),
			`SELECT count(*) FROM gateway_audit WHERE action = 'POST /decision' AND subject->>'task_id' = $1 AND ok`,
			taskID).Scan(&audit); err != nil || audit != 1 {
			t.Fatalf("%s: audit rows %d (err %v), want 1", tc.name, audit, err)
		}
	}
}

func TestDecision_PathVerbAndUnknownTask(t *testing.T) {
	pool := setup(t)
	defer pool.Close()
	token, _, srv := harness(t, pool, []string{ScopeDecisionsWrite})

	mustExec(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES ('gate-path', 'parked', 'pending_approval')
	`)
	resp, body := doJSON(t, http.MethodPost, srv.URL+"/tasks/gate-path/approve", token, nil)
	if resp.StatusCode != http.StatusOK || body["status"] != "ready_to_merge" {
		t.Fatalf("path verb: %d %v", resp.StatusCode, body)
	}

	resp, _ = doJSON(t, http.MethodPost, srv.URL+"/decision", token, map[string]any{
		"task_id": "does-not-exist", "verb": "approve",
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown task: %d, want 404", resp.StatusCode)
	}
}
