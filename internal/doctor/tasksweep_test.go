package doctor

// Tests for the MAQ-321 state-vs-artifact sweep (acceptance criteria):
//
//	ready_to_merge + pr_url NULL past threshold → exactly one deduped card
//	healing the state → the card resolves on the next sweep
//	transient states under threshold → nothing
//
// plus the class exclusions (MarkReview's designed PR-less park, live
// agent means someone is producing), the gone arm, the board file/close
// path, and the backend-independence of the task sweep (it must run even
// under the firecracker gate that disables the session sweep). Same law as
// the session-sweep tests: Postgres is the system of record, tests run
// against a real one (dbtest container + full migration chain, so
// tasks.status_since and the trigger from migration 051 exist).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// seedTask upserts a task in the given shape and then backdates
// status_since in a SECOND statement — the migration-051 trigger bumps
// status_since to NOW() whenever the upsert changes status, and the
// backdate statement must not touch the status column or it would not
// fire... wait, inverted: it must not fire the trigger, which it doesn't
// (UPDATE OF status), so the explicit backdate survives.
func seedTask(t *testing.T, p *pgxpool.Pool, id, title, status string, prURL *string, metadata map[string]any, since time.Time) {
	t.Helper()
	var md []byte
	if metadata != nil {
		md, _ = json.Marshal(metadata)
	}
	if _, err := p.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, pr_url, metadata)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET
			title = EXCLUDED.title,
			status = EXCLUDED.status,
			pr_url = EXCLUDED.pr_url,
			metadata = EXCLUDED.metadata
	`, id, title, status, prURL, md); err != nil {
		t.Fatalf("seed task %s: %v", id, err)
	}
	// Backdate in its own statement: no status column in the SET list, so
	// the trigger stays out of the way.
	if _, err := p.Exec(context.Background(),
		`UPDATE tasks SET status_since = $2 WHERE id = $1`, id, since); err != nil {
		t.Fatalf("backdate task %s: %v", id, err)
	}
}

// seedTaskAgent inserts one agents row bound to a task — the live-agent
// evidence the stalled arm is judged against.
func seedTaskAgent(t *testing.T, p *pgxpool.Pool, id, taskID, status string) {
	t.Helper()
	if _, err := p.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, task_id, role, status, runner_type, started_at, last_seen, stop_requested)
		VALUES ($1, 'maquinista', '@99', $2, 'reviewer', $3, 'claude', NOW() - interval '10 minutes', NOW(), FALSE)
		ON CONFLICT (id) DO UPDATE SET task_id = EXCLUDED.task_id, status = EXCLUDED.status
	`, id, taskID, status); err != nil {
		t.Fatalf("seed task agent %s: %v", id, err)
	}
}

