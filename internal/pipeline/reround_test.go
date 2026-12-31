package pipeline

// Tests for the comment-driven re-round (MAQ-30): a plain (non-verb) PR
// comment from an allowed login re-opens a round on the task behind the PR.
// Run at the same seams as the comment-command tests (fake CommentSource,
// fake spawner, real disposable Postgres; GitHub faked at GhRunner).

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/proofcontract"
)

// seedReroundTask inserts a pipeline task with a PR (pull/77) for the
// trigger tests. Empty worktree seeds no worktree (the guard's no-op case).
func seedReroundTask(t *testing.T, pool *pgxpool.Pool, taskID, status, worktree string, rounds int) {
	t.Helper()
	seedReroundTaskPR(t, pool, taskID, status, worktree, rounds, 77)
}

// seedReroundTaskPR is seedReroundTask with an explicit PR number — the
// id-less task resolution is LIMIT-1-arbitrary over pr_url, so tests that
// seed several flip-exercising tasks in one container must use distinct PRs.
func seedReroundTaskPR(t *testing.T, pool *pgxpool.Pool, taskID, status, worktree string, rounds, pr int) {
	t.Helper()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path, pr_url, pr_state, metadata, review_rounds)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, 'open',
		        '{"ticket_issue_id":"iss-77"}'::jsonb, $6)
	`, taskID, "task "+taskID, status, worktree, fmt.Sprintf("https://github.com/o/r/pull/%d", pr), rounds)
}

func reroundDeps(t *testing.T, pool *pgxpool.Pool, gh *fakeGh, sp *fakeSpawner, logins ...string) CommentDeps {
	t.Helper()
	d := commentDepsForTest(pool, &fakeComments{}, logins...)
	d.Gh = gh
	d.Spawn = sp
	return d
}

func TestCommentRound_FixerOnParkedTask(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	seedReroundTask(t, pool, taskID, "pending_approval", "/tmp/wt-rr", 2)
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")

	c := PRComment{ID: 901, Author: "alice", Body: "please also add X", CreatedAt: time.Now()}
	disp, err := DispatchCommentCommand(ctx, d, nil, 77, c)
	if err != nil || disp != DispOK {
		t.Fatalf("disp=%q err=%v, want ok", disp, err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(sp.spawns))
	}
	s := sp.spawns[0]
	if s.Role != fixerRole || s.TaskID != taskID || s.WorktreePath != "/tmp/wt-rr" || s.SoulTemplateID != FixerSoulTemplate {
		t.Errorf("spawn = %+v, want fixer round on the task worktree", s)
	}
	// The park is lifted: changes_requested is the state every fixer leg
	// (watchdog arm, prompt heal, candidates) keys on.
	if got := taskCol(t, pool, taskID, "status"); got != "changes_requested" {
		t.Errorf("status = %q, want changes_requested", got)
	}
	// The round never moves: a comment does not reset the cap (AC 4).
	if got := taskCol(t, pool, taskID, "review_rounds"); got != "2" {
		t.Errorf("review_rounds = %q, want untouched 2", got)
	}
	// Episode claimed (fix row) + prompt enqueued under the standard fix id.
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'fix' AND content = 'round 2'`, taskID); n != 1 {
		t.Errorf("fix rows = %d, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM agent_inbox
		WHERE agent_id = $1 AND external_msg_id = $2`, s.AgentID, fmt.Sprintf("fix:%s:2", taskID)); n != 1 {
		t.Errorf("prompt rows = %d, want 1", n)
	}
	var prompt string
	if err := pool.QueryRow(ctx, `SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id = $1 AND external_msg_id = $2`, s.AgentID, fmt.Sprintf("fix:%s:2", taskID)).Scan(&prompt); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "please also add X") || !strings.Contains(prompt, "@alice") {
		t.Errorf("prompt does not carry the comment as the work order:\n%s", prompt)
	}
	// MAQ-494: a comment-triggered fixer is still a builder round, so its
	// prompt must carry the named PROOF contract and the completion verb must
	// ask for the PROOF line. Without this the fixer closes the round with a
	// prose summary and the merge-boundary proof gate rejects the branch.
	if !strings.Contains(prompt, proofcontract.ContractText) {
		t.Errorf("prompt missing the named PROOF contract:\n%s", prompt)
	}
	if !strings.Contains(prompt, "carrying the PROOF line") {
		t.Errorf("prompt completion verb does not ask for the PROOF line:\n%s", prompt)
	}
	// The one-liner fired exactly once (deduped by the fix row).
	if n := count(t, pool, `SELECT count(*) FROM agent_outbox
		WHERE agent_id = 'pipeline' AND content->>'text' LIKE '🔧%working @alice%'`); n != 1 {
		t.Errorf("re-round one-liners = %d, want 1", n)
	}

	// Re-delivery of the same comment (poll overlap, restart catch-up):
	// exactly-once, no second spawn (AC 1).
	if disp, err := DispatchCommentCommand(ctx, d, nil, 77, c); err != nil || disp != "duplicate" {
		t.Fatalf("re-delivery: disp=%q err=%v, want duplicate", disp, err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns after re-delivery = %d, want 1", len(sp.spawns))
	}
}

func TestCommentRound_FixerPromptCarriesFindings(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	seedReroundTask(t, pool, taskID, "changes_requested", "/tmp/wt-rr2", 2)
	// A request_changes verdict + the reviewer's findings outbox row: the
	// prompt must carry them as context alongside the comment.
	execOK(t, pool, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status,
		                    runner_type, cwd, window_name, started_at, last_seen, stop_requested)
		VALUES ('reviewer-vx', 'sess', 'v', 'reviewer', $1, 'dead', 'pi', '/tmp/wt', 'v', NOW(), NOW(), FALSE)
	`, taskID)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'reviewer-vx', 'verdict', 'VERDICT: request_changes')
	`, taskID)
	execOK(t, pool, `
		INSERT INTO agent_outbox (agent_id, content, created_at)
		VALUES ('reviewer-vx', '{"type":"text","text":"1) tests missing for the edge case\nVERDICT: request_changes"}'::jsonb, NOW())
	`)

	gh := &fakeGh{}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	d := reroundDeps(t, pool, gh, sp, "alice")

	c := PRComment{ID: 902, Author: "alice", Body: "the fix broke the edge case, look again", CreatedAt: time.Now()}
	if disp, err := DispatchCommentCommand(ctx, d, nil, 77, c); err != nil || disp != DispOK {
		t.Fatalf("disp=%q err=%v, want ok", disp, err)
	}
	var prompt string
	if err := pool.QueryRow(ctx, `SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id = $1 AND external_msg_id = $2`, sp.spawns[0].AgentID,
		fmt.Sprintf("fix:%s:2", taskID)).Scan(&prompt); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "the fix broke the edge case") {
		t.Errorf("prompt missing the comment:\n%s", prompt)
	}
	if !strings.Contains(prompt, "tests missing for the edge case") {
		t.Errorf("prompt missing the reviewer findings:\n%s", prompt)
	}
	// The PR narrates the pickup with the comment as the reason (AC 1).
	if len(gh.postedBodies) != 1 {
		t.Fatalf("posted = %v, want one pickup comment", gh.postedBodies)
	}
	if !strings.Contains(gh.postedBodies[0], "fixer round 2 picked this up - the fix broke the edge case") {
		t.Errorf("pickup body = %q", gh.postedBodies[0])
	}

	// The standard fixer pass must not spawn a second fixer for the episode
	// (the fix row it keys on is already there — exactly one round per
	// comment, and the pass and the trigger share the episode dedup).
	if err := fixerPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("fixerPass: %v", err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns after fixerPass = %d, want 1", len(sp.spawns))
	}
}

func TestCommentRound_ReopenReview(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	seedReroundTask(t, pool, taskID, "ready_to_merge", "/tmp/wt-rr3", 1)
	execOK(t, pool, `
		INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch)
		VALUES ($1, 'merger', 't-rr3/feature', '/tmp/wt-rr3', 'main')
	`, taskID)

	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")

	c := PRComment{ID: 903, Author: "alice", Body: "wait — this misses the case from the ticket", CreatedAt: time.Now()}
	if disp, err := DispatchCommentCommand(ctx, d, nil, 77, c); err != nil || disp != DispOK {
		t.Fatalf("disp=%q err=%v, want ok", disp, err)
	}
	if got := taskCol(t, pool, taskID, "status"); got != "review" {
		t.Fatalf("status = %q, want review", got)
	}
	// The pending merge entry failed: the drain can neither merge over the
	// objection nor churn claim-and-release behind the fresh round.
	var entryStatus, entryErr string
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(error_msg,'') FROM merge_queue
		WHERE task_id = $1`, taskID).Scan(&entryStatus, &entryErr); err != nil {
		t.Fatal(err)
	}
	if entryStatus != "failed" || !strings.Contains(entryErr, "re-opened review") {
		t.Errorf("entry = %s/%q, want failed + re-opened-review note", entryStatus, entryErr)
	}

	// The dispatch loop takes it from here: a fresh reviewer round spawns
	// and bumps the round (the 🔁 marker + comment fold-in are that pass's
	// own machinery — MAQ-25/MAQ-16).
	if err := dispatchPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if len(sp.spawns) != 1 || sp.spawns[0].Role != reviewerRole {
		t.Fatalf("spawns = %+v, want one reviewer", sp.spawns)
	}
	if got := taskCol(t, pool, taskID, "review_rounds"); got != "2" {
		t.Fatalf("review_rounds = %q, want 2", got)
	}
}

