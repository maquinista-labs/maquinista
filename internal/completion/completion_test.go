package completion

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
)

// The MAQ-303 gates, against a real Postgres: envelope parse (protocol
// tests), idempotency ((task, agent, seq) dedupe + refused envelopes must
// not burn the key), and the guarded transition path (db.MarkDone claim
// guard, incl. the '@'+agentID scheduler spelling; the PR record's
// never-overwrite guard; the guest_open_pr intent's no-status-flip rule).

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("RunMigrations: %v", err)
	}
	return pool
}

func seedTicketTask(t *testing.T, pool *pgxpool.Pool, taskID, claimedBy string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, claimed_by, metadata, worktree_path)
		VALUES ($1, 'task '||$1, 'claimed', NULLIF($2,''), '{"ticket_issue_id":"uuid-1"}', '')
	`, taskID, claimedBy); err != nil {
		t.Fatalf("seed task %s: %v", taskID, err)
	}
}

func seedAgent(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type)
		VALUES ($1, 'sess', $1, 'working', 'implementor', 'pi')
	`, id); err != nil {
		t.Fatalf("seed agent %s: %v", id, err)
	}
}

func taskState(t *testing.T, pool *pgxpool.Pool, taskID string) (status, claimedBy, prURL string) {
	t.Helper()
	var cb, pr *string
	if err := pool.QueryRow(context.Background(), `
		SELECT status, claimed_by, pr_url FROM tasks WHERE id = $1`, taskID).
		Scan(&status, &cb, &pr); err != nil {
		t.Fatalf("task %s: %v", taskID, err)
	}
	if cb != nil {
		claimedBy = *cb
	}
	if pr != nil {
		prURL = *pr
	}
	return status, claimedBy, prURL
}