// taskCards returns the task-kind cards with their dedup/status shape.
func taskCards(t *testing.T, p *pgxpool.Pool) []map[string]any {
	t.Helper()
	rows, err := p.Query(context.Background(), `
		SELECT kind, dedup_key, task_id, status, resolved_by
		FROM operator_cards WHERE kind = ANY($1) ORDER BY id`, taskCardKinds)
	if err != nil {
		t.Fatalf("query task cards: %v", err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var kind, dedup, taskID, status string
		var resolvedBy *string
		if err := rows.Scan(&kind, &dedup, &taskID, &status, &resolvedBy); err != nil {
			t.Fatalf("scan task card: %v", err)
		}
		rb := ""
		if resolvedBy != nil {
			rb = *resolvedBy
		}
		out = append(out, map[string]any{
			"kind": kind, "dedup": dedup, "task_id": taskID,
			"status": status, "resolved_by": rb,
		})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// countOpenKind counts OPEN cards of one kind.
func countOpenKind(t *testing.T, p *pgxpool.Pool, kind string) int {
	t.Helper()
	var n int
	if err := p.QueryRow(context.Background(),
		`SELECT count(*) FROM operator_cards WHERE kind = $1 AND status = 'open'`, kind).Scan(&n); err != nil {
		t.Fatalf("count open %s: %v", kind, err)
	}
	return n
}

func pipelineMD() map[string]any {
	return map[string]any{"ticket_issue_id": "11111111-1111-4111-8111-111111111111"}
}

// AC 1: seeded ready_to_merge + pr_url NULL past threshold → exactly one
// card; the second sweep dedups (no duplicate, no second announce).
func TestTaskSweep_NoPROpensCardAndDedups(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "11111111-1111-4111-8111-111111111111"
	seedTask(t, p, id, "[MAQ-319] land the heal", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.TaskDetected != 1 || res.TaskOpened != 1 {
		t.Fatalf("result = %+v, want task detected=1 opened=1", res)
	}
	cards := taskCards(t, p)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want 1", len(cards))
	}
	c := cards[0]
	if c["kind"] != KindReadyNoPR || c["dedup"] != id || c["task_id"] != id || c["status"] != "open" {
		t.Errorf("card = %v, want open NOPR card keyed by task id", c)
	}
	if n := notifyCount(t, p); n != 1 {
		t.Errorf("pipeline outbox rows = %d, want 1", n)
	}

	// Second sweep: same broken task, same single card.
	res2, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res2.TaskOpened != 0 {
		t.Errorf("second sweep opened %d task cards, want 0 (dedup)", res2.TaskOpened)
	}
	if n := countOpenKind(t, p, KindReadyNoPR); n != 1 {
		t.Errorf("open NOPR cards after re-sweep = %d, want 1", n)
	}
	if n := notifyCount(t, p); n != 1 {
		t.Errorf("pipeline outbox rows = %d, want 1 (announced once)", n)
	}
}

// AC 3: transient states under threshold produce nothing — fresh
// ready_to_merge and fresh review alike.
func TestTaskSweep_TransientStateCardsNothing(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	seedTask(t, p, "22222222-2222-4222-8222-222222222222", "[MAQ-1] fresh", "ready_to_merge", nil, pipelineMD(), time.Now())
	seedTask(t, p, "33333333-3333-4333-8333-333333333333", "[MAQ-2] fresher", "review", nil, pipelineMD(), time.Now())

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.TaskDetected != 0 || res.TaskOpened != 0 {
		t.Fatalf("result = %+v, want nothing detected", res)
	}
	if n := countOpenKind(t, p, KindReadyNoPR) + countOpenKind(t, p, KindStalledNoArtifact); n != 0 {
		t.Errorf("open task cards = %d, want 0", n)
	}
	if n := notifyCount(t, p); n != 0 {
		t.Errorf("pipeline outbox rows = %d, want 0", n)
	}
}

// AC 2: healing the state (pr_url lands) resolves the card on the next
// sweep, closes the board copy, and a re-break opens a fresh card.
func TestTaskSweep_HealResolvesCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "44444444-4444-4444-8444-444444444444"
	seedTask(t, p, id, "[MAQ-4] stuck ready", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))
	filer := &fakeFiler{}

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if len(filer.files) != 1 {
		t.Fatalf("board filings = %d, want 1", len(filer.files))
	}
	if !strings.Contains(filer.files[0], "no PR URL") || !strings.Contains(filer.files[0], "MAQ-4") {
		t.Errorf("board title missing headline/task title: %q", filer.files[0])
	}
	if !strings.Contains(filer.files[0], "RunMergeEnqueuePass") || !strings.Contains(filer.files[0], id) {
		t.Errorf("board body missing skip site/task id: %q", filer.files[0])
	}

	// Heal: the PR lands (set-pr shape — pr_url set, status unchanged).
	pr := "https://github.com/owner/repo/pull/1"
	if _, err := p.Exec(ctx, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, id, pr); err != nil {
		t.Fatalf("heal: %v", err)
	}
	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.TaskHealed != 1 {
		t.Fatalf("task healed = %d, want 1", res.TaskHealed)
	}
	cards := taskCards(t, p)
	if cards[0]["status"] != "resolved" || cards[0]["resolved_by"] != resolvedHealed {
		t.Errorf("card = %+v, want resolved/%s", cards[0], resolvedHealed)
	}
	if len(filer.closed) != 1 || filer.closed[0] != "iss-1" {
		t.Errorf("board closures = %v, want [iss-1]", filer.closed)
	}

	// Re-break: pr_url lost again → fresh card (resolve-then-open, never
	// stuck). The status never changed, so the trigger did not bump the
	// clock — backdate explicitly through the seed helper.
	seedTask(t, p, id, "[MAQ-4] stuck ready", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer})
	if err != nil {
		t.Fatalf("SweepOnce #3: %v", err)
	}
	if res.TaskOpened != 1 || countOpenKind(t, p, KindReadyNoPR) != 1 {
		t.Fatalf("re-break must open a fresh card: %+v", res)
	}
}

