// Linear ticket provider (ADR-0006): the only file in the pipeline package
// that speaks Linear. Implements TicketProvider over the GraphQL transport
// below; the canonical Column names happen to equal this board's Linear
// column names, which keeps stored state readable and diff-compatible.
package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const defaultLinearAPIURL = "https://api.linear.app/graphql"

// linearIssue mirrors the GraphQL issue shape. Labels mirrors the nested
// `labels { nodes { name } }` selection (ADR-0016 R-01) — the intake query
// fetches it on the same shape, filter untouched.
type linearIssue struct {
	ID          string    `json:"id"`
	Identifier  string    `json:"identifier"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	URL         string    `json:"url"`
	Priority    int       `json:"priority"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	State       struct {
		Name string `json:"name"`
	} `json:"state"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
}

// labelNames flattens the nested label nodes into plain names. Nil when the
// issue carries none — label-free issues must be byte-identical to before
// R-01 (no empty-slice surprises downstream).
func (i linearIssue) labelNames() []string {
	if len(i.Labels.Nodes) == 0 {
		return nil
	}
	names := make([]string, 0, len(i.Labels.Nodes))
	for _, n := range i.Labels.Nodes {
		names = append(names, n.Name)
	}
	return names
}

func (i linearIssue) toIssue() Issue {
	return Issue{ID: i.ID, Key: i.Identifier, Title: i.Title, Description: i.Description, URL: i.URL, Priority: i.Priority, CreatedAt: i.CreatedAt, UpdatedAt: i.UpdatedAt, Labels: i.labelNames()}
}

func (i linearIssue) toOperatorIssue() OperatorIssue {
	return OperatorIssue{
		Issue:     i.toIssue(),
		State:     i.State.Name,
		CreatedAt: i.CreatedAt,
		UpdatedAt: i.UpdatedAt,
	}
}

// linearColumnNames maps canonical columns to the MAQ board's Linear columns.
var linearColumnNames = map[Column]string{
	ColInProgress:       "In Progress",
	ColInReview:         "In Review",
	ColChangesRequested: "Changes Requested",
	ColNeedsHuman:       "Needs Human",
	ColReadyToMerge:     "Ready to Merge",
	ColDone:             "Done",
	ColBacklog:          "Backlog",
}

// LinearClient is a minimal Linear GraphQL client (transport only — the
// provider methods below are what the pipeline core consumes). APIURL is
// overridable for tests (httptest stubs).
type LinearClient struct {
	HTTPClient *http.Client
	APIURL     string
	APIKey     string
}

// NewLinearClient builds a client for the public Linear API.
func NewLinearClient(apiKey string) *LinearClient {
	return &LinearClient{
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
		APIURL:     defaultLinearAPIURL,
		APIKey:     apiKey,
	}
}

// gql executes a GraphQL document and unwraps the data envelope into out.
func (c *LinearClient) gql(ctx context.Context, doc string, vars map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": doc, "variables": vars})
	if err != nil {
		return fmt.Errorf("pipeline: encoding query: %w", err)
	}
	api := c.APIURL
	if api == "" {
		api = defaultLinearAPIURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("pipeline: building request: %w", err)
	}
	// Linear documents raw-key Authorization (no Bearer prefix).
	req.Header.Set("Authorization", c.APIKey)
	req.Header.Set("Content-Type", "application/json")

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("pipeline: linear api: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("pipeline: linear api status %d: %s", resp.StatusCode, string(b))
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return fmt.Errorf("pipeline: decoding linear response: %w", err)
	}
	if len(env.Errors) > 0 {
		return &linearAPIError{msg: env.Errors[0].Message}
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("pipeline: decoding linear data: %w", err)
		}
	}
	return nil
}

// linearIssuePage is one page of a Linear issues connection. The API
// silently truncates a connection at its default first page (50) when the
// query omits `first`; an old card beyond that page then sits in Todo
// forever while the bridge reports a clean heartbeat. The intake/operator
// queries page explicitly (250) and follow pageInfo to make the bridge's
// view equal the board.
type linearIssuePage struct {
	Nodes    []linearIssue `json:"nodes"`
	PageInfo struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
}

// pagedIssues runs a paged issues connection to completion. doc must accept
// `$t: ID!` (team) and `$after: String`; vars carries the team plus any
// filter-specific values. A malformed page (hasNextPage with no cursor, or a
// repeated cursor) stops rather than looping forever — the partial snapshot
// is still usable and a broken cursor is a provider bug, not an intake stall.
func (c *LinearClient) pagedIssues(ctx context.Context, doc string, vars map[string]any) ([]linearIssue, error) {
	var all []linearIssue
	after := ""
	for {
		pageVars := make(map[string]any, len(vars)+1)
		for k, v := range vars {
			pageVars[k] = v
		}
		if after != "" {
			pageVars["after"] = after
		}
		var out struct {
			Issues linearIssuePage `json:"issues"`
		}
		if err := c.gql(ctx, doc, pageVars, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Issues.Nodes...)
		if !out.Issues.PageInfo.HasNextPage {
			return all, nil
		}
		next := out.Issues.PageInfo.EndCursor
		if next == "" || next == after {
			return all, nil
		}
		after = next
	}
}

// TodoIssues returns the team's issues in workflow state "Todo" carrying the
// "pipeline" label — the intake queue for the claim loop. The connection is
// paged to exhaustion: an unpaged query only ever sees Linear's first page,
// which is exactly how an old card can sit in Todo with no task while every
// newer one is claimed.
func (c *LinearClient) TodoIssues(ctx context.Context, teamID string) ([]linearIssue, error) {
	// TeamFilter.id is a strict ID comparator (String! here 400s live);
	// top-level args elsewhere in this file are String! — the asymmetry is
	// real, verified against api.linear.app 02/10/2026.
	doc := `query($t: ID!, $after: String) { issues(
	  filter: {
	    team:   { id: { eq: $t } },
	    state:  { name: { eq: "Todo" } },
	    labels: { some: { name: { in: ["pipeline", "heal"] } } }
	  },
	  first: 250, after: $after
	) { nodes { id identifier title description url priority updatedAt labels { nodes { name } } }
	    pageInfo { hasNextPage endCursor } } }`
	// labels { nodes { name } } rides the SAME query shape (ADR-0016 R-01,
	// R-00 spike MAQ-63/PR #73 proved it live, filter unchanged); the target-
	// repo pointer travels as a plain label name on Issue.Labels.
	return c.pagedIssues(ctx, doc, map[string]any{"t": teamID})
}

// BacklogIssues returns the team's Backlog issues carrying the pipeline
// label (ADR-0023). Priority/readiness/repeat filtering stays in the engine;
// this is a board read with the same paged-connection discipline as intake.
func (c *LinearClient) BacklogIssues(ctx context.Context, teamID string) ([]linearIssue, error) {
	doc := `query($t: ID!, $after: String) { issues(
	  filter: {
	    team:   { id: { eq: $t } },
	    state:  { name: { eq: "Backlog" } },
	    labels: { some: { name: { eq: "pipeline" } } }
	  },
	  first: 250, after: $after
	) { nodes { id identifier title description url priority createdAt updatedAt labels { nodes { name } } }
	    pageInfo { hasNextPage endCursor } } }`
	return c.pagedIssues(ctx, doc, map[string]any{"t": teamID})
}

// BoardIssues returns the machine-labelled cards in the board's open lanes
// (everything except Done) for the G8 reconciler. The list is deliberately
// narrow: the reconciler must never touch an operator or untyped card, and a
// card already in Done has no open-lane contradiction to reconcile.
func (c *LinearClient) BoardIssues(ctx context.Context, teamID string) ([]linearIssue, error) {
	doc := `query($t: ID!, $after: String) { issues(
	  filter: {
	    team:   { id: { eq: $t } },
	    state:  { name: { in: ["Backlog", "Todo", "In Progress", "In Review", "Changes Requested", "Ready to Merge", "Needs Human"] } },
	    labels: { some: { name: { in: ["pipeline", "heal"] } } }
	  },
	  first: 250, after: $after
	) { nodes { id identifier title description url priority createdAt updatedAt state { name } labels { nodes { name } } }
	    pageInfo { hasNextPage endCursor } } }`
	return c.pagedIssues(ctx, doc, map[string]any{"t": teamID})
}

// BlockedBy implements IssueRelations (ADR-0033): a card's predecessors are
// its native `blocked by` edges. Linear stores `A blocks B` as a relation with
// issue=A, relatedIssue=B; B therefore sees it in inverseRelations. Only the
// `blocks` type is an ordering edge — related/duplicate never gate promotion.
// The connection is paged to exhaustion: a partial relation graph is an
// unreadable graph and must hold, never look unblocked. A `blocks` edge whose
// issue is missing (deleted/archived predecessor) is surfaced as an
// unknown-state blocker so the guard records blocked_unknown.
func (c *LinearClient) BlockedBy(ctx context.Context, issueIDs []string) (map[string][]IssueBlocker, error) {
	out := make(map[string][]IssueBlocker, len(issueIDs))
	// Top-level issue(id:) is String! (the same live-verified strictness as
	// issueUpdate/commentCreate above).
	doc := `query($i: String!, $after: String) { issue(id: $i) {
	  inverseRelations(first: 250, after: $after) { nodes {
	    type
	    issue { id identifier state { name } }
	  }
	  pageInfo { hasNextPage endCursor } }
	} }`
	for _, id := range issueIDs {
		blockers := []IssueBlocker{}
		after := ""
		for {
			vars := map[string]any{"i": id}
			if after != "" {
				vars["after"] = after
			}
			var res struct {
				Issue struct {
					InverseRelations struct {
						Nodes []struct {
							Type  string `json:"type"`
							Issue *struct {
								ID         string `json:"id"`
								Identifier string `json:"identifier"`
								State      struct {
									Name string `json:"name"`
								} `json:"state"`
							} `json:"issue"`
						} `json:"nodes"`
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
					} `json:"inverseRelations"`
				} `json:"issue"`
			}
			if err := c.gql(ctx, doc, vars, &res); err != nil {
				return nil, err
			}
			for _, n := range res.Issue.InverseRelations.Nodes {
				if !strings.EqualFold(n.Type, "blocks") {
					continue
				}
				if n.Issue == nil {
					// A blocks edge with no readable predecessor is an
					// unknown blocker (ADR-0033 D2): hold the successor.
					blockers = append(blockers, IssueBlocker{Key: "unknown"})
					continue
				}
				state := n.Issue.State.Name
				blockers = append(blockers, IssueBlocker{
					ID:    n.Issue.ID,
					Key:   n.Issue.Identifier,
					State: state,
					Done:  stateIsDone(state),
				})
			}
			if !res.Issue.InverseRelations.PageInfo.HasNextPage {
				break
			}
			next := res.Issue.InverseRelations.PageInfo.EndCursor
			if next == "" || next == after {
				return nil, fmt.Errorf("pipeline: linear relation page for %s: hasNextPage with no usable cursor", id)
			}
			after = next
		}
		out[id] = blockers
	}
	return out, nil
}

// PromoteIssueState moves an issue into the named workflow state. It resolves
// the state id through the issue's own team, so the caller needs no team
// parameter beyond the issue id (ADR-0023's PromoteIssue seam).
func (c *LinearClient) PromoteIssueState(ctx context.Context, issueID, stateName string) error {
	var out struct {
		Issue struct {
			Team struct {
				States struct {
					Nodes []struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"states"`
			} `json:"team"`
		} `json:"issue"`
	}
	doc := `query($i: String!) { issue(id: $i) { team { states { nodes { id name } } } } }`
	if err := c.gql(ctx, doc, map[string]any{"i": issueID}, &out); err != nil {
		return err
	}
	stateID := ""
	for _, n := range out.Issue.Team.States.Nodes {
		if n.Name == stateName {
			stateID = n.ID
			break
		}
	}
	if stateID == "" {
		return fmt.Errorf("pipeline: linear board has no %q workflow state for issue %s", stateName, issueID)
	}
	_, err := c.UpdateIssueState(ctx, issueID, stateID)
	return err
}

