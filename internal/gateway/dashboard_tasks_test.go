package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// TestDashboardTaskRoutes_ScopesAndAudit pins the MAQ-445 dashboard task
// surface at the HTTP edge: reads use tasks:read, mutations use tasks:act
// (either dashboard family also works), decisions are journaled, and both
// successful calls and scope denials land in gateway_audit.
func TestDashboardTaskRoutes_ScopesAndAudit(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO tasks (id, title, body, status, metadata)
		VALUES ('task-oa', 'Task quick actions', 'body text', 'pending_approval',
		        '{"ticket_url":"https://linear.test/MAQ-445"}'::jsonb)
	`)
	var statusSince time.Time
	if err := pool.QueryRow(context.Background(), `SELECT status_since FROM tasks WHERE id='task-oa'`).Scan(&statusSince); err != nil {
		t.Fatalf("read status_since: %v", err)
	}
	episode := map[string]any{"expected_status": "pending_approval", "expected_status_since": iso(statusSince)}

	readToken, readClient, readSrv := harness(t, pool, []string{ScopeTasksRead})

	resp, body := doJSON(t, http.MethodGet, readSrv.URL+"/api/tasks/task-oa", readToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tasks/task-oa = %d (%v); want 200", resp.StatusCode, body)
	}
	task, _ := body["task"].(map[string]any)
	if task["status"] != "pending_approval" || task["title"] != "Task quick actions" {
		t.Fatalf("task payload = %v", task)
	}
	verbs := map[string]bool{}
	if raw, ok := body["actions"].([]any); ok {
		for _, a := range raw {
			if m, ok := a.(map[string]any); ok {
				if verb, _ := m["verb"].(string); verb != "" {
					verbs[verb] = true
				}
			}
		}
	}
	for _, want := range []string{pipeline.OperatorActionApprove, pipeline.OperatorActionSnooze} {
		if !verbs[want] {
			t.Errorf("task actions = %v; missing %q", verbs, want)
		}
	}
	// A pending_approval force only accepts the head; it cannot merge until
	// ready_to_merge, so the dashboard must not label it "Force merge".
	if verbs[pipeline.OperatorActionForceMerge] {
		t.Errorf("pending_approval actions = %v; force_merge is misleading here", verbs)
	}

	// A read-only task token cannot execute a verb; the denial is audited.
	resp, _ = doJSON(t, http.MethodPost, readSrv.URL+"/api/tasks/task-oa/actions/snooze", readToken, map[string]any{
		"expected_status": "pending_approval",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST action with tasks:read = %d; want 403", resp.StatusCode)
	}
	var denied int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*)::int FROM gateway_audit
		WHERE client_id = $1
		  AND action = 'POST /tasks/task-oa/actions/snooze'
		  AND error = 'scope_denied:tasks:act|dashboard:act'
	`, readClient).Scan(&denied); err != nil {
		t.Fatalf("scope-denied audit: %v", err)
	}
	if denied != 1 {
		t.Fatalf("scope-denied audits = %d, want 1", denied)
	}

	// A successful read is audited on the canonical path (alias stripped).
	var readAudits int
	if err := pool.QueryRow(context.Background(), `
		SELECT COUNT(*)::int FROM gateway_audit
		WHERE client_id = $1 AND action = 'GET /tasks/task-oa' AND ok
	`, readClient).Scan(&readAudits); err != nil {
		t.Fatalf("read audit: %v", err)
	}
	if readAudits != 1 {
		t.Fatalf("successful task reads audited = %d, want 1", readAudits)
	}

	actToken, actClient, actSrv := harnessNamed(t, pool, "hermes-act", []string{ScopeTasksAct})

	// The mutation scope is the inverse: act cannot read the task.
	resp, _ = doJSON(t, http.MethodGet, actSrv.URL+"/api/tasks/task-oa", actToken, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET task with tasks:act = %d; want 403", resp.StatusCode)
	}

	resp, body = doJSON(t, http.MethodPost, actSrv.URL+"/api/tasks/task-oa/actions/snooze", actToken, episode)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST snooze = %d (%v); want 200", resp.StatusCode, body)
	}
	result, _ := body["result"].(map[string]any)
	if result["result"] != "executed" || result["changed"] != true {
		t.Fatalf("snooze result = %v; want executed/changed", result)
	}

	// The decision log is visible on the next read with the gateway actor.
	resp, body = doJSON(t, http.MethodGet, readSrv.URL+"/api/tasks/task-oa", readToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET after snooze = %d (%v)", resp.StatusCode, body)
	}
	decisions, _ := body["decisions"].([]any)
	if len(decisions) != 1 {
		t.Fatalf("decisions = %v; want 1", decisions)
	}
	decision, _ := decisions[0].(map[string]any)
	if decision["verb"] != pipeline.OperatorActionSnooze || decision["source"] != "dashboard" || decision["actor"] != "hermes-act" {
		t.Fatalf("decision = %v; want snooze/dashboard/hermes-act", decision)
	}
	// The snooze defers the decision: the card keeps its data but the action
	// verbs disappear until the timestamp passes.
	task, _ = body["task"].(map[string]any)
	if task["snoozed_until"] == nil {
		t.Fatalf("task after snooze = %v; want snoozed_until", task)
	}
	if actions, ok := body["actions"].([]any); !ok || len(actions) != 0 {
		t.Fatalf("actions after snooze = %v; want none while deferred", body["actions"])
	}

	// Once the 24h window passes without a status transition the same read
	// must drop the expired badge and offer the verbs again; the old
	// timestamp lingering in the payload made the UI look deferred forever.
	mustExec(t, pool, `UPDATE tasks SET operator_snoozed_until = NOW() - INTERVAL '1 second' WHERE id='task-oa'`)
	resp, body = doJSON(t, http.MethodGet, readSrv.URL+"/api/tasks/task-oa", readToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET after snooze expiry = %d (%v)", resp.StatusCode, body)
	}
	task, _ = body["task"].(map[string]any)
	if task["snoozed_until"] != nil {
		t.Fatalf("task after snooze expiry = %v; want snoozed_until nil", task)
	}
	if actions, ok := body["actions"].([]any); !ok || len(actions) == 0 {
		t.Fatalf("actions after snooze expiry = %v; want the decision verbs back", body["actions"])
	}

	// Confirm-only force merge refuses an unconfirmed call (409) and the
	// refusal is audited as a failed action.
	resp, _ = doJSON(t, http.MethodPost, actSrv.URL+"/api/tasks/task-oa/force-merge", actToken, map[string]any{
		"expected_status": "pending_approval",
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("unconfirmed force-merge = %d; want 409", resp.StatusCode)
	}

	var actAudits, failedAudits int
	if err := pool.QueryRow(context.Background(), `
		SELECT
		  COUNT(*) FILTER (WHERE ok)::int,
		  COUNT(*) FILTER (WHERE NOT ok)::int
		FROM gateway_audit
		WHERE client_id = $1
	`, actClient).Scan(&actAudits, &failedAudits); err != nil {
		t.Fatalf("act audit counts: %v", err)
	}
	if actAudits != 1 || failedAudits != 2 {
		t.Fatalf("act audits ok=%d failed=%d; want ok=1 failed=2 (denied read + unconfirmed force)", actAudits, failedAudits)
	}
}