func contextRows(t *testing.T, pool *pgxpool.Pool, taskID, kind string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM task_context WHERE task_id=$1 AND kind=$2`, taskID, kind).Scan(&n); err != nil {
		t.Fatalf("context rows: %v", err)
	}
	return n
}

func ackOf(t *testing.T, ack []byte) protocol.DoneAck {
	t.Helper()
	var a protocol.DoneAck
	if err := json.Unmarshal(ack, &a); err != nil {
		t.Fatalf("ack parse (%q): %v", ack, err)
	}
	return a
}

func doneLine(task, proof, pr string, seq int64) []byte {
	return []byte(fmt.Sprintf(`{"type":"done","task":%q,"proof":%q,"pr":%q,"seq":%d}`, task, proof, pr, seq))
}

func prCreateLine(task, title, body string, seq int64) []byte {
	return []byte(fmt.Sprintf(`{"type":"pr_create","task":%q,"title":%q,"body":%q,"seq":%d}`, task, title, body, seq))
}

// TestHandleLine_Done_PipelineTaskReachesReview — the headline gate: the
// guarded transition fires for the scheduler's '@'+agentID claim spelling,
// the task re-enters 'review', the claim is released, the proof lands as
// the result context row, and the ack carries the post-transition status.
func TestHandleLine_Done_PipelineTaskReachesReview(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-1", "@implementor-mtask-1-r1")
	seedAgent(t, pool, "implementor-mtask-1-r1")

	ack := ackOf(t, h.HandleLine("implementor-mtask-1-r1", doneLine("mtask-1", "proof: go test green", "", 1)))
	if !ack.OK || ack.Duplicate || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok status=review", ack)
	}
	status, claimedBy, _ := taskState(t, pool, "mtask-1")
	if status != "review" || claimedBy != "" {
		t.Fatalf("task = (%s, claimed_by=%q), want (review, released)", status, claimedBy)
	}
	if contextRows(t, pool, "mtask-1", "result") != 1 {
		t.Fatal("exactly one result row expected")
	}
}

// TestHandleLine_Done_PlainTaskReachesDone proves the MarkDone branch stays
// metadata-gated over the channel too (non-ticket tasks complete, EX-03
// regression guard).
func TestHandleLine_Done_PlainTaskReachesDone(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO tasks (id, title, status, claimed_by)
		VALUES ('mplain-1', 'plain', 'claimed', 'agent-x')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	ack := ackOf(t, h.HandleLine("agent-x", doneLine("mplain-1", "done", "", 1)))
	if !ack.OK || ack.Status != "done" {
		t.Fatalf("ack = %+v, want ok status=done", ack)
	}
	if status, _, _ := taskState(t, pool, "mplain-1"); status != "done" {
		t.Fatalf("status = %s, want done", status)
	}
}

// TestHandleLine_Done_WrongAgentNoOps — the guard's teeth: an envelope
// claiming a task held by ANOTHER agent must not move anything. The ack is
// ok (the envelope was valid and processed) but reports the unchanged
// status — the guest sees the truth.
func TestHandleLine_Done_WrongAgentNoOps(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-2", "@implementor-other-r1")
	seedAgent(t, pool, "implementor-imposter-r1")

	ack := ackOf(t, h.HandleLine("implementor-imposter-r1", doneLine("mtask-2", "not mine", "", 1)))
	if !ack.OK || ack.Status != "claimed" {
		t.Fatalf("ack = %+v, want ok status=claimed (unchanged)", ack)
	}
	if status, claimedBy, _ := taskState(t, pool, "mtask-2"); status != "claimed" || claimedBy != "@implementor-other-r1" {
		t.Fatalf("task moved: (%s, %q)", status, claimedBy)
	}
	if contextRows(t, pool, "mtask-2", "result") != 0 {
		t.Fatal("no result row expected on a no-op")
	}
}

// TestHandleLine_Done_Idempotency — the exactly-once gate: the same
// (task, agent, seq) answered duplicate:true with NO second transition
// (one result row, the ledger answered). A different seq from the same
// agent is a NEW signal and processes (the DB guards make that harmless).
func TestHandleLine_Done_Idempotency(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-3", "@impl-3-r1")
	seedAgent(t, pool, "impl-3-r1")

	first := ackOf(t, h.HandleLine("impl-3-r1", doneLine("mtask-3", "finished", "", 7)))
	if !first.OK || first.Duplicate {
		t.Fatalf("first ack = %+v, want ok non-duplicate", first)
	}
	dup := ackOf(t, h.HandleLine("impl-3-r1", doneLine("mtask-3", "finished", "", 7)))
	if !dup.OK || !dup.Duplicate {
		t.Fatalf("replay ack = %+v, want ok duplicate", dup)
	}
	if contextRows(t, pool, "mtask-3", "result") != 1 {
		t.Fatalf("result rows = %d, want 1 (no second transition)", contextRows(t, pool, "mtask-3", "result"))
	}
	// A different agent's envelope with the same task+seq is its own key —
	// and its guarded UPDATE no-ops on the claim (already released).
	dup2 := ackOf(t, h.HandleLine("impl-3-r2", doneLine("mtask-3", "finished", "", 7)))
	if !dup2.OK || dup2.Duplicate {
		t.Fatalf("other-agent ack = %+v, want ok non-duplicate (own key)", dup2)
	}
}

// TestHandleLine_RefusedDoesNotBurnKey — a refused envelope must not
// consume its dedupe key: the agent fixes its mistake and retries with the
// SAME seq, and the corrected envelope processes.
func TestHandleLine_RefusedDoesNotBurnKey(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)

	refused := ackOf(t, h.HandleLine("impl-4-r1", doneLine("missing-task", "oops", "", 1)))
	if refused.OK {
		t.Fatalf("ack = %+v, want refusal for unknown task", refused)
	}
	seedTicketTask(t, pool, "mtask-4", "@impl-4-r1")
	seedAgent(t, pool, "impl-4-r1")
	retry := ackOf(t, h.HandleLine("impl-4-r1", doneLine("mtask-4", "fixed", "", 1)))
	if !retry.OK || retry.Duplicate || retry.Status != "review" {
		t.Fatalf("retry ack = %+v, want ok fresh review", retry)
	}
}

// TestHandleLine_MalformedRefused — unparseable/unknown-type lines get
// honest refusals, never panics.
func TestHandleLine_MalformedRefused(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	for _, line := range []string{
		`not json at all`,
		`{"type":"nudge","task":"t"}`,
		`{"type":"done","task":"t"}`,
	} {
		ack := ackOf(t, h.HandleLine("agent-z", []byte(line)))
		if ack.OK || ack.Error == "" {
			t.Fatalf("line %q: ack = %+v, want refusal with error", line, ack)
		}
	}
}

// TestHandleLine_Done_RecordsPRGuarded — a done envelope carrying a PR
// records it only-if-empty (a task has one PR; the pipeline's writeback
// owns the url when one is already recorded) and lands it in the result
// row.
func TestHandleLine_Done_RecordsPRGuarded(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-5", "@impl-5-r1")
	seedAgent(t, pool, "impl-5-r1")

	ack := ackOf(t, h.HandleLine("impl-5-r1", doneLine("mtask-5", "shipped", "https://github.com/o/r/pull/1", 1)))
	if !ack.OK || ack.PR != "https://github.com/o/r/pull/1" {
		t.Fatalf("ack = %+v, want pr echoed", ack)
	}
	if _, _, pr := taskState(t, pool, "mtask-5"); pr != "https://github.com/o/r/pull/1" {
		t.Fatalf("pr_url = %q, want recorded", pr)
	}

	// Second task with an EXISTING pr_url: the guard must not overwrite.
	seedTicketTask(t, pool, "mtask-6", "@impl-6-r1")
	seedAgent(t, pool, "impl-6-r1")
	if _, err := pool.Exec(context.Background(),
		`UPDATE tasks SET pr_url='https://github.com/o/r/pull/9', pr_state='open' WHERE id='mtask-6'`); err != nil {
		t.Fatalf("pre-set pr: %v", err)
	}
	ack = ackOf(t, h.HandleLine("impl-6-r1", doneLine("mtask-6", "shipped elsewhere", "https://github.com/o/r/pull/2", 1)))
	if !ack.OK {
		t.Fatalf("ack = %+v, want ok", ack)
	}
	if _, _, pr := taskState(t, pool, "mtask-6"); pr != "https://github.com/o/r/pull/9" {
		t.Fatalf("pr_url = %q, want original kept", pr)
	}
}

// TestHandleLine_Done_RejectsPoisonedPR (MAQ-485): a done envelope
// carrying /pull/0 is refused before MarkDone, and the corrected retry with
// the same seq still lands because the bad envelope did not consume dedupe.
func TestHandleLine_Done_RejectsPoisonedPR(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-poison", "@impl-poison-r1")
	seedAgent(t, pool, "impl-poison-r1")

	ack := ackOf(t, h.HandleLine("impl-poison-r1", doneLine("mtask-poison", "shipped", "http://git.relay/acme/repo/pull/0", 1)))
	if ack.OK {
		t.Fatalf("ack = %+v, want refusal for /pull/0", ack)
	}
	if status, _, pr := taskState(t, pool, "mtask-poison"); status != "claimed" || pr != "" {
		t.Fatalf("task after poisoned done = (%s, pr=%q), want (claimed, empty)", status, pr)
	}

	ack = ackOf(t, h.HandleLine("impl-poison-r1", doneLine("mtask-poison", "shipped", "https://github.com/acme/repo/pull/272", 1)))
	if !ack.OK || ack.PR != "https://github.com/acme/repo/pull/272" {
		t.Fatalf("corrected ack = %+v, want ok with real PR", ack)
	}
}

// TestHandleLine_PRCreate_QueuesIntent — pr_create enqueues exactly one
// durable guest_open_pr intent (payload carries title/body), answers ok,
// and does NOT move the task: a claimed task surfacing as 'review' would
// let the dispatch pass mint a reviewer against a working implementor.
func TestHandleLine_PRCreate_QueuesIntent(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-7", "@impl-7-r1")
	seedAgent(t, pool, "impl-7-r1")

	ack := ackOf(t, h.HandleLine("impl-7-r1", prCreateLine("mtask-7", "Custom title", "Custom body", 1)))
	if !ack.OK || ack.Status != "claimed" || ack.PR != "" {
		t.Fatalf("ack = %+v, want ok queued, status untouched, no pr yet", ack)
	}
	if status, _, _ := taskState(t, pool, "mtask-7"); status != "claimed" {
		t.Fatalf("status = %s, want claimed (pr_create never completes)", status)
	}

	var kind string
	var payload []byte
	if err := pool.QueryRow(context.Background(), `
		SELECT kind, payload FROM task_outbox WHERE task_id='mtask-7'`).Scan(&kind, &payload); err != nil {
		t.Fatalf("intent row: %v", err)
	}
	if kind != pipeline.OutboxKindGuestOpenPr {
		t.Fatalf("intent kind = %s, want guest_open_pr", kind)
	}
	opts := db.ParseGuestPROptions(payload)
	if opts.Title != "Custom title" || opts.Body != "Custom body" {
		t.Fatalf("payload = %+v, want title/body carried", opts)
	}

	// Duplicate pr_create (retry after lost ack): answered duplicate, no
	// second intent (the partial-unique index + the ledger).
	dup := ackOf(t, h.HandleLine("impl-7-r1", prCreateLine("mtask-7", "Custom title", "Custom body", 1)))
	if !dup.OK || !dup.Duplicate {
		t.Fatalf("replay ack = %+v, want ok duplicate", dup)
	}
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM task_outbox WHERE task_id='mtask-7'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("intent rows = %d, want 1", n)
	}
}

// TestHandleLine_PRCreate_AlreadyHasPR — a task that already records a PR
// is answered ok with the existing url; nothing owed, no intent.
func TestHandleLine_PRCreate_AlreadyHasPR(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-8", "@impl-8-r1")
	seedAgent(t, pool, "impl-8-r1")
	if _, err := pool.Exec(context.Background(),
		`UPDATE tasks SET pr_url='https://github.com/o/r/pull/5' WHERE id='mtask-8'`); err != nil {
		t.Fatalf("pre-set pr: %v", err)
	}
	ack := ackOf(t, h.HandleLine("impl-8-r1", prCreateLine("mtask-8", "", "", 1)))
	if !ack.OK || ack.PR != "https://github.com/o/r/pull/5" {
		t.Fatalf("ack = %+v, want ok with existing pr", ack)
	}
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM task_outbox WHERE task_id='mtask-8'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("intent rows = %d, want 0", n)
	}
}

// TestLedger_FIFOEviction — the ledger is the fast belt, not the truth:
// capped, oldest keys evicted first, and the DB guards make an evicted-key
// replay harmless anyway.
func TestLedger_FIFOEviction(t *testing.T) {
	l := newLedger(2)
	k1 := dedupeKey{"t", "a", 1}
	k2 := dedupeKey{"t", "a", 2}
	k3 := dedupeKey{"t", "a", 3}
	if l.mark(k1) || l.mark(k2) {
		t.Fatal("fresh keys reported duplicate")
	}
	if !l.mark(k1) {
		t.Fatal("k1 replay not caught before eviction")
	}
	l.mark(k3) // evicts k1 (oldest)
	if l.mark(k1) {
		t.Fatal("evicted k1 should be forgotten (DB guards own correctness)")
	}
	// k1's re-insertion re-inserted it (evicting k2): both survivors dedupe.
	if !l.mark(k1) || !l.mark(k3) {
		t.Fatal("live keys must still dedupe")
	}
	if len(l.seen) != 2 {
		t.Fatalf("ledger size = %d, want cap 2", len(l.seen))
	}
}

// vg1TestWorktree seeds a git worktree with one committed tracked file and
// returns it plus a runGit helper. The done gate reads the real worktree, so
// these tests exercise the same probe as production.
func vg1TestWorktree(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	wt := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, string(out), err)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.txt")
	runGit("commit", "-q", "-m", "base")
	return wt, runGit
}

func vg1SetTaskWorktree(t *testing.T, pool *pgxpool.Pool, taskID, wt string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`UPDATE tasks SET worktree_path=$2 WHERE id=$1`, taskID, wt); err != nil {
		t.Fatalf("set worktree: %v", err)
	}
}

// TestHandleLine_Done_CleanTreePasses — the gate's negative control: a clean
// tracked tree completes exactly as before.
func TestVG1_HandleLine_Done_CleanTreePasses(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-clean", "@impl-clean-r1")
	seedAgent(t, pool, "impl-clean-r1")
	wt, _ := vg1TestWorktree(t)
	vg1SetTaskWorktree(t, pool, "mtask-clean", wt)

	ack := ackOf(t, h.HandleLine("impl-clean-r1", doneLine("mtask-clean", "proof", "", 1)))
	if !ack.OK || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok status=review", ack)
	}
	if contextRows(t, pool, "mtask-clean", "done_refused") != 0 {
		t.Fatal("clean tree must not record a done refusal")
	}
	// ADR-0031 VG-5: the clean gate interaction is counted too, not only the
	// refusals — the report needs a denominator.
	if contextRows(t, pool, "mtask-clean", "gate_event") != 1 {
		t.Fatal("want one done gate_event row for the clean interaction")
	}
}

// TestHandleLine_Done_TrackedDirtyRefused — ADR-0031 VG-1 D1: a tracked-dirty
// worktree refuses the done verb, leaves the claim in place, records the
// dirty list, and fires the refusal nudge. The same envelope seq then
// processes after the work is committed (the refusal does not burn dedupe).
func TestVG1_HandleLine_Done_TrackedDirtyRefused(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	// Create + commit the worktree BEFORE the task claim, so the base commit
	// cannot accidentally satisfy the D2 "commit after episode start" bypass.
	wt, runGit := vg1TestWorktree(t)
	seedTicketTask(t, pool, "mtask-dirty", "@impl-dirty-r1")
	seedAgent(t, pool, "impl-dirty-r1")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vg1SetTaskWorktree(t, pool, "mtask-dirty", wt)

	ack := ackOf(t, h.HandleLine("impl-dirty-r1", doneLine("mtask-dirty", "proof", "", 1)))
	if ack.OK || !strings.Contains(ack.Error, "tracked.txt") {
		t.Fatalf("ack = %+v, want refusal naming tracked.txt", ack)
	}
	if status, claimedBy, _ := taskState(t, pool, "mtask-dirty"); status != "claimed" || claimedBy != "@impl-dirty-r1" {
		t.Fatalf("task = (%s, %q), want claimed by the caller", status, claimedBy)
	}
	if contextRows(t, pool, "mtask-dirty", "done_refused") != 1 {
		t.Fatal("want one done_refused context row")
	}
	if contextRows(t, pool, "mtask-dirty", "result") != 0 {
		t.Fatal("a refused done must not write a result row")
	}
	var prompt string
	if err := pool.QueryRow(context.Background(), `
		SELECT content->>'prompt' FROM agent_inbox
		WHERE agent_id='impl-dirty-r1' AND external_msg_id='nudge:mtask-dirty:impl-dirty-r1'
	`).Scan(&prompt); err != nil {
		t.Fatalf("refusal nudge: %v", err)
	}
	if !strings.Contains(prompt, "tracked.txt") {
		t.Fatalf("nudge prompt = %q, want the dirty file list", prompt)
	}

	// Commit and retry the SAME envelope seq: the refusal did not consume it.
	runGit("add", "tracked.txt")
	runGit("commit", "-q", "-m", "persist the work")
	retry := ackOf(t, h.HandleLine("impl-dirty-r1", doneLine("mtask-dirty", "proof", "", 1)))
	if !retry.OK || retry.Status != "review" {
		t.Fatalf("retry ack = %+v, want ok status=review", retry)
	}
}

// TestHandleLine_Done_CommitAfterEpisodeBypasses — ADR-0031 VG-1 D2: the tree
// is dirty but the branch already carries a commit at/after the episode
// start, so the done routes to review (silent success) instead of a refusal.
func TestVG1_HandleLine_Done_CommitAfterEpisodeBypasses(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-bypass", "@impl-bypass-r1")
	seedAgent(t, pool, "impl-bypass-r1")
	wt, runGit := vg1TestWorktree(t)
	if _, err := pool.Exec(context.Background(),
		`UPDATE tasks SET claimed_at=NOW() - interval '1 hour' WHERE id='mtask-bypass'`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("episode work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.txt")
	runGit("commit", "-q", "-m", "episode work")
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("dirty after commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vg1SetTaskWorktree(t, pool, "mtask-bypass", wt)

	ack := ackOf(t, h.HandleLine("impl-bypass-r1", doneLine("mtask-bypass", "proof", "", 1)))
	if !ack.OK || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok status=review", ack)
	}
	if contextRows(t, pool, "mtask-bypass", "done_refused") != 0 {
		t.Fatal("bypassed work must not be refused")
	}
	var content string
	if err := pool.QueryRow(context.Background(), `
		SELECT content FROM task_context WHERE task_id='mtask-bypass' AND kind='verdict'
		ORDER BY id DESC LIMIT 1
	`).Scan(&content); err != nil {
		t.Fatalf("silent-success verdict: %v", err)
	}
	if !strings.Contains(content, "silent_success") || !strings.Contains(content, "commit_after_episode_start") {
		t.Fatalf("verdict = %q, want silent_success/commit_after_episode_start", content)
	}
	var nudges int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM agent_inbox WHERE agent_id='impl-bypass-r1'`).Scan(&nudges); err != nil {
		t.Fatal(err)
	}
	if nudges != 0 {
		t.Fatalf("nudges = %d, want 0 on a silent-success bypass", nudges)
	}
}