// OperatorQueueIssues returns the operator watcher's snapshot (ADR-0017
// OC-2): every Todo issue (for the untyped-card anomaly guard) plus every
// issue carrying the `operator` label in any state (for queue-entry,
// aging and closure). The two queries are merged by issue id; an operator
// card in Todo therefore appears once. Both selections share the label
// shape the intake query already proved live.
func (c *LinearClient) OperatorQueueIssues(ctx context.Context, teamID string) ([]linearIssue, error) {
	const fields = `id identifier title description url priority createdAt updatedAt state { name } labels { nodes { name } }`
	todoDoc := `query($t: ID!, $after: String) { issues(
	  filter: { team: { id: { eq: $t } }, state: { name: { eq: "Todo" } } },
	  first: 250, after: $after
	) { nodes { ` + fields + ` } pageInfo { hasNextPage endCursor } } }`
	operatorDoc := `query($t: ID!, $after: String) { issues(
	  filter: { team: { id: { eq: $t } }, labels: { some: { name: { eq: "operator" } } } },
	  first: 250, after: $after
	) { nodes { ` + fields + ` } pageInfo { hasNextPage endCursor } } }`

	fetch := func(doc string) ([]linearIssue, error) {
		return c.pagedIssues(ctx, doc, map[string]any{"t": teamID})
	}

	todo, err := fetch(todoDoc)
	if err != nil {
		return nil, err
	}
	operators, err := fetch(operatorDoc)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]linearIssue, len(todo)+len(operators))
	order := make([]string, 0, len(todo)+len(operators))
	for _, n := range todo {
		if _, seen := byID[n.ID]; !seen {
			order = append(order, n.ID)
		}
		byID[n.ID] = n
	}
	for _, n := range operators {
		if _, seen := byID[n.ID]; !seen {
			order = append(order, n.ID)
		}
		byID[n.ID] = n
	}
	out := make([]linearIssue, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, nil
}

