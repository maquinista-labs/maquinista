package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// captured holds what the stub server saw from one request.
type captured struct {
	auth      string
	ctype     string
	query     string
	vars      map[string]any
	requested int
}

// stubLinear serves one canned response per request and records what arrived.
func stubLinear(t *testing.T, status int, resp string, cap *captured) *LinearClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cap != nil {
			cap.auth = r.Header.Get("Authorization")
			cap.ctype = r.Header.Get("Content-Type")
			cap.requested++
			var body struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			cap.query = body.Query
			cap.vars = body.Variables
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	return &LinearClient{HTTPClient: srv.Client(), APIURL: srv.URL, APIKey: "test-key-123"}
}

func TestLinearProvider_AuthHeaders(t *testing.T) {
	var cap captured
	c := stubLinear(t, http.StatusOK, `{"data": {"issues": {"nodes": []}}}`, &cap)
	if _, err := c.TodoIssues(context.Background(), "team-1"); err != nil {
		t.Fatalf("TodoIssues: %v", err)
	}
	if cap.auth != "test-key-123" {
		t.Errorf("Authorization = %q, want raw key %q (no Bearer prefix)", cap.auth, "test-key-123")
	}
	if !strings.HasPrefix(cap.ctype, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", cap.ctype)
	}
}

func TestLinearProvider_GQLErrors(t *testing.T) {
	c := stubLinear(t, http.StatusOK, `{"errors": [{"message": "team not found"}]}`, nil)
	_, err := c.TodoIssues(context.Background(), "team-1")
	if err == nil || !strings.Contains(err.Error(), "team not found") {
		t.Errorf("err = %v, want it to contain the first GraphQL message", err)
	}
}

func TestLinearProvider_HTTPStatus(t *testing.T) {
	c := stubLinear(t, http.StatusBadGateway, `{"errors": [{"message": "nope"}]}`, nil)
	_, err := c.TodoIssues(context.Background(), "team-1")
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("err = %v, want it to contain the HTTP status 502", err)
	}
}

func TestLinearProvider_FetchTodoDocument(t *testing.T) {
	var cap captured
	c := stubLinear(t, http.StatusOK, `{"data": {"issues": {"nodes": [{
		"id": "u1", "identifier": "MAQ-9", "title": "Ship it",
		"description": "the body", "url": "https://linear.app/maq/MAQ-9", "priority": 2
	}]}}}`, &cap)
	issues, err := c.TodoIssues(context.Background(), "team-maq")
	if err != nil {
		t.Fatalf("TodoIssues: %v", err)
	}
	for _, want := range []string{`$t: ID!`, `state:`, `"Todo"`, `labels:`, `"pipeline"`, `"heal"`, `team:`, `priority`} {
		if !strings.Contains(cap.query, want) {
			t.Errorf("query missing %s in: %s", want, cap.query)
		}
	}
	if cap.vars["t"] != "team-maq" {
		t.Errorf("team variable = %v", cap.vars["t"])
	}
	if len(issues) != 1 {
		t.Fatalf("got %d issues, want 1", len(issues))
	}
	got := issues[0]
	if got.ID != "u1" || got.Identifier != "MAQ-9" || got.Title != "Ship it" ||
		got.Description != "the body" || got.URL != "https://linear.app/maq/MAQ-9" || got.Priority != 2 {
		t.Errorf("issue round-trip mismatch: %+v", got)
	}
}