// TestHandleLine_Done_PRHeadMatchBypasses — ADR-0031 VG-1 D2's second
// signal: a dirty worktree whose HEAD equals the recorded PR head routes to
// review, no refusal/nudge.
func TestVG1_HandleLine_Done_PRHeadMatchBypasses(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-prhead", "@impl-prhead-r1")
	seedAgent(t, pool, "impl-prhead-r1")
	wt, runGit := vg1TestWorktree(t)
	head := runGit("rev-parse", "HEAD")
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ('mtask-prhead', 'impl-prhead-r1', 'pr_head', $1)
	`, head); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "tracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vg1SetTaskWorktree(t, pool, "mtask-prhead", wt)

	ack := ackOf(t, h.HandleLine("impl-prhead-r1", doneLine("mtask-prhead", "proof", "", 1)))
	if !ack.OK || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok status=review", ack)
	}
	if contextRows(t, pool, "mtask-prhead", "done_refused") != 0 {
		t.Fatal("PR-head match must not be refused")
	}
}

// TestHandleLine_Done_UntrackedOnlyDoesNotBlock — untracked files were never
// part of the PR; the gate ignores them (sound by construction).
func TestVG1_HandleLine_Done_UntrackedOnlyDoesNotBlock(t *testing.T) {
	pool := testPool(t)
	h := NewHandler(pool)
	seedTicketTask(t, pool, "mtask-untracked", "@impl-untracked-r1")
	seedAgent(t, pool, "impl-untracked-r1")
	wt, _ := vg1TestWorktree(t)
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vg1SetTaskWorktree(t, pool, "mtask-untracked", wt)

	ack := ackOf(t, h.HandleLine("impl-untracked-r1", doneLine("mtask-untracked", "proof", "", 1)))
	if !ack.OK || ack.Status != "review" {
		t.Fatalf("ack = %+v, want ok status=review (untracked ignored)", ack)
	}
	if contextRows(t, pool, "mtask-untracked", "done_refused") != 0 {
		t.Fatal("untracked-only dirt must not refuse")
	}
}
