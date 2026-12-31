package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseDecisionComment(t *testing.T) {
	cases := []struct {
		body   string
		action string
		reason string
		ok     bool
	}{
		{"approve", "approve", "", true},
		{"Approve.", "approve", "", true},
		{"maquinista approve", "approve", "", true},
		{"maquina approve", "approve", "", true},
		{"maquina reject needs a different approach", "reject", "needs a different approach", true},
		{"approve head", "approve", "", true},
		{"approve reround", "reround", "", true},
		{"reject", "reject", "", true},
		{"reject: branch conflicts with main", "reject", "branch conflicts with main", true},
		{"maquinista reject needs a different approach", "reject", "needs a different approach", true},
		{"please approve this", "", "", false},
		{"rejected", "", "", false},
		{"approve now", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		got, ok := ParseDecisionComment(c.body)
		if ok != c.ok || got.Action != c.action || got.Reason != c.reason {
			t.Errorf("ParseDecisionComment(%q) = (%+v, %v), want (%s,%q,%v)", c.body, got, ok, c.action, c.reason, c.ok)
		}
	}
}

func TestRejectRef_PendingApprovalTransitions(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES ('rej-1', 'parked task', 'pending_approval')`)

	out, err := RejectRef(ctx, pool, "rej-1", "not now", "operator")
	if err != nil {
		t.Fatal(err)
	}
	if !out.Rejected || out.Status != "pending_approval" {
		t.Fatalf("outcome = %+v, want rejected from pending_approval", out)
	}
	if got := taskCol(t, pool, "rej-1", "status"); got != "rejected" {
		t.Fatalf("status = %q, want rejected", got)
	}
	if got := taskCol(t, pool, "rej-1", "COALESCE(rejection_reason, '')"); got != "not now" {
		t.Errorf("rejection_reason = %q, want not now", got)
	}

	// A second reject is a clean no-op, not an error.
	out2, err := RejectRef(ctx, pool, "rej-1", "again", "operator")
	if err != nil || out2.Rejected || out2.Status != "rejected" {
		t.Fatalf("second reject = (%+v, %v), want no-op on rejected", out2, err)
	}
}

func TestCommentApprovalsOnce_RejectAndReround(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES ('dec-1', 'parked one', 'pending_approval')`)
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES ('dec-2', 'parked two', 'pending_approval')`)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id, pending_state)
		VALUES ('issue-dec-1', 'MAQ-901', 'team-1', 'dec-1', 'Needs Human')`)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id, pending_state)
		VALUES ('issue-dec-2', 'MAQ-902', 'team-1', 'dec-2', 'Needs Human')`)

	var rejects, rerounds []string
	ca := CommentApprover{
		Approvers: []string{"op@example.com"},
		Reject: func(ctx context.Context, taskID, actor, reason string) (*RejectOutcome, error) {
			rejects = append(rejects, taskID+"|"+reason)
			return &RejectOutcome{TaskID: taskID, Status: "pending_approval", Rejected: true}, nil
		},
		ApproveDecision: func(ctx context.Context, taskID, actor, decision string) (*ApproveOutcome, error) {
			rerounds = append(rerounds, taskID+"|"+decision)
			return &ApproveOutcome{TaskID: taskID, Status: "pending_approval", Reround: true}, nil
		},
	}
	prov := &fakeCommentProvider{comments: []IssueComment{
		{ID: "c-rej", IssueID: "issue-dec-1", Body: "reject: wrong branch", Author: "op@example.com"},
		{ID: "c-rr", IssueID: "issue-dec-2", Body: "approve reround", Author: "op@example.com"},
	}}

	n, err := CommentApprovalsOnce(ctx, pool, prov, "team-1", ca)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 || len(rejects) != 1 || len(rerounds) != 1 {
		t.Fatalf("n=%d rejects=%v rerounds=%v, want 1 each", n, rejects, rerounds)
	}
	if rejects[0] != "dec-1|wrong branch" || rerounds[0] != "dec-2|reround" {
		t.Fatalf("calls = %v / %v", rejects, rerounds)
	}
}

func TestPendingApprovalAgingPass_OncePerWaitingEpisode(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, status_since)
		VALUES ('age-1', 'forgotten park', 'pending_approval', NOW() - INTERVAL '25 hours')`)
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, status_since)
		VALUES ('age-2', 'fresh park', 'pending_approval', NOW() - INTERVAL '1 hour')`)

	for i := 0; i < 3; i++ {
		n, err := PendingApprovalAgingPass(ctx, pool, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && n != 1 {
			t.Fatalf("first pass reminded = %d, want 1", n)
		}
		if i > 0 && n != 0 {
			t.Fatalf("pass %d reminded = %d, want 0 (exactly-once)", i, n)
		}
	}
	var notes int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'age-1'`, NotifyAgentID).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Fatalf("reminder notes = %d, want 1", notes)
	}
	var text string
	if err := pool.QueryRow(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'age-1'`, NotifyAgentID).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "approve") || !strings.Contains(text, "reject") {
		t.Errorf("reminder %q must name both decisions", text)
	}
}

func TestDecisionPollOnce_CommentFetchFailureStillReminds(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, status_since)
		VALUES ('age-outage', 'forgotten during outage', 'pending_approval', NOW() - INTERVAL '25 hours')`)
	// A ticket mapping makes the comment leg run and hit the failing fetcher.
	execOK(t, pool, `
		INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id, pending_state)
		VALUES ('issue-age-outage', 'MAQ-903', 'team-1', 'age-outage', 'Needs Human')`)

	prov := &fakeCommentProvider{err: errors.New("linear unavailable")}
	res, err := DecisionPollOnce(ctx, pool, prov, "team-1", CommentApprover{}, 24*time.Hour)
	if err == nil {
		t.Fatal("want the comment fetch error aggregated into the tick result")
	}
	if res.Reminded != 1 {
		t.Fatalf("reminded = %d, want 1 even when RecentComments fails", res.Reminded)
	}
	var notes int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_outbox
		WHERE agent_id = $1 AND content->>'task_id' = 'age-outage'`, NotifyAgentID).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Fatalf("reminder notes = %d, want 1 during a ticket outage", notes)
	}
}