// TestLinearProvider_FetchTodoDocument_Labels pins the ADR-0016 R-01
// extension: the SAME TodoIssues query shape now also selects
// `labels { nodes { name } }` (R-00 spike MAQ-63 proved it live, filter
// untouched), and the fixture payload round-trips label names onto
// Issue.Labels — multi-label in order, label-free stays nil.
func TestLinearProvider_FetchTodoDocument_Labels(t *testing.T) {
	var cap captured
	// Fixture: one multi-label issue (the `repo:<slug>` pointer rides as a
	// plain second label), one label-free issue (byte-identical behavior).
	resp := `{"data": {"issues": {"nodes": [
		{"id": "u1", "identifier": "MAQ-64", "title": "Provider gains labels",
		 "description": "the body", "url": "https://linear.app/maq/MAQ-64",
		 "labels": {"nodes": [{"name": "pipeline"}, {"name": "repo:maquinista"}]}},
		{"id": "u2", "identifier": "MAQ-65", "title": "No labels here",
		 "description": "the body", "url": "https://linear.app/maq/MAQ-65"}
	]}}}`
	c := stubLinear(t, http.StatusOK, resp, &cap)

	nodes, err := c.TodoIssues(context.Background(), "team-maq")
	if err != nil {
		t.Fatalf("TodoIssues: %v", err)
	}
	// Pinned doc: the labels selection rides the same shape, and the intake
	// filter is untouched (claim primitive + queue definition unchanged).
	if !strings.Contains(cap.query, "labels { nodes { name } }") {
		t.Errorf("query %q must select labels { nodes { name } } (ADR-0016 R-01)", cap.query)
	}
	for _, want := range []string{`$t: ID!`, `state:`, `"Todo"`, `labels:`, `"pipeline"`, `"heal"`, `team:`} {
		if !strings.Contains(cap.query, want) {
			t.Errorf("query missing intake filter fragment %s in: %s", want, cap.query)
		}
	}
	if len(nodes) != 2 {
		t.Fatalf("got %d issues, want 2", len(nodes))
	}
	if got := nodes[0].labelNames(); len(got) != 2 || got[0] != "pipeline" || got[1] != "repo:maquinista" {
		t.Errorf("labels[0] = %v, want [pipeline repo:maquinista] in board order", got)
	}
	if got := nodes[1].labelNames(); got != nil {
		t.Errorf("labels[1] = %v, want nil (label-free issue unchanged)", got)
	}

	// Through the provider seam: IntakeIssues maps label names onto
	// Issue.Labels — the slice R-02's registry matcher consumes.
	p := &linearProvider{client: c}
	issues, err := p.IntakeIssues(context.Background(), "team-maq")
	if err != nil {
		t.Fatalf("IntakeIssues: %v", err)
	}
	if len(issues[0].Labels) != 2 || issues[0].Labels[1] != "repo:maquinista" {
		t.Errorf("Issue.Labels = %v, want the fixture's two label names", issues[0].Labels)
	}
	if issues[1].Labels != nil {
		t.Errorf("Issue.Labels[1] = %v, want nil", issues[1].Labels)
	}
}

func TestLinearProvider_SetIssueState(t *testing.T) {
	var cap captured
	c := stubLinear(t, http.StatusOK, `{"data": {"issueUpdate": {"issue": {"state": {"name": "In Review"}}}}}`, &cap)
	name, err := c.UpdateIssueState(context.Background(), "u1", "s-ir")
	if err != nil {
		t.Fatalf("UpdateIssueState: %v", err)
	}
	if name != "In Review" {
		t.Errorf("resulting state = %q, want In Review (unwrapped envelope)", name)
	}
	for _, want := range []string{`$i: String!`, `$s: String!`, "issueUpdate", "stateId"} {
		if !strings.Contains(cap.query, want) {
			t.Errorf("mutation missing %s in: %s", want, cap.query)
		}
	}
	if cap.vars["i"] != "u1" || cap.vars["s"] != "s-ir" {
		t.Errorf("mutation variables = %v", cap.vars)
	}
}

// Backoff delay sanity (C15 arithmetic): 15 s base doubling, 10 min cap.
func TestBackoffDelay(t *testing.T) {
	cases := map[int]time.Duration{
		1: 15 * time.Second,
		2: 30 * time.Second,
		3: 60 * time.Second,
		6: 480 * time.Second,
		7: 10 * time.Minute,
		9: 10 * time.Minute,
		0: 15 * time.Second,
	}
	for failures, want := range cases {
		if got := backoffDelay(failures); got != want {
			t.Errorf("backoffDelay(%d) = %s, want %s", failures, got, want)
		}
	}
}

