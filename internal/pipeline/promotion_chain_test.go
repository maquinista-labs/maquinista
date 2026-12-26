package pipeline

// ADR-0033 G2: chain edges gate promotion and intake, and reaching Done
// unlocks the successor in the same admission pass.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func chainIssue(n int) Issue {
	iss := backlogIssue(n, 2, validBacklogDescription("ready chain member"))
	iss.Labels = []string{PipelineLabelName}
	return iss
}

// noRelationsTickets is a working TicketProvider without the ADR-0033
// capability. Embedding fakeTickets would inherit BlockedBy, so this forwards
// the base methods explicitly.
type noRelationsTickets struct{ f *fakeTickets }

func (n noRelationsTickets) IntakeIssues(ctx context.Context, teamID string) ([]Issue, error) {
	return n.f.IntakeIssues(ctx, teamID)
}
func (n noRelationsTickets) BacklogIssues(ctx context.Context, teamID string) ([]Issue, error) {
	return n.f.BacklogIssues(ctx, teamID)
}
func (n noRelationsTickets) PromoteIssue(ctx context.Context, issueID, toState string) error {
	return n.f.PromoteIssue(ctx, issueID, toState)
}
func (n noRelationsTickets) Columns(ctx context.Context, teamID string) (map[Column]string, error) {
	return n.f.Columns(ctx, teamID)
}
func (n noRelationsTickets) SetIssueColumn(ctx context.Context, issueID, columnID string) error {
	return n.f.SetIssueColumn(ctx, issueID, columnID)
}
func (n noRelationsTickets) AddIssueLink(ctx context.Context, issueID, url string) error {
	return n.f.AddIssueLink(ctx, issueID, url)
}

// partialRelationsTickets answers the relation capability but omits requested
// ids. That is the partial-graph shape blockedVerdicts must hold closed — an
// absent entry is unreadable, never "no blockers".
type partialRelationsTickets struct{ *fakeTickets }

func (p partialRelationsTickets) BlockedBy(ctx context.Context, issueIDs []string) (map[string][]IssueBlocker, error) {
	return map[string][]IssueBlocker{}, nil
}

// TestPromoteChain_BlockedGuardAndSuccessorOnDone is the G2 integration
// contract: a -> b -> c. Only the unlocked first card moves; when it reaches
// Done, b is promoted in that pass and claimed within two ticks; c stays
// untouched while b is not Done.
func TestPromoteChain_BlockedGuardAndSuccessorOnDone(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := promoteCfg()
	cfg.Promote.BurstCap = 3

	a, b, c := chainIssue(90), chainIssue(91), chainIssue(92)
	prov := &fakeTickets{
		backlog: []Issue{a, b, c},
		blockersByIssue: map[string][]IssueBlocker{
			a.ID: nil,
			b.ID: {{ID: a.ID, Key: a.Key, State: "Backlog"}},
			c.ID: {{ID: b.ID, Key: b.Key, State: "Backlog"}},
		},
	}

	// Tick 1: a is the only unblocked member.
	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("tick 1 promote: %v", err)
	}
	if res.Promoted != 1 || len(prov.promotes) != 1 || prov.promotes[0].issueID != a.ID {
		t.Fatalf("tick 1 promoted = %+v (provider %v), want only a", res, prov.promotes)
	}
	if res.Blocked != 2 {
		t.Fatalf("tick 1 blocked = %d, want b and c", res.Blocked)
	}

	// a reaches Done. The board would remove it from Backlog; b's blocker is
	// now satisfied. c is still held by b.
	prov.backlog = []Issue{b, c}
	prov.blockersByIssue = map[string][]IssueBlocker{
		b.ID: {{ID: a.ID, Key: a.Key, State: "Done", Done: true}},
		c.ID: {{ID: b.ID, Key: b.Key, State: "Backlog"}},
	}

	// Tick 2 (the promote pass after Done): b is unlocked in this same pass.
	res, err = promoteBacklog(ctx, pool, prov, cfg, 0, time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("tick 2 promote: %v", err)
	}
	if res.Promoted != 1 || len(prov.promotes) != 2 || prov.promotes[1].issueID != b.ID {
		t.Fatalf("tick 2 promoted = %+v (provider %v), want only b", res, prov.promotes)
	}
	if res.Blocked != 1 {
		t.Fatalf("tick 2 blocked = %d, want c held", res.Blocked)
	}
	for _, p := range prov.promotes {
		if p.issueID == c.ID {
			t.Fatal("c promoted while b is not Done")
		}
	}
	var cTasks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, c.ID).Scan(&cTasks); err != nil {
		t.Fatalf("count c tasks: %v", err)
	}
	if cTasks != 0 {
		t.Fatalf("c task rows = %d, want 0 while blocked", cTasks)
	}

	// Tick 3 (claim pass): b is in Todo now, so it is claimed. Done -> claim
	// took two bridge ticks (promote, then claim).
	prov.todo = []Issue{b}
	seen, claimed, err := claimReady(ctx, pool, prov, cfg)
	if err != nil {
		t.Fatalf("tick 3 claim: %v", err)
	}
	if seen != 1 || claimed != 1 {
		t.Fatalf("tick 3 claim seen/claimed = %d/%d, want 1/1", seen, claimed)
	}
	var bTasks int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, b.ID).Scan(&bTasks); err != nil {
		t.Fatalf("count b tasks: %v", err)
	}
	if bTasks != 1 {
		t.Fatalf("b task rows = %d, want 1", bTasks)
	}
}

