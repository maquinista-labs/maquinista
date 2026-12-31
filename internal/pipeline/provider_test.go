package pipeline

import (
	"context"
	"testing"
)

func TestColumn_String(t *testing.T) {
	want := map[Column]string{
		ColInProgress:       "In Progress",
		ColInReview:         "In Review",
		ColChangesRequested: "Changes Requested",
		ColNeedsHuman:       "Needs Human",
		ColDone:             "Done",
		ColBacklog:          "Backlog",
	}
	for col, name := range want {
		if got := col.String(); got != name {
			t.Errorf("Column(%d).String() = %q, want %q", col, got, name)
		}
		if c, ok := columnFromName(name); !ok || c != col {
			t.Errorf("columnFromName(%q) = (%v, %v), want (%v, true)", name, c, ok, col)
		}
	}
	if got := Column(99).String(); got != "" {
		t.Errorf("unknown column String() = %q, want empty", got)
	}
	if _, ok := columnFromName("Code Review"); ok {
		t.Error("non-canonical name resolved; want false")
	}
}

func TestNewProvider(t *testing.T) {
	for _, name := range []string{"linear", ""} {
		p, err := NewProvider(name, "k", nil)
		if err != nil || p == nil {
			t.Errorf("NewProvider(%q): provider=%v err=%v, want a provider and nil error", name, p, err)
		}
	}
	if _, err := NewProvider("jira", "k", nil); err == nil {
		t.Error("unknown provider name accepted; want an error naming the supported set")
	}
}

// updCall records one SetIssueColumn invocation.
type updCall struct {
	issueID, columnID string
}

// linkCall records one AddIssueLink invocation.
type linkCall struct {
	issueID, url string
}

// priorityCall records one SetIssuePriority invocation (MAQ-489).
type priorityCall struct {
	issueID  string
	priority int
}

// fakeTickets is the in-memory TicketProvider used by bridge and sync tests.
// It implements IssueArchivalProbe (MAQ-329): archived carries the per-issue
// verdict, probeErr simulates a probe failure (transport/auth), probes
// records every IssueArchived call. An empty archived map means every card
// is live — the pre-MAQ-329 retry semantics.
type fakeTickets struct {
	todo             []Issue
	todoErr          error
	backlog          []Issue
	backlogErr       error
	cols             map[Column]string // canonical column -> provider column id
	colsErr          error
	updates          []updCall
	updErr           error
	promotes         []updCall
	promoteErr       error
	links            []linkCall
	linkErr          error
	priorities       map[string]int // current board priority per issue (read seam)
	priorityUpdates  []priorityCall
	priorityReadErr  error
	priorityWriteErr error
	archived         map[string]bool
	probeErr         error
	probes           []string
	board            []OperatorIssue
	boardErr         error
	// ADR-0033 chain edges. A nil map means every requested issue has an
	// empty blocker set (unblocked); blockersByIssue overrides specific
	// cards. blockersErr simulates an unreadable relation graph.
	blockersByIssue map[string][]IssueBlocker
	blockersErr     error
}

func (f *fakeTickets) IntakeIssues(ctx context.Context, teamID string) ([]Issue, error) {
	return f.todo, f.todoErr
}

func (f *fakeTickets) BacklogIssues(ctx context.Context, teamID string) ([]Issue, error) {
	return f.backlog, f.backlogErr
}

func (f *fakeTickets) PromoteIssue(ctx context.Context, issueID, toState string) error {
	f.promotes = append(f.promotes, updCall{issueID: issueID, columnID: toState})
	return f.promoteErr
}

func (f *fakeTickets) Columns(ctx context.Context, teamID string) (map[Column]string, error) {
	return f.cols, f.colsErr
}

func (f *fakeTickets) SetIssueColumn(ctx context.Context, issueID, columnID string) error {
	f.updates = append(f.updates, updCall{issueID: issueID, columnID: columnID})
	return f.updErr
}

func (f *fakeTickets) AddIssueLink(ctx context.Context, issueID, url string) error {
	f.links = append(f.links, linkCall{issueID: issueID, url: url})
	return f.linkErr
}

func (f *fakeTickets) IssuePriority(ctx context.Context, issueID string) (int, error) {
	if f.priorityReadErr != nil {
		return 0, f.priorityReadErr
	}
	return f.priorities[issueID], nil
}

func (f *fakeTickets) SetIssuePriority(ctx context.Context, issueID string, priority int) error {
	f.priorityUpdates = append(f.priorityUpdates, priorityCall{issueID: issueID, priority: priority})
	return f.priorityWriteErr
}

func (f *fakeTickets) IssueArchived(ctx context.Context, issueID string) (bool, error) {
	f.probes = append(f.probes, issueID)
	if f.probeErr != nil {
		return false, f.probeErr
	}
	return f.archived[issueID], nil
}

func (f *fakeTickets) BoardIssues(ctx context.Context, teamID string) ([]OperatorIssue, error) {
	return f.board, f.boardErr
}

func (f *fakeTickets) BlockedBy(ctx context.Context, issueIDs []string) (map[string][]IssueBlocker, error) {
	if f.blockersErr != nil {
		return nil, f.blockersErr
	}
	out := make(map[string][]IssueBlocker, len(issueIDs))
	for _, id := range issueIDs {
		out[id] = f.blockersByIssue[id]
	}
	return out, nil
}

// bareTickets is the pre-MAQ-329 provider shape: TicketProvider without the
// IssueArchivalProbe capability. Used to pin the sync loop's fallback — no
// probe, no drain, the retry-on-next-tick contract survives verbatim. A
// deliberately standalone type: embedding fakeTickets would inherit its
// probe method and satisfy the capability.
type bareTickets struct {
	links   []linkCall
	linkErr error
}

func (b *bareTickets) IntakeIssues(ctx context.Context, teamID string) ([]Issue, error) {
	return nil, nil
}

func (b *bareTickets) BacklogIssues(ctx context.Context, teamID string) ([]Issue, error) {
	return nil, ErrUnsupported
}

func (b *bareTickets) PromoteIssue(ctx context.Context, issueID, toState string) error {
	return ErrUnsupported
}

func (b *bareTickets) Columns(ctx context.Context, teamID string) (map[Column]string, error) {
	return nil, nil
}

func (b *bareTickets) SetIssueColumn(ctx context.Context, issueID, columnID string) error {
	return nil
}

func (b *bareTickets) AddIssueLink(ctx context.Context, issueID, url string) error {
	b.links = append(b.links, linkCall{issueID: issueID, url: url})
	return b.linkErr
}

// fullCols is the canonical → provider-id map a working board returns.
func fullCols() map[Column]string {
	return map[Column]string{
		ColInProgress:       "s-ip",
		ColInReview:         "s-ir",
		ColChangesRequested: "s-cr",
		ColNeedsHuman:       "s-nh",
		ColDone:             "s-d",
		ColBacklog:          "s-b",
	}
}
