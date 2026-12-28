package pipeline

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPostMergeProposalComment_PostsAndDedupes is the MAQ-491 contract:
// the host posts the merger's done-envelope proof on the PR once, and a
// replay of the same session (same agent marker) is a no-op.
func TestPostMergeProposalComment_PostsAndDedupes(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, pr_url)
		VALUES ('mp-1', 'proposal task', 'review', 'https://github.com/o/r/pull/7')`); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ('merger-mp-1', 'sess', 'win', 'idle', 'merger', 'pi')`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	g := &fakeGh{}
	PostMergeProposalComment(ctx, pool, g, "mp-1", "merger-mp-1", "## Merge proposal\n\nchecks green")
	if len(g.postedBodies) != 1 {
		t.Fatalf("posted %d comments, want 1", len(g.postedBodies))
	}
	if !strings.Contains(g.postedBodies[0], "Merge proposal") {
		t.Fatalf("posted body = %q, want the proof text", g.postedBodies[0])
	}
	if !strings.Contains(g.postedBodies[0], mergeProposalMarker("merger-mp-1")) {
		t.Fatalf("posted body = %q, want the session marker", g.postedBodies[0])
	}

	// A replay is stopped by the durable task_context marker.
	PostMergeProposalComment(ctx, pool, g, "mp-1", "merger-mp-1", "## Merge proposal\n\nchecks green")
	if len(g.postedBodies) != 1 {
		t.Fatalf("marker replay posted %d comments, want still 1", len(g.postedBodies))
	}

	// With the marker gone, the PR-comment scan is the second belt: the
	// session's own comment on the PR still prevents a duplicate.
	if _, err := pool.Exec(ctx, `
		DELETE FROM task_context
		WHERE task_id = 'mp-1' AND agent_id = 'merger-mp-1' AND kind = 'merge_proposal'`); err != nil {
		t.Fatalf("clear marker: %v", err)
	}
	g.comments = []PRComment{{ID: 1, Body: g.postedBodies[0]}}
	PostMergeProposalComment(ctx, pool, g, "mp-1", "merger-mp-1", "## Merge proposal\n\nchecks green")
	if len(g.postedBodies) != 1 {
		t.Fatalf("comment-scan replay posted %d comments, want still 1", len(g.postedBodies))
	}
}

// TestPostMergeProposalComment_ResolveMarkerFallback covers a replayed
// envelope whose agents row is already gone: the resolve episode marker is
// enough to recognize the merger leg.
func TestPostMergeProposalComment_ResolveMarkerFallback(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, pr_url)
		VALUES ('mp-2', 'proposal task 2', 'review', 'https://github.com/o/r/pull/8')`); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('mp-2', 'merger-mp-2', 'merge', 'resolve 42')`); err != nil {
		t.Fatalf("seed resolve marker: %v", err)
	}
	g := &fakeGh{}
	PostMergeProposalComment(ctx, pool, g, "mp-2", "merger-mp-2", "proposal")
	if len(g.postedBodies) != 1 {
		t.Fatalf("posted %d comments, want 1", len(g.postedBodies))
	}
}

// TestMergeProposalCommentBody_Caps pins AC 3: the posted comment stays
// inside the existing 1000-char per-comment cap (and therefore the 4000
// section cap).
func TestMergeProposalCommentBody_Caps(t *testing.T) {
	body := mergeProposalCommentBody("merger-long", strings.Repeat("x", 10_000))
	if got := len([]rune(body)); got > maxCommentBodyChars {
		t.Fatalf("comment body = %d runes, want <= %d", got, maxCommentBodyChars)
	}
	if got := len([]rune(body)); got > maxHumanCommentsChars {
		t.Fatalf("comment body = %d runes, want <= %d", got, maxHumanCommentsChars)
	}
}

// TestPostMergeProposalComment_NonMergerNoop keeps the transport scoped to
// merger legs: an implementor's done proof is not a merge proposal.
func TestPostMergeProposalComment_NonMergerNoop(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, pr_url)
		VALUES ('mp-3', 'plain task', 'review', 'https://github.com/o/r/pull/9')`); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ('impl-mp-3', 'sess', 'win', 'idle', 'implementor', 'pi')`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	g := &fakeGh{}
	PostMergeProposalComment(ctx, pool, g, "mp-3", "impl-mp-3", "proof")
	if len(g.postedBodies) != 0 {
		t.Fatalf("posted %d comments, want 0 for a non-merger", len(g.postedBodies))
	}
}

// TestPostMergeProposalComment_ConcurrentNoDuplicate pins the atomicity of
// the check → scan → post → mark sequence: two concurrent deliveries for the
// same task serialize on the advisory lock, so exactly one comment lands.
func TestPostMergeProposalComment_ConcurrentNoDuplicate(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, pr_url)
		VALUES ('mp-race', 'proposal race', 'review', 'https://github.com/o/r/pull/10')`); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ('merger-mp-race', 'sess', 'win', 'idle', 'merger', 'pi')`); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	g := &raceProposalGh{}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			PostMergeProposalComment(ctx, pool, g, "mp-race", "merger-mp-race", "## Merge proposal\n\nchecks green")
		}()
	}
	wg.Wait()
	if got := g.postedCount(); got != 1 {
		t.Fatalf("posted %d comments, want 1 (concurrent deliveries must not duplicate)", got)
	}
	var markers int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = 'mp-race' AND kind = $1
	`, mergeProposalKind).Scan(&markers); err != nil {
		t.Fatal(err)
	}
	if markers != 1 {
		t.Fatalf("marker rows = %d, want 1", markers)
	}
}

// raceProposalGh delays the read/post window enough that an unlocked
// implementation would let both callers see an empty comment list.
type raceProposalGh struct {
	fakeGh
	mu       sync.Mutex
	comments []PRComment
	posts    int
}

func (f *raceProposalGh) PRComments(context.Context, int, time.Time) ([]PRComment, error) {
	f.mu.Lock()
	out := append([]PRComment(nil), f.comments...)
	f.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	return out, nil
}

func (f *raceProposalGh) PRPostComment(_ context.Context, _ int, body string) error {
	f.mu.Lock()
	f.posts++
	f.comments = append(f.comments, PRComment{ID: int64(f.posts), Body: body})
	f.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	return nil
}

func (f *raceProposalGh) postedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}

// TestIsOwnPRComment_MergeProposal keeps the host-posted proposal out of
// the human-comment feed / reround trigger even when the bot token is unset.
func TestIsOwnPRComment_MergeProposal(t *testing.T) {
	if !isOwnPRComment(mergeProposalMarker("merger-mp-1") + "\n\nproposal") {
		t.Fatal("merge-proposal comment must be recognized as pipeline output")
	}
}