// TestPromoteChain_CycleHoldsAndDoesNotRepromote: a cycle is loud and holds
// every member; it neither deadlocks the pass nor re-promotes a member.
func TestPromoteChain_CycleHoldsAndDoesNotRepromote(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := promoteCfg()

	a, b := chainIssue(93), chainIssue(94)
	prov := &fakeTickets{
		backlog: []Issue{a, b},
		blockersByIssue: map[string][]IssueBlocker{
			a.ID: {{ID: b.ID, Key: b.Key, State: "Backlog"}},
			b.ID: {{ID: a.ID, Key: a.Key, State: "Backlog"}},
		},
	}
	res, err := promoteBacklog(ctx, pool, prov, cfg, 0, time.Now())
	if err != nil {
		t.Fatalf("cycle promote: %v", err)
	}
	if res.Promoted != 0 || len(prov.promotes) != 0 {
		t.Fatalf("cycle promoted %v, want none", prov.promotes)
	}
	if res.HoldReason != PromoteHoldBlockedCycle || res.BlockedCycle != 2 {
		t.Fatalf("cycle result = %+v, want hold %q with 2 cycle members", res, PromoteHoldBlockedCycle)
	}

	// a reaches Done, but the stale b→a edge remains on the board (a is still
	// an in-memory Backlog candidate here). The satisfied edge must not keep
	// the pair deadlocked, and a must not be re-promoted.
	prov.blockersByIssue = map[string][]IssueBlocker{
		a.ID: {{ID: b.ID, Key: b.Key, State: "Backlog"}},
		b.ID: {{ID: a.ID, Key: a.Key, State: "Done", Done: true}},
	}
	res, err = promoteBacklog(ctx, pool, prov, cfg, 0, time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("unblocked promote: %v", err)
	}
	if res.Promoted != 1 || len(prov.promotes) != 1 || prov.promotes[0].issueID != b.ID {
		t.Fatalf("after Done broke the cycle promoted = %+v (%v), want only b", res, prov.promotes)
	}
	for _, p := range prov.promotes {
		if p.issueID == a.ID {
			t.Fatal("a re-promoted after it reached Done")
		}
	}
}