// linearComment mirrors the GraphQL comment shape (MAQ-11). User is a
// reference that can be null (deleted users) and its email is only visible
// when the viewer has the right scope — the provider falls back to the
// display name for the author identity.
type linearComment struct {
	ID        string    `json:"id"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
	Issue     struct {
		ID string `json:"id"`
	} `json:"issue"`
	User *struct {
		Email       string `json:"email"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
	} `json:"user"`
}

// Comments returns comments created since `since` on the given issues
// (oldest first, capped — the caller's window is minutes, volumes are tiny).
func (c *LinearClient) Comments(ctx context.Context, issueIDs []string, since time.Time) ([]linearComment, error) {
	var out struct {
		Comments struct {
			Nodes []linearComment `json:"nodes"`
		} `json:"comments"`
	}
	// Issue id is an ID comparator ([ID!] for `in`); createdAt takes
	// Linear's DateTimeOrDuration — same strictness as the query above.
	// [UUID!] and DateTime! are type errors here: Linear 400s every tick
	// (MAQ-27), verified against api.linear.app 03/10/2026.
	doc := `query($ids: [ID!], $since: DateTimeOrDuration) { comments(
	  filter: { issue: { id: { in: $ids } }, createdAt: { gte: $since } },
	  orderBy: createdAt, first: 100
	) { nodes { id body createdAt issue { id } user { email name displayName } } } }`
	if err := c.gql(ctx, doc, map[string]any{"ids": issueIDs, "since": since.Format(time.RFC3339Nano)}, &out); err != nil {
		return nil, err
	}
	return out.Comments.Nodes, nil
}