func TestCommentRound_ReopenReviewGuards(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	sp := &fakeSpawner{t: t, pool: pool}
	gh := &fakeGh{}

	t.Run("no worktree is a clean no-op (guard never bypassed)", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTask(t, pool, taskID, "ready_to_merge", "", 1)
		d := reroundDeps(t, pool, gh, sp, "alice")
		disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 911, Author: "alice", Body: "objection"})
		if err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
			t.Fatalf("status = %q, want untouched", got)
		}
	})

	t.Run("merging entry wins — flip skipped", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTask(t, pool, taskID, "ready_to_merge", "/tmp/wt-rr4", 1)
		execOK(t, pool, `
			INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch, status, started_at)
			VALUES ($1, 'merger', 't-rr4/feature', '/tmp/wt-rr4', 'main', 'merging', NOW())
		`, taskID)
		d := reroundDeps(t, pool, gh, sp, "alice")
		disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 912, Author: "alice", Body: "too late, merge is running"})
		if err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
			t.Fatalf("status = %q, want untouched", got)
		}
		if got := count(t, pool, `SELECT count(*) FROM merge_queue WHERE task_id = $1 AND status = 'merging'`, taskID); got != 1 {
			t.Fatalf("merging entries = %d, want untouched 1", got)
		}
	})
}