// TestPromoteChain_FailsClosed pins the hard gate: an unreadable relation
// graph (error, missing capability, missing map entry) promotes nothing.
func TestPromoteChain_FailsClosed(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := promoteCfg()

	for _, tc := range []struct {
		name string
		prov TicketProvider
	}{
		{
			name: "relation read error",
			prov: &fakeTickets{
				backlog:     []Issue{chainIssue(95)},
				blockersErr: errors.New("linear down"),
			},
		},
		{
			name: "provider without relations",
			prov: noRelationsTickets{f: &fakeTickets{backlog: []Issue{chainIssue(95)}}},
		},
		{
			name: "relation graph omits issue",
			prov: partialRelationsTickets{&fakeTickets{backlog: []Issue{chainIssue(95)}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := promoteBacklog(ctx, pool, tc.prov, cfg, 0, time.Now())
			if err != nil {
				t.Fatalf("promoteBacklog: %v", err)
			}
			if res.Promoted != 0 || res.HoldReason != PromoteHoldRelationsUnavailable {
				t.Fatalf("result = %+v, want no promotion and %q", res, PromoteHoldRelationsUnavailable)
			}
		})
	}
}

// TestBlockedVerdicts_Reasons covers the per-blocker classification without a
// running promotion pass.
func TestBlockedVerdicts_Reasons(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	subject := chainIssue(96)
	cases := []struct {
		name   string
		block  IssueBlocker
		reason string
	}{
		{"pending", IssueBlocker{ID: "b1", Key: "MAQ-1", State: "Backlog"}, PromoteHoldBlocked},
		{"done", IssueBlocker{ID: "b2", Key: "MAQ-2", State: "Done", Done: true}, ""},
		{"canceled", IssueBlocker{ID: "b3", Key: "MAQ-3", State: "Canceled"}, PromoteHoldBlockerCanceled},
		{"unknown state", IssueBlocker{ID: "b4", Key: "MAQ-4", State: ""}, PromoteHoldBlockedUnknown},
		{"deleted blocker", IssueBlocker{Key: "unknown"}, PromoteHoldBlockedUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := &fakeTickets{blockersByIssue: map[string][]IssueBlocker{subject.ID: {tc.block}}}
			verdicts, _, err := blockedVerdicts(ctx, pool, prov, []Issue{subject})
			if err != nil {
				t.Fatalf("blockedVerdicts: %v", err)
			}
			if got := verdicts[subject.ID]; got != tc.reason {
				t.Fatalf("reason = %q, want %q", got, tc.reason)
			}
		})
	}
}