// The state moving on also heals: a ready_to_merge task that leaves the
// state (human closed it out) resolves its card without a PR ever landing.
func TestTaskSweep_StateMoveResolvesCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "55555555-5555-4555-8555-555555555555"
	seedTask(t, p, id, "[MAQ-5] abandoned", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if _, err := p.Exec(ctx, `UPDATE tasks SET status = 'failed' WHERE id = $1`, id); err != nil {
		t.Fatalf("move: %v", err)
	}
	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.TaskHealed != 1 {
		t.Fatalf("task healed = %d, want 1", res.TaskHealed)
	}
	cards := taskCards(t, p)
	if cards[0]["status"] != "resolved" {
		t.Errorf("card = %+v, want resolved", cards[0])
	}
}

// The stalled arm: a pipeline review task with no PR and no live agent past
// grace cards; its exclusions hold — the designed MarkReview PR-less park
// (non-pipeline task) and a task with a live agent are not carded.
// pending_approval is the second covered state.
func TestTaskSweep_StalledArmAndExclusions(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	old := time.Now().Add(-45 * time.Minute)

	// Cardable: pipeline review task, no PR, no agent.
	const reviewID = "66666666-6666-4666-8666-666666666666"
	seedTask(t, p, reviewID, "[MAQ-6] review no artifact", "review", nil, pipelineMD(), old)

	// Excluded: non-pipeline review task (MarkReview's designed PR-less
	// park — no ticket mapping).
	const manualID = "manual-park-task"
	seedTask(t, p, manualID, "manually parked", "review", nil, nil, old)

	// Excluded: pipeline review task WITH a live agent (someone is on it).
	const workedID = "77777777-7777-4777-8777-777777777777"
	seedTask(t, p, workedID, "[MAQ-7] reviewer on it", "review", nil, pipelineMD(), old)
	seedTaskAgent(t, p, "reviewer-"+workedID[:8], workedID, "working")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.TaskDetected != 1 || res.TaskOpened != 1 {
		t.Fatalf("result = %+v, want exactly the stalled review card", res)
	}
	cards := taskCards(t, p)
	if len(cards) != 1 || cards[0]["kind"] != KindStalledNoArtifact || cards[0]["dedup"] != reviewID {
		t.Fatalf("cards = %+v, want one stalled card keyed %s", cards, reviewID)
	}

	// pending_approval is the second covered state.
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace, StallGrace: DefaultStallGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if countOpenKind(t, p, KindStalledNoArtifact) != 1 {
		t.Fatalf("pre-existing card must stay deduped, got %d", countOpenKind(t, p, KindStalledNoArtifact))
	}

	// Now park a SECOND task pending_approval → its own card.
	const parkedID = "88888888-8888-4888-8888-888888888888"
	seedTask(t, p, parkedID, "[MAQ-8] parked no artifact", "pending_approval", nil, pipelineMD(), old)
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #3: %v", err)
	}
	if res.TaskOpened != 1 || countOpenKind(t, p, KindStalledNoArtifact) != 2 {
		t.Fatalf("pending_approval task must card separately: %+v", res)
	}
}

// MAQ-343 AC 2: the stalled card names the stall class explicitly. A
// pending_approval chain that ended in a never-streamed retire must read
// first_token_stall on the card (body + title + announce), not a generic
// "stalled without artifact".
func TestTaskSweep_StalledCardNamesFreezeClass(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	old := time.Now().Add(-45 * time.Minute)
	const id = "34334343-3434-4343-8343-343434343434"
	seedTask(t, p, id, "[MAQ-343] never started", "pending_approval", nil, pipelineMD(), old)
	if _, err := p.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, 'impl-343', 'observation',
		        'watchdog: implementor impl-343 frozen — never streamed any output', 'first_token_stall')
	`, id); err != nil {
		t.Fatalf("seed observation: %v", err)
	}

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	var detail string
	if err := p.QueryRow(ctx, `
		SELECT detail FROM operator_cards
		WHERE kind = $1 AND dedup_key = $2 AND status = 'open'
	`, KindStalledNoArtifact, id).Scan(&detail); err != nil {
		t.Fatalf("read card: %v", err)
	}
	if !strings.Contains(detail, "first_token_stall") {
		t.Errorf("card detail does not name the stall class: %q", detail)
	}

	task := StalledTask{ID: id, Title: "[MAQ-343] never started", Status: "pending_approval", StatusSince: old, Cause: "first_token_stall"}
	for _, rendered := range []string{taskCardTitle(task), taskCardBody(task), taskAnnounce(task, classStalled)} {
		if !strings.Contains(rendered, "first_token_stall") {
			t.Errorf("rendered card text does not name first_token_stall: %q", rendered)
		}
	}
	if !strings.Contains(taskCardBody(task), "no VERDICT") {
		t.Errorf("parked card without verdict must say no VERDICT: %q", taskCardBody(task))
	}
}

// MAQ-361: the parked card diagnosis names the VERDICT that parked it, or
// explicitly states no verdict landed.
func TestTaskSweep_ParkedCardDiagnosisNamesVerdict(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	old := time.Now().Add(-45 * time.Minute)
	const id = "36136136-1361-4361-8361-361361361361"
	seedTask(t, p, id, "[MAQ-361] verdict park", "pending_approval", nil, pipelineMD(), old)
	if _, err := p.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'reviewer-361', 'verdict', 'VERDICT: request_changes (round cap 3 reached — needs human)')
	`, id); err != nil {
		t.Fatalf("seed verdict: %v", err)
	}
	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	var detail string
	if err := p.QueryRow(ctx, `
		SELECT detail FROM operator_cards WHERE kind = $1 AND dedup_key = $2 AND status = 'open'
	`, KindStalledNoArtifact, id).Scan(&detail); err != nil {
		t.Fatalf("read card: %v", err)
	}
	if !strings.Contains(detail, "VERDICT: request_changes") {
		t.Errorf("card detail does not name the parking verdict: %q", detail)
	}
}