// TestLinearProvider_IssueArchived pins the MAQ-329 archival probe: the
// readback query uses the verified top-level arg type (String!), an archived
// card (archivedAt set) reads true, a live one (archivedAt null) false, and
// the probe distinguishes gone (deleted — the same "Entity not found" reject
// the writeback got) from probe failure (transport/auth: no verdict).
func TestLinearProvider_IssueArchived(t *testing.T) {
	t.Run("archived", func(t *testing.T) {
		var cap captured
		c := stubLinear(t, http.StatusOK, `{"data": {"issue": {"archivedAt": "2026-12-07T09:00:00Z"}}}`, &cap)
		archived, err := c.IssueArchived(context.Background(), "u1")
		if err != nil || !archived {
			t.Fatalf("IssueArchived = (%v, %v), want (true, nil)", archived, err)
		}
		if !strings.Contains(cap.query, "$i: String!") || !strings.Contains(cap.query, "archivedAt") {
			t.Errorf("query %q must select archivedAt with the String! arg type", cap.query)
		}
		if cap.vars["i"] != "u1" {
			t.Errorf("vars.i = %v, want u1", cap.vars["i"])
		}
	})

	t.Run("live", func(t *testing.T) {
		c := stubLinear(t, http.StatusOK, `{"data": {"issue": {"archivedAt": null}}}`, nil)
		archived, err := c.IssueArchived(context.Background(), "u1")
		if err != nil || archived {
			t.Fatalf("IssueArchived = (%v, %v), want (false, nil)", archived, err)
		}
	})

	t.Run("gone", func(t *testing.T) {
		c := stubLinear(t, http.StatusOK, `{"errors": [{"message": "Entity not found: Issue"}]}`, nil)
		archived, err := c.IssueArchived(context.Background(), "u1")
		if archived {
			t.Error("archived = true for a deleted card, want false")
		}
		if !errors.Is(err, ErrIssueGone) {
			t.Fatalf("err = %v, want ErrIssueGone (deleted card, drained not retried)", err)
		}
	})

	t.Run("probe failure is no verdict", func(t *testing.T) {
		c := stubLinear(t, http.StatusBadGateway, `{"errors": [{"message": "nope"}]}`, nil)
		archived, err := c.IssueArchived(context.Background(), "u1")
		if archived {
			t.Error("archived = true on a 502, want false")
		}
		if err == nil || errors.Is(err, ErrIssueGone) {
			t.Fatalf("err = %v, want a plain probe failure that is NOT ErrIssueGone", err)
		}
	})
}

// TestLinearProvider_EntityNotFoundClassification pins the hard-reject
// classifier behind the probe: GraphQL-level errors arrive typed so
// isEntityNotFound can match Linear's stable "Entity not found" text, while
// transport/HTTP failures stay untyped (transient by construction).
func TestLinearProvider_EntityNotFoundClassification(t *testing.T) {
	c := stubLinear(t, http.StatusOK, `{"errors": [{"message": "Entity not found: Issue"}]}`, nil)
	err := c.CommentOnIssue(context.Background(), "u1", "body") // the MAQ-269 writeback
	if !isEntityNotFound(err) {
		t.Fatalf("isEntityNotFound(commentCreate reject) = false, want true (err=%v)", err)
	}
	var apiErr *linearAPIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %T, want *linearAPIError", err)
	}

	c2 := stubLinear(t, http.StatusOK, `{"errors": [{"message": "team not found"}]}`, nil)
	_, err2 := c2.TodoIssues(context.Background(), "nope")
	if isEntityNotFound(err2) {
		t.Errorf("isEntityNotFound(%v) = true, want false (different entity, different failure)", err2)
	}

	c3 := stubLinear(t, http.StatusBadGateway, `{"errors": [{"message": "Entity not found: Issue"}]}`, nil)
	if isEntityNotFound(c3.CommentOnIssue(context.Background(), "u1", "body")) {
		t.Errorf("an HTTP-level failure must not classify as a hard reject")
	}
	if isEntityNotFound(nil) || isEntityNotFound(context.Canceled) {
		t.Errorf("nil/context errors must not classify as hard rejects")
	}
}

