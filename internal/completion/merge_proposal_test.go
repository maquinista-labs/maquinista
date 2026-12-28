package completion

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// proposalGh is the minimal GhRunner fake for the MAQ-491 completion path.
// PRComments replays the bodies PRPostComment has seen, so a duplicate
// envelope exercises the real marker scan.
type proposalGh struct {
	postedBodies []string
	postErr      error
}

var _ pipeline.GhRunner = (*proposalGh)(nil)

func (f *proposalGh) PRChecks(context.Context, int) (string, error) { return pipeline.ChecksNone, nil }
func (f *proposalGh) PRMergeSquash(context.Context, int) error      { return nil }
func (f *proposalGh) PRComments(_ context.Context, _ int, _ time.Time) ([]pipeline.PRComment, error) {
	comments := make([]pipeline.PRComment, 0, len(f.postedBodies))
	for i, body := range f.postedBodies {
		comments = append(comments, pipeline.PRComment{ID: int64(i + 1), Body: body})
	}
	return comments, nil
}
func (f *proposalGh) PRPostComment(_ context.Context, _ int, body string) error {
	if f.postErr != nil {
		return f.postErr
	}
	f.postedBodies = append(f.postedBodies, body)
	return nil
}
func (f *proposalGh) PRUpdateBranch(context.Context, int, string) error { return nil }
func (f *proposalGh) PRExistsForHead(context.Context, string) (string, error) {
	return "", nil
}
func (f *proposalGh) PROpenForKey(context.Context, string) (string, error) { return "", nil }
func (f *proposalGh) PRCreate(context.Context, string, string, string) (string, error) {
	return "", nil
}

// TestHandleLine_Done_PostsMergeProposal is the MAQ-491 headline: a merger
// done envelope's proof lands as a PR comment host-side, and replaying the
// same envelope does not duplicate it.
func TestHandleLine_Done_PostsMergeProposal(t *testing.T) {
	pool := testPool(t)
	g := &proposalGh{}
	h := NewHandler(pool, g)
	seedTicketTask(t, pool, "mtask-proposal", "@merger-mtask-proposal-r1")
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ('merger-mtask-proposal-r1', 'sess', 'win', 'working', 'merger', 'pi')`); err != nil {
		t.Fatalf("seed merger: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		UPDATE tasks SET pr_url='https://github.com/o/r/pull/286' WHERE id='mtask-proposal'`); err != nil {
		t.Fatalf("seed pr: %v", err)
	}

	ack := ackOf(t, h.HandleLine("merger-mtask-proposal-r1",
		doneLine("mtask-proposal", "## Merge proposal\n\n- rebased\n- checks green", "", 1)))
	if !ack.OK {
		t.Fatalf("ack = %+v, want ok", ack)
	}
	if len(g.postedBodies) != 1 {
		t.Fatalf("posted %d comments, want 1", len(g.postedBodies))
	}
	if !strings.Contains(g.postedBodies[0], "Merge proposal") {
		t.Fatalf("posted body = %q, want the proof text", g.postedBodies[0])
	}

	replay := ackOf(t, h.HandleLine("merger-mtask-proposal-r1",
		doneLine("mtask-proposal", "## Merge proposal\n\n- rebased\n- checks green", "", 1)))
	if !replay.OK || !replay.Duplicate {
		t.Fatalf("replay ack = %+v, want ok duplicate", replay)
	}
	if len(g.postedBodies) != 1 {
		t.Fatalf("replay posted %d comments, want still 1", len(g.postedBodies))
	}
}

// TestHandleLine_Done_ProposalPostFailureLoud pins AC 4: a failed post does
// not fail the done transition, but it is surfaced on the task's Pipeline
// topic instead of disappearing.
func TestHandleLine_Done_ProposalPostFailureLoud(t *testing.T) {
	pool := testPool(t)
	g := &proposalGh{postErr: context.DeadlineExceeded}
	h := NewHandler(pool, g)
	seedTicketTask(t, pool, "mtask-proposal-fail", "@merger-mtask-proposal-fail-r1")
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ('merger-mtask-proposal-fail-r1', 'sess', 'win', 'working', 'merger', 'pi')`); err != nil {
		t.Fatalf("seed merger: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		UPDATE tasks SET pr_url='https://github.com/o/r/pull/287' WHERE id='mtask-proposal-fail'`); err != nil {
		t.Fatalf("seed pr: %v", err)
	}

	ack := ackOf(t, h.HandleLine("merger-mtask-proposal-fail-r1",
		doneLine("mtask-proposal-fail", "proposal text", "", 1)))
	if !ack.OK || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok status=review (done landed)", ack)
	}
	var text string
	if err := pool.QueryRow(context.Background(), `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 ORDER BY id DESC LIMIT 1`, pipeline.NotifyAgentID).Scan(&text); err != nil {
		t.Fatalf("operator note: %v", err)
	}
	if !strings.Contains(text, "Merge proposal comment failed") {
		t.Fatalf("operator note = %q, want the loud post failure", text)
	}
}

// TestHandleLine_Done_ProposalPostRetriesOnReplay pins the failure/retry
// path: a failed post leaves no marker, so the same-seq replay posts the
// proposal instead of silently accepting the loss.
func TestHandleLine_Done_ProposalPostRetriesOnReplay(t *testing.T) {
	pool := testPool(t)
	g := &proposalGh{postErr: context.DeadlineExceeded}
	h := NewHandler(pool, g)
	seedTicketTask(t, pool, "mtask-proposal-retry", "@merger-mtask-proposal-retry-r1")
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ('merger-mtask-proposal-retry-r1', 'sess', 'win', 'working', 'merger', 'pi')`); err != nil {
		t.Fatalf("seed merger: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `
		UPDATE tasks SET pr_url='https://github.com/o/r/pull/288' WHERE id='mtask-proposal-retry'`); err != nil {
		t.Fatalf("seed pr: %v", err)
	}

	first := ackOf(t, h.HandleLine("merger-mtask-proposal-retry-r1",
		doneLine("mtask-proposal-retry", "proposal text", "", 1)))
	if !first.OK {
		t.Fatalf("first ack = %+v, want ok (done landed)", first)
	}
	if len(g.postedBodies) != 0 {
		t.Fatalf("posted %d comments on a failing post, want 0", len(g.postedBodies))
	}

	g.postErr = nil
	replay := ackOf(t, h.HandleLine("merger-mtask-proposal-retry-r1",
		doneLine("mtask-proposal-retry", "proposal text", "", 1)))
	if !replay.OK {
		t.Fatalf("replay ack = %+v, want ok", replay)
	}
	if len(g.postedBodies) != 1 {
		t.Fatalf("replay posted %d comments, want 1 (post healed)", len(g.postedBodies))
	}
}