// linearAPIError is a GraphQL-level rejection: Linear answered HTTP 200 but
// the resolver returned errors. msg carries Linear's own text, stable enough
// to classify hard rejects (MAQ-329) without re-parsing response envelopes —
// everything else (HTTP status, transport) stays an untyped transient error.
type linearAPIError struct {
	msg string
}

func (e *linearAPIError) Error() string {
	return "pipeline: linear api error: " + e.msg
}

// isEntityNotFound reports whether err is Linear's "Entity not found" hard
// reject — the archived/deleted-card signature (MAQ-269/MAQ-329: a card that
// every mutation refuses, though issue(id:) may still resolve it).
func isEntityNotFound(err error) bool {
	var apiErr *linearAPIError
	return errors.As(err, &apiErr) && strings.Contains(apiErr.msg, "Entity not found")
}

// IssueArchived probes whether the issue is archived (MAQ-329): an archived
// card still resolves through issue(id:) — readable — but every mutation
// hard-rejects with "Entity not found: Issue", so writeback loops must
// classify before treating the rejection as transient. Returns ErrIssueGone
// when the issue is deleted outright; any other error is a probe failure
// (transport, auth) that says nothing about archival state.
func (c *LinearClient) IssueArchived(ctx context.Context, issueID string) (bool, error) {
	var out struct {
		Issue struct {
			ArchivedAt *string `json:"archivedAt"`
		} `json:"issue"`
	}
	// Top-level args are String! (same live-verified strictness as
	// issueUpdate/commentCreate above).
	doc := `query($i: String!) { issue(id: $i) { archivedAt } }`
	if err := c.gql(ctx, doc, map[string]any{"i": issueID}, &out); err != nil {
		if isEntityNotFound(err) {
			// The probe tripped the same reject the writeback did: the card
			// is gone for good (deleted) rather than archived.
			return false, ErrIssueGone
		}
		return false, err
	}
	return out.Issue.ArchivedAt != nil, nil
}