func TestCommentRound_NoOps(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	sp := &fakeSpawner{t: t, pool: pool}

	t.Run("review round in flight", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTask(t, pool, taskID, "review", "/tmp/wt-rr5", 1)
		seedReviewer(t, pool, "reviewer-live-"+taskID, taskID)
		d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")
		disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 921, Author: "alice", Body: "a note mid-review"})
		if err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "review" {
			t.Fatalf("status = %q, want untouched", got)
		}
		if len(sp.spawns) != 0 {
			t.Fatalf("spawns = %d, want 0", len(sp.spawns))
		}
	})

	t.Run("done task", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTask(t, pool, taskID, "done", "", 1)
		d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")
		if disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 922, Author: "alice", Body: "thanks"}); err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
	})

	t.Run("non-pipeline task", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status, worktree_path, pr_url)
			VALUES ($1, 'plain task', 'ready_to_merge', '/tmp/wt', 'https://github.com/o/r/pull/77')
		`, taskID)
		d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")
		if disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 923, Author: "alice", Body: "objection"}); err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
			t.Fatalf("status = %q, want untouched", got)
		}
	})

	t.Run("bot author never triggers (AC 3)", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTask(t, pool, taskID, "pending_approval", "/tmp/wt-rr6", 2)
		d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")
		disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 924, Author: "renovate[bot]", IsBot: true, Body: "chore: bump deps"})
		if err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		var row string
		if err := pool.QueryRow(ctx,
			`SELECT disposition FROM gh_comment_commands WHERE comment_id = 924`).Scan(&row); err != nil || row != DispNoOp {
			t.Fatalf("claim row=%q err=%v, want claimed no_op", row, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
			t.Fatalf("status = %q, want untouched", got)
		}
		if len(sp.spawns) != 0 {
			t.Fatalf("spawns = %d, want 0", len(sp.spawns))
		}
	})

	t.Run("non-allowed login never triggers (AC 3)", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTask(t, pool, taskID, "pending_approval", "/tmp/wt-rr7", 2)
		d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")
		disp, err := DispatchCommentCommand(ctx, d, nil, 77,
			PRComment{ID: 925, Author: "mallory", Body: "please also add X"})
		if err != nil || disp != DispUnauthorized {
			t.Fatalf("disp=%q err=%v, want unauthorized", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
			t.Fatalf("status = %q, want untouched", got)
		}
		if len(sp.spawns) != 0 {
			t.Fatalf("spawns = %d, want 0", len(sp.spawns))
		}
	})
}

func TestCommentRound_VerbCommentNeverTriggers(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// A parked task with a worktree — a prose comment would spawn a fixer;
	// the verb comment must only run the verb (never BOTH, task AC).
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	seedReroundTask(t, pool, taskID, "pending_approval", "/tmp/wt-rr8", 2)
	sp := &fakeSpawner{t: t, pool: pool}
	d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")

	RegisterCommentVerb("probe", func(context.Context, CommentContext) error { return nil })
	t.Cleanup(func() { unregisterCommentVerb("probe") })

	if disp, err := DispatchCommentCommand(ctx, d, nil, 77,
		PRComment{ID: 931, Author: "alice", Body: "maquinista probe"}); err != nil || disp != DispOK {
		t.Fatalf("disp=%q err=%v, want verb ok", disp, err)
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0 (a verb comment never also triggers a round)", len(sp.spawns))
	}
	var verb string
	if err := pool.QueryRow(ctx,
		`SELECT verb FROM gh_comment_commands WHERE comment_id = 931`).Scan(&verb); err != nil || verb != "probe" {
		t.Fatalf("claim verb=%q err=%v, want probe", verb, err)
	}
}

func TestCommentRound_CapIntact(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// A cap-parked task (rounds=3=max): the comment spawns ONE more fixer
	// episode; the follow-up request_changes verdict still parks at the cap.
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	seedReroundTask(t, pool, taskID, "pending_approval", "/tmp/wt-rr9", 3)
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	d := reroundDeps(t, pool, &fakeGh{}, sp, "alice")

	if disp, err := DispatchCommentCommand(ctx, d, nil, 77,
		PRComment{ID: 941, Author: "alice", Body: "one more try"}); err != nil || disp != DispOK {
		t.Fatalf("disp=%q err=%v, want ok", disp, err)
	}
	if got := taskCol(t, pool, taskID, "review_rounds"); got != "3" {
		t.Fatalf("review_rounds = %q after trigger, want untouched 3", got)
	}

	// Close the episode the way the loop does: fixer retires, task re-enters
	// review, a fresh reviewer round spawns and its request_changes parks —
	// the cap machinery is untouched by the trigger.
	execOK(t, pool, `UPDATE agents SET status='dead' WHERE role = 'fixer' AND task_id = $1`, taskID)
	execOK(t, pool, `UPDATE tasks SET status='review' WHERE id = $1`, taskID)
	if err := dispatchPass(ctx, pool, nil, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if got := taskCol(t, pool, taskID, "review_rounds"); got != "4" {
		t.Fatalf("review_rounds = %q, want 4", got)
	}
	reviewerID := sp.spawns[len(sp.spawns)-1].AgentID
	landed, applied, err := applyVerdict(ctx, pool, reviewerID, taskID, VerdictRequestChanges, "changes_requested", 3)
	if err != nil || !applied {
		t.Fatalf("applyVerdict: landed=%q applied=%v err=%v", landed, applied, err)
	}
	if landed != "pending_approval" {
		t.Fatalf("landed = %q, want pending_approval (cap still enforced)", landed)
	}
}

func TestCommentPickupReason(t *testing.T) {
	if got := commentPickupReason("please also add X\n\n(second line)"); got != "please also add X" {
		t.Errorf("commentPickupReason simple = %q", got)
	}
	long := strings.Repeat("x", 200)
	got := commentPickupReason(long)
	if !strings.HasSuffix(got, " …") || len([]rune(strings.TrimSuffix(got, " …"))) != maxPickupReasonChars {
		t.Errorf("commentPickupReason long = %d runes, want capped %d + ellipsis", len([]rune(got)), maxPickupReasonChars)
	}
	if got := commentPickupReason("   \n  "); got != commentTriggerFallbackReason {
		t.Errorf("commentPickupReason blank = %q, want fallback", got)
	}
}

// TestCommentRound_MachineOutputNeverTriggers (MAQ-319): the daemon's gh
// token is a human identity, so the pipeline's own PR comments arrive as an
// allowed human login — IsBot can never recognize them. Bodies carrying
// pipeline needles are machine output whatever account posted them, and
// must claim as a no-op without touching task state: a verdict comment must
// not re-open a ready_to_merge task (nor kill the pending merge entry — the
// exact way merge entries 260/261 died on PR #107), and pickup/merge-up
// bodies must not mint a fixer on a parked task.
func TestCommentRound_MachineOutputNeverTriggers(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	sp := &fakeSpawner{t: t, pool: pool}

	daemon := "otaviocarvalho" // the daemon's gh token identity — an allowed human login
	parkCard := "🆘 [MAQ-304] P5 cutover: guest-capable legs + prod flip\n\n" +
		"The reviewer hung repeatedly (round 1, respawn cap 3) — the machine gave up and is waiting for you.\n\n" +
		"This task is parked pending human review. Ways to approve:\n" +
		"- comment `approve` on the PR, or\n" +
		"- `./maquinista approve 73b9c2b5 --by otaviocarvalho` (repo checkout, `.env` sourced), or\n" +
		"- the Approve button on the Telegram card in the Approvals topic."
	bodies := []string{
		"[review round 4] VERDICT: approve\n\n(no findings)",                               // MAQ-16 verdict comment
		"🚀 [MAQ-300] merge gate running",                                                   // merge-leg pickup
		"🔁 [MAQ-300] review round 4 started",                                               // reviewer pickup
		"🔧 [MAQ-300] fixer round 2 picked this up - 1) flaky",                              // fixer pickup
		"🤖 Auto merge-up failed (attempt 1/2): `br` cannot be merged into `main` cleanly.", // merge-up failure
		parkCard, // MAQ-34 park fan-out card — the daemon's own escalation (live-found reround loop)
	}
	for i, body := range bodies {
		t.Run(fmt.Sprintf("needle %d reopens nothing", i), func(t *testing.T) {
			taskID := fmt.Sprintf("t-%d", nextTaskNum())
			// Distinct PR per subtest: the flip-exercising control below
			// must resolve ITS OWN task (id-less resolution is arbitrary
			// over pr_url).
			seedReroundTaskPR(t, pool, taskID, "ready_to_merge", "/tmp/wt-rr8", 4, 770+i)
			execOK(t, pool, `
				INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch)
				VALUES ($1, 'merger', 't-rr8/feature', '/tmp/wt-rr8', 'main')
			`, taskID)
			d := reroundDeps(t, pool, &fakeGh{}, sp, daemon)
			disp, err := DispatchCommentCommand(ctx, d, nil, 770+i,
				PRComment{ID: int64(930 + i), Author: daemon, Body: body})
			if err != nil || disp != DispNoOp {
				t.Fatalf("disp=%q err=%v, want no-op", disp, err)
			}
			if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
				t.Fatalf("status = %q, want untouched ready_to_merge", got)
			}
			// The regression: the pending entry must survive (in prod the
			// reround flip failed it ~40s after enqueue).
			if n := count(t, pool, `SELECT count(*) FROM merge_queue
				WHERE task_id = $1 AND status = 'pending'`, taskID); n != 1 {
				t.Fatalf("pending merge entries = %d, want the entry alive", n)
			}
			if len(sp.spawns) != 0 {
				t.Fatalf("spawns = %d, want 0", len(sp.spawns))
			}
			var row string
			if err := pool.QueryRow(ctx,
				`SELECT disposition FROM gh_comment_commands WHERE comment_id = $1`, 930+i).Scan(&row); err != nil || row != DispNoOp {
				t.Fatalf("claim row=%q err=%v, want claimed no_op", row, err)
			}
		})
	}

	t.Run("parked arm stays parked", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTaskPR(t, pool, taskID, "pending_approval", "/tmp/wt-rr9", 2, 776)
		d := reroundDeps(t, pool, &fakeGh{}, sp, daemon)
		disp, err := DispatchCommentCommand(ctx, d, nil, 776,
			PRComment{ID: 940, Author: daemon, Body: bodies[4]})
		if err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
			t.Fatalf("status = %q, want untouched pending_approval", got)
		}
		if len(sp.spawns) != 0 {
			t.Fatalf("spawns = %d, want 0", len(sp.spawns))
		}
	})

	// Live regression (MAQ-304 review round 1, 10/12): the reviewer starved
	// into the respawn cap, the park fan-out posted the 🆘 card under the
	// daemon's human-voiced PAT identity, and the card re-opened the very
	// round it reported — a fixer spawned with the escalation card as its
	// work order, the re-opened review starved again, re-parked, a fresh
	// card: the loop. The parkCardNeedle makes the card machine output to
	// every guard, on the exact surface it bit (a parked task).
	t.Run("park card never re-opens its own round", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTaskPR(t, pool, taskID, "pending_approval", "/tmp/wt-rrC", 1, 778)
		d := reroundDeps(t, pool, &fakeGh{}, sp, daemon)
		disp, err := DispatchCommentCommand(ctx, d, nil, 778,
			PRComment{ID: 942, Author: daemon, Body: bodies[5]})
		if err != nil || disp != DispNoOp {
			t.Fatalf("disp=%q err=%v, want no-op", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "pending_approval" {
			t.Fatalf("status = %q, want untouched pending_approval (no fixer armed)", got)
		}
		if len(sp.spawns) != 0 {
			t.Fatalf("spawns = %d, want 0 — the escalation card is not a work order", len(sp.spawns))
		}
		var row string
		if err := pool.QueryRow(ctx,
			`SELECT disposition FROM gh_comment_commands WHERE comment_id = 942`).Scan(&row); err != nil || row != DispNoOp {
			t.Fatalf("claim row=%q err=%v, want claimed no_op", row, err)
		}
	})

	// Control: the SAME daemon login, a needle-free body — a genuine human
	// objection re-opens review and fails the pending entry exactly as
	// MAQ-30 intends. The needle-skip removes the race, not the feature.
	t.Run("human-voiced comment from the same login still triggers", func(t *testing.T) {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		seedReroundTaskPR(t, pool, taskID, "ready_to_merge", "/tmp/wt-rrA", 4, 777)
		execOK(t, pool, `
			INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch)
			VALUES ($1, 'merger', 't-rrA/feature', '/tmp/wt-rrA', 'main')
		`, taskID)
		d := reroundDeps(t, pool, &fakeGh{}, sp, daemon)
		disp, err := DispatchCommentCommand(ctx, d, nil, 777,
			PRComment{ID: 941, Author: daemon, Body: "hold on — this misses the ticket case"})
		if err != nil || disp != DispOK {
			t.Fatalf("disp=%q err=%v, want ok", disp, err)
		}
		if got := taskCol(t, pool, taskID, "status"); got != "review" {
			t.Fatalf("status = %q, want review", got)
		}
		if n := count(t, pool, `SELECT count(*) FROM merge_queue
			WHERE task_id = $1 AND status = 'failed'`, taskID); n != 1 {
			t.Fatalf("failed merge entries = %d, want 1", n)
		}
	})
}

// TestCommentRound_BotAuthorGuardNeedsNoNeedle (MAQ-323 AC 2): the pipeline
// posts every machine comment through the bot identity, so the author TYPE
// alone must suppress the reround trigger — even with zero needle match in
// the body. This is the case needles cannot cover: a future comment family
// the daemon posts that carries no known marker. Mirrors the regression the
// needle test guards (verdict re-opening review, killing the pending entry)
// but keyed on the author, not the body.
func TestCommentRound_BotAuthorGuardNeedsNoNeedle(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	sp := &fakeSpawner{t: t, pool: pool}

	bot := "maquinista-pipeline" // PIPELINE_GH_BOT_LOGIN — the posting identity
	noNeedleBodies := []string{
		"Automated verification: all gates green on head abc123.", // a future machine family — no known marker
		"Merged (squash) as abc123.",                              // a merge completion note
	}
	for i, body := range noNeedleBodies {
		t.Run(fmt.Sprintf("bot author %d reopens nothing", i), func(t *testing.T) {
			taskID := fmt.Sprintf("t-%d", nextTaskNum())
			seedReroundTaskPR(t, pool, taskID, "ready_to_merge", "/tmp/wt-rrB", 4, 780+i)
			execOK(t, pool, `
				INSERT INTO merge_queue (task_id, agent_id, branch, worktree_dir, base_branch)
				VALUES ($1, 'merger', 't-rrB/feature', '/tmp/wt-rrB', 'main')
			`, taskID)
			d := reroundDeps(t, pool, &fakeGh{}, sp, bot)
			disp, err := DispatchCommentCommand(ctx, d, nil, 780+i,
				PRComment{ID: int64(950 + i), Author: bot, IsBot: true, Body: body})
			if err != nil || disp != DispNoOp {
				t.Fatalf("disp=%q err=%v, want no-op on author alone", disp, err)
			}
			if got := taskCol(t, pool, taskID, "status"); got != "ready_to_merge" {
				t.Fatalf("status = %q, want untouched ready_to_merge", got)
			}
			if n := count(t, pool, `SELECT count(*) FROM merge_queue
				WHERE task_id = $1 AND status = 'pending'`, taskID); n != 1 {
				t.Fatalf("pending merge entries = %d, want the entry alive", n)
			}
			if len(sp.spawns) != 0 {
				t.Fatalf("spawns = %d, want 0", len(sp.spawns))
			}
		})
	}
}
