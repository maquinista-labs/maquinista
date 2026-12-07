package pipeline

// Heal-card filing tests (ADR-0017 §1, ADR-0018 D5, MAQ-221): the Linear
// surface that turns a doctor finding into a machine-claimable card —
// `heal` label, Todo placement, a card priority, Done closure. The stub
// serves canned GraphQL responses in order; every assertion reads what the
// transport actually sent.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// seqLinear serves one canned response per request, in order, recording
// each query + variables. A request past the script fails the test —
// silent extra roundtrips are contract drift.
func seqLinear(t *testing.T, responses []string, queries *[]string, vars *[]map[string]any) *LinearClient {
	t.Helper()
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if i >= len(responses) {
			t.Errorf("unexpected request #%d (script has %d responses)", i+1, len(responses))
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		*queries = append(*queries, body.Query)
		*vars = append(*vars, body.Variables)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responses[i]))
		i++
	}))
	t.Cleanup(srv.Close)
	return &LinearClient{HTTPClient: srv.Client(), APIURL: srv.URL, APIKey: "k"}
}

func TestFileHealCard_LabelExists_TodoState(t *testing.T) {
	var queries []string
	var vars []map[string]any
	c := seqLinear(t, []string{
		// issueLabels: team-scoped operator label exists
		`{"data": {"issueLabels": {"nodes": [{"id": "lbl-1", "team": {"id": "team-maq"}}]}}}`,
		// team states
		`{"data": {"team": {"states": {"nodes": [{"id": "st-todo", "name": "Todo"}, {"id": "st-done", "name": "Done"}]}}}}`,
		// issueCreate
		`{"data": {"issueCreate": {"success": true, "issue": {"id": "iss-9", "identifier": "MAQ-77", "url": "https://linear.app/maq/MAQ-77"}}}}`,
	}, &queries, &vars)

	ref, err := c.FileHealCard(context.Background(), "team-maq", "Doctor: agent", "body")
	if err != nil {
		t.Fatalf("FileHealCard: %v", err)
	}
	if ref.ID != "iss-9" || ref.Key != "MAQ-77" || ref.URL != "https://linear.app/maq/MAQ-77" {
		t.Errorf("ref = %+v", ref)
	}
	if len(queries) != 3 {
		t.Fatalf("roundtrips = %d, want 3 (label, states, create)", len(queries))
	}
	create := vars[2]
	if create["t"] != "team-maq" || create["title"] != "Doctor: agent" || create["d"] != "body" {
		t.Errorf("issueCreate vars = %+v", create)
	}
	labels, _ := create["l"].([]any)
	if len(labels) != 1 || labels[0] != "lbl-1" {
		t.Errorf("labelIds = %+v, want [lbl-1] — an unlabeled heal card is invisible by construction", create["l"])
	}
	if create["s"] != "st-todo" {
		t.Errorf("stateId = %+v, want st-todo (ADR-0017: cards must land active, not Backlog)", create["s"])
	}
	if create["p"] != float64(HealCardPriority) {
		t.Errorf("priority = %+v, want %d (MAQ-221: the heal queue carries its own board priority)", create["p"], HealCardPriority)
	}
	if !strings.Contains(queries[2], "issueCreate") {
		t.Errorf("third query = %s", queries[2])
	}
}

func TestFileHealCard_CreatesMissingLabel(t *testing.T) {
	var queries []string
	var vars []map[string]any
	c := seqLinear(t, []string{
		// issueLabels: only a foreign team's label — must not be reused
		`{"data": {"issueLabels": {"nodes": [{"id": "lbl-other", "team": {"id": "team-OTHER"}}]}}}`,
		// issueLabelCreate
		`{"data": {"issueLabelCreate": {"issueLabel": {"id": "lbl-new"}}}}`,
		// states (no Todo — placement degrades to team default)
		`{"data": {"team": {"states": {"nodes": [{"id": "st-done", "name": "Done"}]}}}}`,
		// issueCreate
		`{"data": {"issueCreate": {"success": true, "issue": {"id": "iss-10", "identifier": "MAQ-78", "url": "u"}}}}`,
	}, &queries, &vars)

	ref, err := c.FileHealCard(context.Background(), "team-maq", "t", "b")
	if err != nil {
		t.Fatalf("FileHealCard: %v", err)
	}
	if ref.Key != "MAQ-78" {
		t.Errorf("ref = %+v", ref)
	}
	create := vars[3]
	labels, _ := create["l"].([]any)
	if len(labels) != 1 || labels[0] != "lbl-new" {
		t.Errorf("labelIds = %+v, want the freshly created team label", create["l"])
	}
	if _, has := create["s"]; has {
		t.Errorf("stateId present with no Todo state: %+v — placement is best-effort, absent when the column is missing", create)
	}
}

func TestCloseCard_DoneState(t *testing.T) {
	var queries []string
	var vars []map[string]any
	c := seqLinear(t, []string{
		`{"data": {"team": {"states": {"nodes": [{"id": "st-done", "name": "Done"}]}}}}`,
		`{"data": {"issueUpdate": {"issue": {"state": {"name": "Done"}}}}}`,
	}, &queries, &vars)

	if err := c.CloseCard(context.Background(), "team-maq", "iss-9"); err != nil {
		t.Fatalf("CloseCard: %v", err)
	}
	if vars[1]["i"] != "iss-9" || vars[1]["s"] != "st-done" {
		t.Errorf("issueUpdate vars = %+v", vars[1])
	}
}

func TestCloseCard_NoDoneState(t *testing.T) {
	var queries []string
	var vars []map[string]any
	c := seqLinear(t, []string{
		`{"data": {"team": {"states": {"nodes": []}}}}`,
	}, &queries, &vars)

	err := c.CloseCard(context.Background(), "team-maq", "iss-9")
	if err == nil || !strings.Contains(err.Error(), "no Done state") {
		t.Errorf("err = %v, want the no-Done-state guard", err)
	}
}

func TestFileHealCard_GQLErrorPropagates(t *testing.T) {
	var queries []string
	var vars []map[string]any
	c := seqLinear(t, []string{
		`{"errors": [{"message": "unauthorized"}]}`,
	}, &queries, &vars)

	if _, err := c.FileHealCard(context.Background(), "team-maq", "t", "b"); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("err = %v, want the GraphQL error", err)
	}
}

// LinearCardFiler must satisfy the doctor.Filer contract structurally —
// keep the adapter honest if either side drifts.
func TestLinearCardFiler_ImplementsDoctorShape(t *testing.T) {
	var queries []string
	var vars []map[string]any
	c := seqLinear(t, []string{
		`{"data": {"issueLabels": {"nodes": [{"id": "lbl-1", "team": {"id": "t"}}]}}}`,
		`{"data": {"team": {"states": {"nodes": []}}}}`,
		`{"data": {"issueCreate": {"success": true, "issue": {"id": "i", "identifier": "MAQ-1", "url": "u"}}}}`,
	}, &queries, &vars)
	f := LinearCardFiler{Client: c, TeamID: "t"}
	id, key, url, err := f.FileCard(context.Background(), "title", "body")
	if err != nil || id != "i" || key != "MAQ-1" || url != "u" {
		t.Fatalf("FileCard = (%q, %q, %q, %v)", id, key, url, err)
	}
}