// Stalled heal arms: pr_url lands, the state moves, OR a live agent picks
// the task up — each closes the card.
func TestTaskSweep_StalledHealArms(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	old := time.Now().Add(-45 * time.Minute)

	// pr_url lands.
	const prID = "99999999-9999-4999-8999-999999999999"
	seedTask(t, p, prID, "[MAQ-9] pr lands", "review", nil, pipelineMD(), old)
	// state moves.
	const mvID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	seedTask(t, p, mvID, "[MAQ-10] state moves", "pending_approval", nil, pipelineMD(), old)
	// live agent appears.
	const agID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	seedTask(t, p, agID, "[MAQ-11] agent returns", "review", nil, pipelineMD(), old)

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if n := countOpenKind(t, p, KindStalledNoArtifact); n != 3 {
		t.Fatalf("open stalled cards = %d, want 3", n)
	}

	pr := "https://github.com/owner/repo/pull/2"
	if _, err := p.Exec(ctx, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, prID, pr); err != nil {
		t.Fatalf("heal pr: %v", err)
	}
	if _, err := p.Exec(ctx, `UPDATE tasks SET status = 'done' WHERE id = $1`, mvID); err != nil {
		t.Fatalf("heal move: %v", err)
	}
	seedTaskAgent(t, p, "reviewer-"+agID[:8], agID, "working")

	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.TaskHealed != 3 || countOpenKind(t, p, KindStalledNoArtifact) != 0 {
		t.Fatalf("result = %+v, all three arms must heal (open=%d)", res, countOpenKind(t, p, KindStalledNoArtifact))
	}
}

// The gone arm: the task row deleted → its card resolves so it cannot
// linger as stale debt.
func TestTaskSweep_TaskGoneResolvesCard(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	seedTask(t, p, id, "[MAQ-12] doomed", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace}); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if _, err := p.Exec(ctx, `DELETE FROM tasks WHERE id = $1`, id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.TaskGone != 1 {
		t.Fatalf("task gone = %d, want 1", res.TaskGone)
	}
	cards := taskCards(t, p)
	if cards[0]["status"] != "resolved" || cards[0]["resolved_by"] != resolvedTaskGone {
		t.Errorf("card = %+v, want resolved/%s", cards[0], resolvedTaskGone)
	}
}

// Board filing failure retries next sweep (same contract as the session
// sweep): the card row stays issue-less, the retry lands.
func TestTaskSweep_FileFailureRetriesNextSweep(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	seedTask(t, p, id, "[MAQ-13] filing retry", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))
	filer := &fakeFiler{FileFails: 1, FailWith: context.DeadlineExceeded}

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce (failing filer): %v", err)
	}
	cards := taskCards(t, p)
	if len(cards) != 1 {
		t.Fatalf("cards = %d, want 1", len(cards))
	}
	var issueKey string
	if err := p.QueryRow(ctx,
		`SELECT COALESCE(issue_key,'') FROM operator_cards WHERE kind = $1`, KindReadyNoPR).Scan(&issueKey); err != nil {
		t.Fatalf("read card: %v", err)
	}
	if issueKey != "" {
		t.Fatalf("card after failed filing has issue_key %q, want empty", issueKey)
	}

	if _, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace, Filer: filer}); err != nil {
		t.Fatalf("SweepOnce (retry): %v", err)
	}
	if filer.attempts != 2 {
		t.Fatalf("board filing attempts = %d, want 2 (fail then retry)", filer.attempts)
	}
	if len(filer.files) != 1 {
		t.Fatalf("landed filings = %d, want 1", len(filer.files))
	}
}