// TestDashboardTaskForceMergeUsesWiredDeps proves the gateway calls the
// injected daemon-style ForceApprove arm and reports the post-transition
// status instead of the pre-action changes_requested state.
func TestDashboardTaskForceMergeUsesWiredDeps(t *testing.T) {
	pool := setup(t)
	defer pool.Close()

	mustExec(t, pool, `
		INSERT INTO tasks (id, title, status)
		VALUES ('task-fm', 'Force merge me', 'changes_requested')
	`)
	var statusSince time.Time
	if err := pool.QueryRow(context.Background(), `SELECT status_since FROM tasks WHERE id='task-fm'`).Scan(&statusSince); err != nil {
		t.Fatalf("read status_since: %v", err)
	}

	called := false
	cfg := DefaultConfig("")
	cfg.OperatorActions = pipeline.OperatorActionDeps{
		ForceApprove: func(ctx context.Context, taskID, actor string) (bool, string, error) {
			called = true
			mustExec(t, pool, `UPDATE tasks SET status = 'ready_to_merge' WHERE id = $1`, taskID)
			return true, "ready_to_merge", nil
		},
	}

	token, _, err := CreateClient(context.Background(), pool, "tasks-force", []string{ScopeTasksAct})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	srv := httptest.NewServer(New(pool, cfg))
	defer srv.Close()

	resp, body := doJSON(t, http.MethodPost, srv.URL+"/api/tasks/task-fm/force-merge", token, map[string]any{
		"confirm":               true,
		"expected_status":       "changes_requested",
		"expected_status_since": iso(statusSince),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST force-merge = %d (%v); want 200", resp.StatusCode, body)
	}
	if !called {
		t.Fatal("injected ForceApprove dep was not called")
	}
	result, _ := body["result"].(map[string]any)
	msg, _ := result["message"].(string)
	if !strings.Contains(msg, "task is now ready_to_merge") {
		t.Fatalf("force-merge message = %q; want post-transition ready_to_merge", msg)
	}
	if result["changed"] != true || result["result"] != "executed" {
		t.Fatalf("force-merge result = %v; want executed/changed", result)
	}
}