// TestLinearProvider_KeyFallback pins the credential-resolution contract
// (AC 7): the explicit MAQUINISTA_TICKETS_API_KEY value wins; an empty value
// falls back to the legacy LINEAR_API_KEY so pre-ADR-0006 operator setups
// keep working. Core never reads LINEAR_API_KEY — this lives in-provider.
func TestLinearProvider_KeyFallback(t *testing.T) {
	t.Setenv("LINEAR_API_KEY", "legacy-key")

	p, err := NewProvider("linear", "", nil) // empty: fallback must kick in
	if err != nil {
		t.Fatalf("NewProvider linear empty key: %v", err)
	}
	lp, ok := p.(*linearProvider)
	if !ok {
		t.Fatalf("provider type %T, want *linearProvider", p)
	}
	if lp.client.APIKey != "legacy-key" {
		t.Errorf("APIKey = %q, want legacy LINEAR_API_KEY fallback", lp.client.APIKey)
	}

	p2, _ := NewProvider("linear", "explicit-key", nil)
	if p2.(*linearProvider).client.APIKey != "explicit-key" {
		t.Errorf("explicit key overridden, want MAQUINISTA_TICKETS_API_KEY to win")
	}
}

func TestLinearProvider_CommentOnIssue(t *testing.T) {
	var cap captured
	c := stubLinear(t, http.StatusOK, `{"data": {"commentCreate": {"success": true}}}`, &cap)
	if err := c.CommentOnIssue(context.Background(), "u1", "🔗 PR: https://github.com/x/y/pull/1"); err != nil {
		t.Fatalf("CommentOnIssue: %v", err)
	}
	for _, want := range []string{`$i: String!`, `$b: String!`, "commentCreate", "issueId", "body"} {
		if !strings.Contains(cap.query, want) {
			t.Errorf("mutation missing %s in: %s", want, cap.query)
		}
	}
	if cap.vars["i"] != "u1" {
		t.Errorf("issue variable = %v, want u1", cap.vars["i"])
	}
	if b, _ := cap.vars["b"].(string); !strings.Contains(b, "pull/1") {
		t.Errorf("body variable = %q, want the PR link", b)
	}
}

// TestLinearProvider_AddIssueLink pins the comment shape the sync loop
// writes: a single line carrying the raw URL (clickable on mobile).
func TestLinearProvider_AddIssueLink(t *testing.T) {
	var cap captured
	c := stubLinear(t, http.StatusOK, `{"data": {"commentCreate": {"success": true}}}`, &cap)
	p := &linearProvider{client: c}
	const url = "https://github.com/maquinista-labs/maquinista/pull/42"
	if err := p.AddIssueLink(context.Background(), "u1", url); err != nil {
		t.Fatalf("AddIssueLink: %v", err)
	}
	if b, _ := cap.vars["b"].(string); !strings.Contains(b, url) {
		t.Errorf("comment body = %q, want it to contain %q", b, url)
	}
}