// WorkflowStates returns the team's workflow states as name → id.
func (c *LinearClient) WorkflowStates(ctx context.Context, teamID string) (map[string]string, error) {
	var out struct {
		Team struct {
			States struct {
				Nodes []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"nodes"`
			} `json:"states"`
		} `json:"team"`
	}
	doc := `query($t: String!) { team(id: $t) { states { nodes { id name } } } }`
	if err := c.gql(ctx, doc, map[string]any{"t": teamID}, &out); err != nil {
		return nil, err
	}
	m := make(map[string]string, len(out.Team.States.Nodes))
	for _, n := range out.Team.States.Nodes {
		m[n.Name] = n.ID
	}
	return m, nil
}

// IssuePriority reads an issue's current board priority (0 = no priority).
// Used by the infra-failure requeue repair (MAQ-489): preserving the live
// value keeps a human re-triage authoritative instead of replaying the
// stale claim-time metadata.
func (c *LinearClient) IssuePriority(ctx context.Context, issueID string) (int, error) {
	var out struct {
		Issue struct {
			Priority int `json:"priority"`
		} `json:"issue"`
	}
	doc := `query($i: String!) { issue(id: $i) { priority } }`
	if err := c.gql(ctx, doc, map[string]any{"i": issueID}, &out); err != nil {
		return 0, err
	}
	return out.Issue.Priority, nil
}

// SetIssuePriority writes an issue's board priority. Linear accepts 0..4;
// the caller owns the policy (MAQ-489 floors terminal infra requeues).
func (c *LinearClient) SetIssuePriority(ctx context.Context, issueID string, priority int) error {
	var out struct {
		IssueUpdate struct {
			Issue struct {
				Priority int `json:"priority"`
			} `json:"issue"`
		} `json:"issueUpdate"`
	}
	doc := `mutation($i: String!, $p: Int!) {
	  issueUpdate(id: $i, input: { priority: $p }) { issue { priority } }
	}`
	return c.gql(ctx, doc, map[string]any{"i": issueID, "p": priority}, &out)
}

// UpdateIssueState moves an issue to the state with the given id and returns
// the issue's resulting state name.
func (c *LinearClient) UpdateIssueState(ctx context.Context, issueID, stateID string) (string, error) {
	var out struct {
		IssueUpdate struct {
			Issue struct {
				State struct {
					Name string `json:"name"`
				} `json:"state"`
			} `json:"issue"`
		} `json:"issueUpdate"`
	}
	// Top-level args are String! in Linear's schema; only filter comparators
	// (TeamFilter.id) are strict ID — proven live against api.linear.app
	// 02/10/2026 (ID! on team(id:) 400s; String! on TeamFilter.id.eq 400s).
	doc := `mutation($i: String!, $s: String!) {
	  issueUpdate(id: $i, input: { stateId: $s }) { issue { state { name } } }
	}`
	if err := c.gql(ctx, doc, map[string]any{"i": issueID, "s": stateID}, &out); err != nil {
		return "", err
	}
	return out.IssueUpdate.Issue.State.Name, nil
}

// CommentOnIssue posts a comment on the issue. Used by AddIssueLink: a
// comment is one atomic write (no read-modify-write of the description),
// which keeps the sync loop's exactly-once bookkeeping honest.
func (c *LinearClient) CommentOnIssue(ctx context.Context, issueID, body string) error {
	var out struct {
		CommentCreate struct {
			Success bool `json:"success"`
		} `json:"commentCreate"`
	}
	doc := `mutation($i: String!, $b: String!) {
	  commentCreate(input: { issueId: $i, body: $b }) { success }
	}`
	return c.gql(ctx, doc, map[string]any{"i": issueID, "b": body}, &out)
}

// linearProvider implements TicketProvider over the Linear API.
type linearProvider struct {
	client *LinearClient
}

// newLinearProvider resolves the credential: callers pass
// MAQUINISTA_TICKETS_API_KEY; an empty value falls back to Linear's
// documented LINEAR_API_KEY so operator setups that predate ADR-0006 keep
// working without reconfiguration.
func newLinearProvider(apiKey string) *linearProvider {
	if apiKey == "" {
		apiKey = os.Getenv("LINEAR_API_KEY")
	}
	return &linearProvider{client: NewLinearClient(apiKey)}
}

// IntakeIssues implements TicketProvider.
func (p *linearProvider) IntakeIssues(ctx context.Context, teamID string) ([]Issue, error) {
	nodes, err := p.client.TodoIssues(ctx, teamID)
	if err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(nodes))
	for _, n := range nodes {
		issues = append(issues, n.toIssue())
	}
	return issues, nil
}

// BacklogIssues implements TicketProvider (ADR-0023): the refill lane.
func (p *linearProvider) BacklogIssues(ctx context.Context, teamID string) ([]Issue, error) {
	nodes, err := p.client.BacklogIssues(ctx, teamID)
	if err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(nodes))
	for _, n := range nodes {
		issues = append(issues, n.toIssue())
	}
	return issues, nil
}

// PromoteIssue implements TicketProvider (ADR-0023): Backlog -> Todo.
func (p *linearProvider) PromoteIssue(ctx context.Context, issueID, toState string) error {
	return p.client.PromoteIssueState(ctx, issueID, toState)
}

// BoardIssues implements BoardStateSource (MAQ-483/G8): the open
// machine-labelled board snapshot the reconciler compares against tasks.
func (p *linearProvider) BoardIssues(ctx context.Context, teamID string) ([]OperatorIssue, error) {
	nodes, err := p.client.BoardIssues(ctx, teamID)
	if err != nil {
		return nil, err
	}
	issues := make([]OperatorIssue, 0, len(nodes))
	for _, n := range nodes {
		issues = append(issues, n.toOperatorIssue())
	}
	return issues, nil
}

// BlockedBy implements IssueRelations (ADR-0033): the native relation graph.
func (p *linearProvider) BlockedBy(ctx context.Context, issueIDs []string) (map[string][]IssueBlocker, error) {
	return p.client.BlockedBy(ctx, issueIDs)
}

// OperatorQueueIssues implements OperatorQueueSource (ADR-0017 OC-2).
func (p *linearProvider) OperatorQueueIssues(ctx context.Context, teamID string) ([]OperatorIssue, error) {
	nodes, err := p.client.OperatorQueueIssues(ctx, teamID)
	if err != nil {
		return nil, err
	}
	issues := make([]OperatorIssue, 0, len(nodes))
	for _, n := range nodes {
		issues = append(issues, n.toOperatorIssue())
	}
	return issues, nil
}

// Columns implements TicketProvider: canonical → Linear workflow-state ID.
func (p *linearProvider) Columns(ctx context.Context, teamID string) (map[Column]string, error) {
	states, err := p.client.WorkflowStates(ctx, teamID)
	if err != nil {
		return nil, err
	}
	out := make(map[Column]string, len(linearColumnNames))
	for col, name := range linearColumnNames {
		if id, ok := states[name]; ok {
			out[col] = id
		}
	}
	return out, nil
}

// SetIssueColumn implements TicketProvider.
func (p *linearProvider) SetIssueColumn(ctx context.Context, issueID, columnID string) error {
	_, err := p.client.UpdateIssueState(ctx, issueID, columnID)
	return err
}

// IssuePriority implements IssuePrioritizer (MAQ-489).
func (p *linearProvider) IssuePriority(ctx context.Context, issueID string) (int, error) {
	return p.client.IssuePriority(ctx, issueID)
}

// SetIssuePriority implements IssuePrioritizer (MAQ-489).
func (p *linearProvider) SetIssuePriority(ctx context.Context, issueID string, priority int) error {
	return p.client.SetIssuePriority(ctx, issueID, priority)
}

// AddIssueLink implements TicketProvider: the PR link lands as a comment —
// one atomic write per call, deduped upstream by pr_url_synced.
func (p *linearProvider) AddIssueLink(ctx context.Context, issueID, url string) error {
	return p.client.CommentOnIssue(ctx, issueID, "🔗 PR: "+url)
}

// IssueArchived implements IssueArchivalProbe (MAQ-329): lets the sync loop
// tell a hard reject (archived/deleted card) from a transient failure.
func (p *linearProvider) IssueArchived(ctx context.Context, issueID string) (bool, error) {
	return p.client.IssueArchived(ctx, issueID)
}

// CommentOnIssue implements IssueCommenter (MAQ-34): the park fan-out posts
// its needs-human note + approval paths onto the mapped issue. Delivery is
// best-effort and deduped by the fan-out's episode marker, not here.
func (p *linearProvider) CommentOnIssue(ctx context.Context, issueID, body string) error {
	return p.client.CommentOnIssue(ctx, issueID, body)
}

// ---- doctor cards (ADR-0017, ADR-0018 D5; heal queue MAQ-221) --------------
//
// Doctor findings file as machine-claimable cards: `heal` label + Todo +
// a card priority, so the bridge intake claims them exactly like pipeline
// tickets (Otavio, 07/12/2026: doctor findings are picked up and fixed by
// maquinista agents themselves, not read off a board by a human). The
// legacy `operator` label stays human-actioned and mutually exclusive with
// `pipeline` (ADR-0017 §1); the dedup still lives with the card's system of
// record (operator_cards table), never here — this surface is fire-and-
// report, exactly-once is the caller's job, same stance as AddIssueLink.

// OperatorLabelName is ADR-0017's human-action label. First-class queue
// marker: a card is either machine-claimable (pipeline) or human-actioned
// (operator), never both. Kept for the legacy cards; the doctor files with
// HealLabelName since MAQ-221.
const OperatorLabelName = "operator"

// HealLabelName is the doctor's machine-claimable queue label (MAQ-221):
// heal cards ride the intake into healer-role tasks instead of the
// human-actioned operator queue.
const HealLabelName = "heal"

// HealCardPriority is the Linear priority filed on heal cards (High). The
// board shows the queue class as a number; the claim-time task priority
// (queue-jumping) lives in ClaimIssue.
const HealCardPriority = 2

// IssueRef identifies a filed doctor card on the board.
type IssueRef struct {
	ID  string // provider's stable id (update/close handle)
	Key string // human key ("MAQ-77")
	URL string
}

// resolveLabelID returns the id of the team's (or workspace-wide) label
// `name`, creating the team label when missing. A label scoped to a
// different team is ignored — this team must own its marker.
func (c *LinearClient) resolveLabelID(ctx context.Context, teamID, name string) (string, error) {
	var out struct {
		IssueLabels struct {
			Nodes []struct {
				ID   string `json:"id"`
				Team *struct {
					ID string `json:"id"`
				} `json:"team"`
			} `json:"nodes"`
		} `json:"issueLabels"`
	}
	doc := `query($n: String!) { issueLabels(filter: { name: { eq: $n } }) { nodes { id team { id } } } }`
	if err := c.gql(ctx, doc, map[string]any{"n": name}, &out); err != nil {
		return "", err
	}
	for _, n := range out.IssueLabels.Nodes {
		if n.Team == nil || n.Team.ID == teamID {
			return n.ID, nil
		}
	}
	// Missing on this team → create it (ADR-0017: the label must exist; an
	// unlabeled doctor card is by construction invisible to the machine).
	var created struct {
		IssueLabelCreate struct {
			IssueLabel struct {
				ID string `json:"id"`
			} `json:"issueLabel"`
		} `json:"issueLabelCreate"`
	}
	create := `mutation($n: String!, $t: String!) {
	  issueLabelCreate(input: { name: $n, teamId: $t }) { issueLabel { id } }
	}`
	if err := c.gql(ctx, create, map[string]any{"n": name, "t": teamID}, &created); err != nil {
		return "", fmt.Errorf("pipeline: creating %s label: %w", name, err)
	}
	return created.IssueLabelCreate.IssueLabel.ID, nil
}

// FileHealCard creates the board-side doctor card (MAQ-221): an issue in
// teamID carrying the `heal` label + a card priority, placed in "Todo" when
// that state exists (ADR-0017's watcher reads active states; a card parked
// in Backlog would re-create MAQ-60's silent morning). The bridge intake
// claims it like a pipeline ticket. Returns the issue reference.
func (c *LinearClient) FileHealCard(ctx context.Context, teamID, title, description string) (IssueRef, error) {
	labelID, err := c.resolveLabelID(ctx, teamID, HealLabelName)
	if err != nil {
		return IssueRef{}, fmt.Errorf("pipeline: resolve %s label: %w", HealLabelName, err)
	}
	// Todo placement is best-effort: teams may rename the column; the card
	// still files, only in the team's default state.
	stateID := ""
	if states, err := c.WorkflowStates(ctx, teamID); err == nil {
		stateID = states["Todo"]
	}

	var out struct {
		IssueCreate struct {
			Issue struct {
				ID         string `json:"id"`
				Identifier string `json:"identifier"`
				URL        string `json:"url"`
			} `json:"issue"`
			Success bool `json:"success"`
		} `json:"issueCreate"`
	}
	doc := `mutation($t: String!, $title: String!, $d: String!, $l: [String!], $s: String, $p: Int) {
	  issueCreate(input: { teamId: $t, title: $title, description: $d, labelIds: $l, stateId: $s, priority: $p }) {
	    issue { id identifier url }
	    success
	  }
	}`
	vars := map[string]any{"t": teamID, "title": title, "d": description, "l": []string{labelID}, "p": HealCardPriority}
	if stateID != "" {
		vars["s"] = stateID
	}
	if err := c.gql(ctx, doc, vars, &out); err != nil {
		return IssueRef{}, err
	}
	iss := out.IssueCreate.Issue
	if iss.ID == "" {
		return IssueRef{}, fmt.Errorf("pipeline: issueCreate returned no issue")
	}
	return IssueRef{ID: iss.ID, Key: iss.Identifier, URL: iss.URL}, nil
}

// CloseCard moves a filed card to Done (ADR-0017: closure lines — a healed
// card must not linger as open debt). Best-effort by contract: callers log
// failures and retry on their next pass.
func (c *LinearClient) CloseCard(ctx context.Context, teamID, issueID string) error {
	states, err := c.WorkflowStates(ctx, teamID)
	if err != nil {
		return err
	}
	doneID, ok := states["Done"]
	if !ok {
		return fmt.Errorf("pipeline: team has no Done state")
	}
	_, err = c.UpdateIssueState(ctx, issueID, doneID)
	return err
}

// LinearCardFiler adapts LinearClient to the doctor.Filer contract
// (structural typing — the doctor defines the interface, this type
// satisfies it). One instance per daemon; teamID from the tickets env.
type LinearCardFiler struct {
	Client *LinearClient
	TeamID string
}

// FileCard implements doctor.Filer.
func (f LinearCardFiler) FileCard(ctx context.Context, title, body string) (id, key, url string, err error) {
	ref, err := f.Client.FileHealCard(ctx, f.TeamID, title, body)
	if err != nil {
		return "", "", "", err
	}
	return ref.ID, ref.Key, ref.URL, nil
}

// CloseCard implements doctor.Filer.
func (f LinearCardFiler) CloseCard(ctx context.Context, issueID string) error {
	return f.Client.CloseCard(ctx, f.TeamID, issueID)
}

// RecentComments implements CommentFetcher (MAQ-11). Author is the email
// when the API exposes it, else the display name, else the account name.
func (p *linearProvider) RecentComments(ctx context.Context, issueIDs []string, since time.Time) ([]IssueComment, error) {
	if len(issueIDs) == 0 {
		return nil, nil
	}
	nodes, err := p.client.Comments(ctx, issueIDs, since)
	if err != nil {
		return nil, err
	}
	out := make([]IssueComment, 0, len(nodes))
	for _, n := range nodes {
		ic := IssueComment{
			ID:        n.ID,
			IssueID:   n.Issue.ID,
			Body:      n.Body,
			CreatedAt: n.CreatedAt,
		}
		if n.User != nil {
			switch {
			case n.User.Email != "":
				ic.Author = n.User.Email
			case n.User.DisplayName != "":
				ic.Author = n.User.DisplayName
			default:
				ic.Author = n.User.Name
			}
		}
		out = append(out, ic)
	}
	return out, nil
}