// Backend-independence: the task sweep must run even under the firecracker
// gate that disables the SESSION sweep (tasks and their PR artifacts are
// host-side state; the tmux-only premise has no bearing here).
func TestTaskSweep_RunsUnderFirecrackerGate(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	seedTask(t, p, id, "[MAQ-14] fc backend", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-30*time.Minute))

	res, err := SweepOnce(ctx, p, Config{
		Grace:          DefaultGrace,
		SandboxBackend: "firecracker",
		// SandboxRunDir unset → orphan arm logs-disabled, session arm gated
		// off — the TASK arm must still card.
	})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.TaskOpened != 1 || countOpenKind(t, p, KindReadyNoPR) != 1 {
		t.Fatalf("task sweep must run under firecracker: %+v (open=%d)", res, countOpenKind(t, p, KindReadyNoPR))
	}
	if res.Detected != 0 || res.Opened != 0 {
		t.Fatalf("session sweep must stay gated off: %+v", res)
	}
}

// The migration-051 trigger is the sweep's clock: a real status change
// bumps status_since; a no-op write that sets status to its current value
// does not (the row is not "newly" anywhere).
func TestTaskStatusTriggerBumpsOnTransition(t *testing.T) {
	p := testPool(t)
	const id = "abababab-abab-4aba-8aba-abababababab"
	seedTask(t, p, id, "[MAQ-320] clock", "review", nil, pipelineMD(),
		time.Now().Add(-time.Hour))

	var before time.Time
	if err := p.QueryRow(context.Background(),
		`SELECT status_since FROM tasks WHERE id = $1`, id).Scan(&before); err != nil {
		t.Fatalf("read status_since: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // clock-resolution guard

	// No-op status write: clock untouched.
	if _, err := p.Exec(context.Background(),
		`UPDATE tasks SET status = 'review', title = '[MAQ-320] clock (retitled)' WHERE id = $1`, id); err != nil {
		t.Fatalf("no-op write: %v", err)
	}
	var same time.Time
	if err := p.QueryRow(context.Background(),
		`SELECT status_since FROM tasks WHERE id = $1`, id).Scan(&same); err != nil {
		t.Fatalf("read status_since #2: %v", err)
	}
	if !same.Equal(before) {
		t.Fatalf("no-op status write bumped status_since: %v -> %v", before, same)
	}

	// Real transition: clock bumps forward.
	if _, err := p.Exec(context.Background(),
		`UPDATE tasks SET status = 'pending_approval' WHERE id = $1`, id); err != nil {
		t.Fatalf("transition: %v", err)
	}
	var bumped time.Time
	if err := p.QueryRow(context.Background(),
		`SELECT status_since FROM tasks WHERE id = $1`, id).Scan(&bumped); err != nil {
		t.Fatalf("read status_since #3: %v", err)
	}
	if !bumped.After(before) {
		t.Fatalf("status transition must bump status_since: %v -> %v", before, bumped)
	}
}

// Grace knobs: the env-shaped defaults apply (Effective accessors), and a
// custom grace moves the threshold.
func TestTaskSweep_GraceKnobs(t *testing.T) {
	p := testPool(t)
	ctx := context.Background()
	const id = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	seedTask(t, p, id, "[MAQ-15] grace", "ready_to_merge", nil, pipelineMD(),
		time.Now().Add(-5*time.Minute))

	// Default (10 min): 5 min old → nothing.
	res, err := SweepOnce(ctx, p, Config{Grace: DefaultGrace})
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if res.TaskDetected != 0 {
		t.Fatalf("under-threshold task detected: %+v", res)
	}
	// Custom grace of 1 min: now cardable.
	res, err = SweepOnce(ctx, p, Config{Grace: DefaultGrace, ReadyNoPRGrace: time.Minute})
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if res.TaskOpened != 1 {
		t.Fatalf("custom grace must card: %+v", res)
	}
}