// TestLinearProvider_RecentComments pins the comment fetch (MAQ-11): the
// GraphQL query scopes to the candidate issues + creation window, and the
// author identity falls back email → displayName → name (Linear hides
// emails the viewer can't see; deleted users have no user at all).
func TestLinearProvider_RecentComments(t *testing.T) {
	var cap captured
	resp := `{"data": {"comments": {"nodes": [
		{"id": "c1", "body": "approve", "createdAt": "2026-10-03T00:00:00Z",
		 "issue": {"id": "issue-1"},
		 "user": {"email": "op@example.com", "name": "Op", "displayName": "The Op"}},
		{"id": "c2", "body": "maquinista approve", "createdAt": "2026-10-03T00:01:00Z",
		 "issue": {"id": "issue-1"},
		 "user": {"email": null, "name": "Ada L.", "displayName": ""}},
		{"id": "c3", "body": "approve", "createdAt": "2026-10-03T00:02:00Z",
		 "issue": {"id": "issue-2"}, "user": null}
	]}}}`
	c := stubLinear(t, http.StatusOK, resp, &cap)

	p := &linearProvider{client: c}
	since := time.Now().Add(-20 * time.Minute)
	got, err := p.RecentComments(context.Background(), []string{"issue-1", "issue-2"}, since)
	if err != nil {
		t.Fatalf("RecentComments: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d comments, want 3", len(got))
	}
	if !strings.Contains(cap.query, "comments(") || !strings.Contains(cap.query, "createdAt") {
		t.Errorf("query %q does not fetch comments with a createdAt filter", cap.query)
	}
	// Schema types are load-bearing (MAQ-27): on this query [UUID!] and
	// DateTime! are GraphQL type errors — Linear 400s every poll tick and
	// the pass never sees a comment.
	if !strings.Contains(cap.query, "$ids: [ID!]") || !strings.Contains(cap.query, "$since: DateTimeOrDuration") {
		t.Errorf("query %q must declare vars with the Linear schema types [ID!] + DateTimeOrDuration", cap.query)
	}
	if strings.Contains(cap.query, "[UUID!]") || strings.Contains(cap.query, "DateTime!") {
		t.Errorf("query %q uses GraphQL types Linear rejects ([UUID!]/DateTime! → 400 every tick)", cap.query)
	}
	ids, _ := cap.vars["ids"].([]any)
	if len(ids) != 2 {
		t.Errorf("vars.ids = %v, want both candidate issues", cap.vars["ids"])
	}
	if _, ok := cap.vars["since"]; !ok {
		t.Errorf("vars.since missing — the window filter is required")
	}
	if got[0].Author != "op@example.com" {
		t.Errorf("author[0] = %q, want email", got[0].Author)
	}
	if got[1].Author != "Ada L." {
		t.Errorf("author[1] = %q, want displayName/name fallback", got[1].Author)
	}
	if got[2].Author != "" || got[2].IssueID != "issue-2" {
		t.Errorf("comment[2] = %+v, want empty author + issue-2", got[2])
	}
}

// TestLinearProvider_RecentComments_EmptyIssues: no candidates → no query.
func TestLinearProvider_RecentComments_EmptyIssues(t *testing.T) {
	var cap captured
	c := stubLinear(t, http.StatusOK, `{"data": {"comments": {"nodes": []}}}`, &cap)
	p := &linearProvider{client: c}
	got, err := p.RecentComments(context.Background(), nil, time.Now())
	if err != nil || len(got) != 0 {
		t.Fatalf("RecentComments(nil) = (%v, %v), want empty/nil", got, err)
	}
	if cap.requested != 0 {
		t.Errorf("stub hit %d times — empty candidate list must not query", cap.requested)
	}
}

// TestLinearProvider_OperatorQueueSnapshot pins the OC-2 snapshot shape:
// two queries (all Todo + all operator-labelled), merged by id, with state
// and timestamps carried for the watcher's aging/anomaly windows.
func TestLinearProvider_OperatorQueueSnapshot(t *testing.T) {
	var cap captured
	resp := `{"data": {"issues": {"nodes": [
		{"id": "u1", "identifier": "MAQ-60", "title": "Premise gate",
		 "description": "**Ask:** Walk the gate.", "url": "https://linear.app/brisaai/issue/MAQ-60",
		 "createdAt": "2026-12-05T10:00:00.000Z", "updatedAt": "2026-12-06T11:30:00.000Z",
		 "state": {"name": "Todo"},
		 "labels": {"nodes": [{"name": "operator"}]}}
	]}}}`
	c := stubLinear(t, http.StatusOK, resp, &cap)
	p := &linearProvider{client: c}

	got, err := p.OperatorQueueIssues(context.Background(), "team-maq")
	if err != nil {
		t.Fatalf("OperatorQueueIssues: %v", err)
	}
	if cap.requested != 2 {
		t.Errorf("requests = %d, want two snapshot queries (Todo + operator)", cap.requested)
	}
	if !strings.Contains(cap.query, "operator") {
		t.Errorf("query missing operator filter: %s", cap.query)
	}
	if len(got) != 1 {
		t.Fatalf("merged snapshot = %d cards, want 1 (deduped by id)", len(got))
	}
	if got[0].State != "Todo" || !got[0].HasLabel(OperatorLabelName) {
		t.Errorf("card = %+v, want Todo with operator label", got[0])
	}
	if got[0].UpdatedAt.IsZero() || got[0].CreatedAt.IsZero() {
		t.Errorf("timestamps not parsed: %+v", got[0])
	}
}