// TestBlockedVerdicts_LocalDoneSatisfies: a blocker whose mapped task is done
// unlocks its successor even before the board card mirrors Done.
func TestBlockedVerdicts_LocalDoneSatisfies(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	blocker := chainIssue(97)
	subject := chainIssue(98)
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('blocker-task', 'done predecessor', 'done')`)
	execOK(t, pool, `INSERT INTO ticket_issue_map (issue_id, issue_key, team_id, task_id) VALUES ($1, $2, 'team-maq', 'blocker-task')`, blocker.ID, blocker.Key)

	prov := &fakeTickets{blockersByIssue: map[string][]IssueBlocker{
		subject.ID: {{ID: blocker.ID, Key: blocker.Key, State: "Backlog"}},
	}}
	verdicts, counts, err := blockedVerdicts(ctx, pool, prov, []Issue{subject})
	if err != nil {
		t.Fatalf("blockedVerdicts: %v", err)
	}
	if verdicts[subject.ID] != "" || counts.Blocked != 0 {
		t.Fatalf("local done blocker still held: verdicts=%v counts=%+v", verdicts, counts)
	}
}

// TestClaimReady_BlockedCardStaysTodo is the intake defense-in-depth guard: a
// blocked Todo card creates no task and is not an error.
func TestClaimReady_BlockedCardStaysTodo(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := promoteCfg()

	blocker := chainIssue(99)
	subject := chainIssue(100)
	prov := &fakeTickets{
		todo: []Issue{subject},
		blockersByIssue: map[string][]IssueBlocker{
			subject.ID: {{ID: blocker.ID, Key: blocker.Key, State: "In Progress"}},
		},
	}
	seen, claimed, err := claimReady(ctx, pool, prov, cfg)
	if err != nil {
		t.Fatalf("claimReady: %v", err)
	}
	if seen != 1 || claimed != 0 {
		t.Fatalf("seen/claimed = %d/%d, want 1/0", seen, claimed)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, subject.ID).Scan(&n); err != nil {
		t.Fatalf("count tasks: %v", err)
	}
	if n != 0 {
		t.Fatalf("blocked Todo card tasks = %d, want 0", n)
	}
}

// TestPromoteChainAlarm_RelationsUnavailableExactlyOnce: an unreadable
// relation graph is loud once per episode, silent while it persists, and
// re-arms after a successful read and a fresh outage (ADR-0033 D2.5).
func TestPromoteChainAlarm_RelationsUnavailableExactlyOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordPromotionTick(ctx, pool, PromoteResult{
		RelationsUnavailable: 2,
		HoldReason:           PromoteHoldRelationsUnavailable,
	})
	if err := promoteChainAlarmPass(ctx, pool); err != nil {
		t.Fatalf("first relation alarm: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "cannot read chain edges") || !strings.Contains(notes[0], "relations_unavailable") {
		t.Fatalf("want one relation-unavailable note, got %v", notes)
	}
	if err := promoteChainAlarmPass(ctx, pool); err != nil {
		t.Fatalf("second relation alarm: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("same relation episode fired again, notes = %d", n)
	}

	// A successful read ends the episode; a later outage is a new one. Put the
	// previous alarm in the past so the re-arm is deterministic.
	recordPromotionTick(ctx, pool, PromoteResult{})
	execOK(t, pool, `UPDATE bridge_heartbeat SET promote_relations_alarm_at = NOW() - INTERVAL '1 hour' WHERE id = 1`)
	recordPromotionTick(ctx, pool, PromoteResult{
		RelationsUnavailable: 1,
		HoldReason:           PromoteHoldRelationsUnavailable,
	})
	if err := promoteChainAlarmPass(ctx, pool); err != nil {
		t.Fatalf("fresh relation alarm: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 2 {
		t.Fatalf("fresh relation episode must fire once more, notes = %d", n)
	}
}

// TestPromoteChainAlarm_CycleExactlyOnce: a blocker cycle notes once per
// episode and re-arms only after the cycle clears (ADR-0033 D2.6).
func TestPromoteChainAlarm_CycleExactlyOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	recordPromotionTick(ctx, pool, PromoteResult{
		BlockedCycle: 2,
		HoldReason:   PromoteHoldBlockedCycle,
	})
	if err := promoteChainAlarmPass(ctx, pool); err != nil {
		t.Fatalf("first cycle alarm: %v", err)
	}
	notes := outboxPipelineNotes(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "chain cycle") || !strings.Contains(notes[0], "blocked_cycle") {
		t.Fatalf("want one cycle note, got %v", notes)
	}
	if err := promoteChainAlarmPass(ctx, pool); err != nil {
		t.Fatalf("second cycle alarm: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 1 {
		t.Fatalf("same cycle episode fired again, notes = %d", n)
	}

	recordPromotionTick(ctx, pool, PromoteResult{})
	execOK(t, pool, `UPDATE bridge_heartbeat SET promote_cycle_alarm_at = NOW() - INTERVAL '1 hour' WHERE id = 1`)
	recordPromotionTick(ctx, pool, PromoteResult{
		BlockedCycle: 3,
		HoldReason:   PromoteHoldBlockedCycle,
	})
	if err := promoteChainAlarmPass(ctx, pool); err != nil {
		t.Fatalf("fresh cycle alarm: %v", err)
	}
	if n := len(outboxPipelineNotes(t, pool)); n != 2 {
		t.Fatalf("fresh cycle episode must fire once more, notes = %d", n)
	}
}