// TestLinearProvider_TodoIssuesPaginates pins the intake pagination fix:
// an unpaged issues connection silently stops at Linear's default first
// page, leaving older Todo cards invisible to the bridge while the
// heartbeat stays green (the MAQ-86 "Todo + pipeline label, no task"
// shape). The query must page explicitly and follow pageInfo.endCursor.
func TestLinearProvider_TodoIssuesPaginates(t *testing.T) {
	var queries []string
	var vars []map[string]any
	page1 := `{"data": {"issues": {"nodes": [{
		"id": "u1", "identifier": "MAQ-86", "title": "Old card",
		"description": "", "url": "https://linear.app/maq/MAQ-86"
	}], "pageInfo": {"hasNextPage": true, "endCursor": "cursor-1"}}}}`
	page2 := `{"data": {"issues": {"nodes": [{
		"id": "u2", "identifier": "MAQ-350", "title": "New card",
		"description": "", "url": "https://linear.app/maq/MAQ-350"
	}], "pageInfo": {"hasNextPage": false, "endCursor": "cursor-2"}}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		queries = append(queries, body.Query)
		vars = append(vars, body.Variables)
		w.Header().Set("Content-Type", "application/json")
		if body.Variables["after"] == nil {
			_, _ = w.Write([]byte(page1))
			return
		}
		_, _ = w.Write([]byte(page2))
	}))
	t.Cleanup(srv.Close)

	c := &LinearClient{HTTPClient: srv.Client(), APIURL: srv.URL, APIKey: "k"}
	nodes, err := c.TodoIssues(context.Background(), "team-maq")
	if err != nil {
		t.Fatalf("TodoIssues: %v", err)
	}
	if len(nodes) != 2 || nodes[0].Identifier != "MAQ-86" || nodes[1].Identifier != "MAQ-350" {
		t.Fatalf("nodes = %+v, want both pages (MAQ-86 then MAQ-350)", nodes)
	}
	if len(queries) != 2 {
		t.Fatalf("requests = %d, want 2 pages", len(queries))
	}
	if !strings.Contains(queries[0], "first: 250") || !strings.Contains(queries[0], "pageInfo") {
		t.Errorf("first query must page explicitly and select pageInfo: %s", queries[0])
	}
	if vars[1]["after"] != "cursor-1" {
		t.Errorf("second page after = %v, want cursor-1", vars[1]["after"])
	}
}

// TestLinearProvider_BlockedBy pins the ADR-0033 relation read: only native
// `blocks` inverse relations are predecessors, with their workflow state and
// canonical Done verdict. A blocks edge whose issue is missing is preserved as
// an unknown blocker instead of vanishing (the deleted-blocker hold).
func TestLinearProvider_BlockedBy(t *testing.T) {
	var cap captured
	resp := `{"data": {"issue": {"inverseRelations": {"nodes": [
		{"type": "blocks", "issue": {"id": "u-pred", "identifier": "MAQ-1", "state": {"name": "Done"}}},
		{"type": "blocks", "issue": {"id": "u-open", "identifier": "MAQ-2", "state": {"name": "Backlog"}}},
		{"type": "related", "issue": {"id": "u-rel", "identifier": "MAQ-3", "state": {"name": "Todo"}}},
		{"type": "blocks", "issue": null}
	], "pageInfo": {"hasNextPage": false, "endCursor": ""}}}}}`
	c := stubLinear(t, http.StatusOK, resp, &cap)
	got, err := c.BlockedBy(context.Background(), []string{"u-child"})
	if err != nil {
		t.Fatalf("BlockedBy: %v", err)
	}
	for _, want := range []string{"inverseRelations", "pageInfo", "type", "identifier", "state { name }"} {
		if !strings.Contains(cap.query, want) {
			t.Errorf("query missing %s in: %s", want, cap.query)
		}
	}
	blockers := got["u-child"]
	if len(blockers) != 3 {
		t.Fatalf("blockers = %+v, want the two readable `blocks` relations plus the missing one", blockers)
	}
	if blockers[0].Key != "MAQ-1" || !blockers[0].Done {
		t.Errorf("blocker[0] = %+v, want MAQ-1 Done", blockers[0])
	}
	if blockers[1].Key != "MAQ-2" || blockers[1].Done {
		t.Errorf("blocker[1] = %+v, want MAQ-2 not Done", blockers[1])
	}
	if blockers[2].Key != "unknown" || blockers[2].State != "" || blockers[2].Done {
		t.Errorf("blocker[2] = %+v, want a missing blocker with unknown state", blockers[2])
	}
}

// TestLinearProvider_BlockedByPaginates pins the fail-closed relation read: a
// relation connection that reports another page is followed to completion, and
// a truncated page that cannot advance the cursor is an error rather than a
// partial (silently unblocked) graph.
func TestLinearProvider_BlockedByPaginates(t *testing.T) {
	var vars []map[string]any
	var queries []string
	page1 := `{"data": {"issue": {"inverseRelations": {"nodes": [
		{"type": "blocks", "issue": {"id": "u-pred-1", "identifier": "MAQ-1", "state": {"name": "Done"}}}
	], "pageInfo": {"hasNextPage": true, "endCursor": "rel-1"}}}}}`
	page2 := `{"data": {"issue": {"inverseRelations": {"nodes": [
		{"type": "blocks", "issue": {"id": "u-pred-2", "identifier": "MAQ-2", "state": {"name": "Backlog"}}}
	], "pageInfo": {"hasNextPage": false, "endCursor": "rel-2"}}}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		queries = append(queries, body.Query)
		vars = append(vars, body.Variables)
		w.Header().Set("Content-Type", "application/json")
		if body.Variables["after"] == nil {
			_, _ = w.Write([]byte(page1))
			return
		}
		_, _ = w.Write([]byte(page2))
	}))
	t.Cleanup(srv.Close)

	c := &LinearClient{HTTPClient: srv.Client(), APIURL: srv.URL, APIKey: "k"}
	got, err := c.BlockedBy(context.Background(), []string{"u-child"})
	if err != nil {
		t.Fatalf("BlockedBy: %v", err)
	}
	if len(got["u-child"]) != 2 {
		t.Fatalf("blockers = %+v, want both relation pages", got["u-child"])
	}
	if len(queries) != 2 {
		t.Fatalf("requests = %d, want 2 relation pages", len(queries))
	}
	if !strings.Contains(queries[0], "after: $after") || !strings.Contains(queries[0], "pageInfo") {
		t.Errorf("relation query must page and select pageInfo: %s", queries[0])
	}
	if vars[1]["after"] != "rel-1" {
		t.Errorf("second page after = %v, want rel-1", vars[1]["after"])
	}

	// A page that claims another page but gives no cursor cannot be completed;
	// the read fails closed instead of returning the truncated blocker set.
	truncated := stubLinear(t, http.StatusOK, `{"data": {"issue": {"inverseRelations": {"nodes": [], "pageInfo": {"hasNextPage": true, "endCursor": ""}}}}}`, nil)
	if _, err := truncated.BlockedBy(context.Background(), []string{"u-child"}); err == nil || !strings.Contains(err.Error(), "cursor") {
		t.Fatalf("truncated relation page err = %v, want unusable-cursor error", err)
	}
}
