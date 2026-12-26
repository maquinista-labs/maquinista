package pipeline

// MAQ-485: poisoned PR numbers (/pull/0) are rejected at every recording
// seam, healed by adopting the real branch PR, and bounded by the dispatch
// retry ledger instead of spinning forever.

import (
	"context"
	"errors"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/db"
)

func TestPRFromPullURL_RejectsNonPositiveNumber(t *testing.T) {
	for _, url := range []string{
		"http://git.relay/acme/repo/pull/0",
		"https://github.com/acme/repo/pull/0/",
		"https://github.com/acme/repo/pull/00",
		"https://github.com/acme/repo/pull/-1",
	} {
		if n, err := prFromPullURL(url); err == nil || !errors.Is(err, ErrPRNumberNotPositive) {
			t.Fatalf("prFromPullURL(%q) = (%d,%v), want the non-positive sentinel", url, n, err)
		}
	}
	if n, err := prFromPullURL("https://github.com/acme/repo/pull/272"); err != nil || n != 272 {
		t.Fatalf("prFromPullURL(valid) = (%d,%v), want (272,nil)", n, err)
	}
}

func TestTaskPR_TreatsPoisonedNumberAsNoPR(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	seedReviewTask(t, pool, "tpr0", "uuid-tpr0", "/tmp/wt-tpr0")
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"tpr0", "http://git.relay/acme/repo/pull/0")

	pr, ok, err := taskPR(ctx, pool, "tpr0")
	if err != nil {
		t.Fatalf("taskPR: %v", err)
	}
	if ok || pr != 0 {
		t.Fatalf("taskPR = (%d,%v), want no PR", pr, ok)
	}
}

func TestRecordGuestPRURL_RejectsPoisonedNumber(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('tpr-rec', 'poison', 'claimed')`)

	fired, err := db.RecordGuestPRURL(ctx, pool, "tpr-rec", "http://git.relay/acme/repo/pull/0")
	if err == nil {
		t.Fatal("RecordGuestPRURL accepted /pull/0, want a loud rejection")
	}
	if fired {
		t.Fatal("RecordGuestPRURL fired for /pull/0, want no write")
	}
	var prURL *string
	if err := pool.QueryRow(ctx, `SELECT pr_url FROM tasks WHERE id='tpr-rec'`).Scan(&prURL); err != nil {
		t.Fatalf("task: %v", err)
	}
	if prURL != nil {
		t.Fatalf("pr_url = %q, want untouched NULL", *prURL)
	}
}

func TestOpenPRForTask_RejectsPoisonedAdopt(t *testing.T) {
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	gh := &fakeGh{prURL: "https://github.com/o/r/pull/0"}

	if _, err := openPRForTask(ctx, gh, "tpr-open", worktree, "[MAQ-485] Poison guard", "MAQ-485", ""); err == nil {
		t.Fatal("openPRForTask accepted an adopted /pull/0, want a loud rejection")
	}
}

func TestOpenPRForTask_RejectsPoisonedCreate(t *testing.T) {
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	gh := &fakeGh{prCreateURL: "https://github.com/o/r/pull/0"}

	if _, err := openPRForTask(ctx, gh, "tpr-create", worktree, "[MAQ-485] Poison guard", "MAQ-485", ""); err == nil {
		t.Fatal("openPRForTask accepted a created /pull/0, want a loud rejection")
	}
}

// TestDispatch_HealsPoisonedPRURLByBranch is AC 3: a seeded row with
// /pull/0 and a real open PR on the branch is healed by the adopt-first
// sweep; the URL is re-recorded and the reviewer spawns.
func TestDispatch_HealsPoisonedPRURLByBranch(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree, headSHA := seedStalePRRepo(t)
	seedReviewTask(t, pool, "tpr-heal", "uuid-tpr-heal", worktree)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"tpr-heal", "http://git.relay/acme/repo/pull/0")
	gh := &fakeGh{
		prURL:   "https://github.com/acme/repo/pull/272",
		headSHA: headSHA,
	}
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}

	if err := dispatchPass(ctx, pool, gh, sp, DefaultImplementorIdleAfter); err != nil {
		t.Fatalf("dispatchPass: %v", err)
	}
	if got := taskCol(t, pool, "tpr-heal", "pr_url"); got != "https://github.com/acme/repo/pull/272" {
		t.Fatalf("pr_url = %q, want the adopted real PR", got)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 after the heal", len(sp.spawns))
	}
	if got := prHeadForAgent(ctx, pool, "tpr-heal", sp.spawns[0].AgentID); got != headSHA {
		t.Fatalf("review head = %q, want %q", got, headSHA)
	}
}

// TestDispatch_PoisonedPRURLParksAfterBoundedRetries is AC 2 for the
// reviewer leg: a poison row with no adoptable PR never loops unbounded.
func TestDispatch_PoisonedPRURLParksAfterBoundedRetries(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	seedReviewTask(t, pool, "tpr-park", "uuid-tpr-park", worktree)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"tpr-park", "http://git.relay/acme/repo/pull/0")
	gh := &fakeGh{} // no open PR on the branch
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}

	const maxAttempts = 3
	for i := 1; i <= maxAttempts; i++ {
		if err := dispatchPassWith(ctx, pool, gh, sp, DefaultImplementorIdleAfter, maxAttempts, parkFanout{}); err != nil {
			t.Fatalf("dispatchPassWith %d: %v", i, err)
		}
		want := "review"
		if i == maxAttempts {
			want = "pending_approval"
		}
		if got := taskCol(t, pool, "tpr-park", "status"); got != want {
			t.Fatalf("status after %d failures = %q, want %q", i, got, want)
		}
	}
	if sp.attempts != 0 {
		t.Fatalf("spawn attempts = %d, want 0 (heal never succeeded)", sp.attempts)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='tpr-park' AND kind='observation' AND content LIKE 'dispatch_failure:%'`); n != 1 {
		t.Fatalf("park escalation rows = %d, want exactly 1", n)
	}
}

// TestFixerPass_PoisonedPRURLParksAfterBoundedRetries is AC 2 for the fixer
// leg: the same ledger bounds the sync/heal spin.
func TestFixerPass_PoisonedPRURLParksAfterBoundedRetries(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	seedFixEpisode(t, pool, "tpr-fix", "uuid-tpr-fix", worktree, 1)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`,
		"tpr-fix", "http://git.relay/acme/repo/pull/0")
	gh := &fakeGh{} // no open PR on the branch
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}

	const maxAttempts = 2
	for i := 1; i <= maxAttempts; i++ {
		if err := fixerPassWith(ctx, pool, gh, sp, DefaultImplementorIdleAfter, maxAttempts, parkFanout{}); err != nil {
			t.Fatalf("fixerPassWith %d: %v", i, err)
		}
		want := "changes_requested"
		if i == maxAttempts {
			want = "pending_approval"
		}
		if got := taskCol(t, pool, "tpr-fix", "status"); got != want {
			t.Fatalf("status after %d failures = %q, want %q", i, got, want)
		}
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0", len(sp.spawns))
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='tpr-fix' AND kind='observation' AND content LIKE 'dispatch_failure:%'`); n != 1 {
		t.Fatalf("park escalation rows = %d, want exactly 1", n)
	}
}

// TestPRFromPullURL_ToleratesSuffixesButRejectsPoison ensures a trailing
// path/query/fragment cannot smuggle a non-positive number past the parser
// (and the recorder guard that shares the same shape).
func TestPRFromPullURL_ToleratesSuffixesButRejectsPoison(t *testing.T) {
	for _, url := range []string{
		"https://github.com/acme/repo/pull/0/files",
		"https://github.com/acme/repo/pull/0?x=1",
		"https://github.com/acme/repo/pull/-1#discussion_r1",
	} {
		if n, err := prFromPullURL(url); err == nil || !errors.Is(err, ErrPRNumberNotPositive) {
			t.Fatalf("prFromPullURL(%q) = (%d,%v), want the non-positive sentinel", url, n, err)
		}
	}
	if n, err := prFromPullURL("https://github.com/acme/repo/pull/272/files"); err != nil || n != 272 {
		t.Fatalf("prFromPullURL(valid suffix) = (%d,%v), want (272,nil)", n, err)
	}
}

func TestValidatePRURLNumber_RejectsPoisonWithSuffix(t *testing.T) {
	for _, url := range []string{
		"https://github.com/acme/repo/pull/0/files",
		"https://github.com/acme/repo/pull/0?x=1",
		"https://github.com/acme/repo/pull/-1#discussion_r1",
	} {
		if err := db.ValidatePRURLNumber(url); err == nil {
			t.Fatalf("ValidatePRURLNumber(%q) accepted a poisoned PR number", url)
		}
	}
	if err := db.ValidatePRURLNumber("https://github.com/acme/repo/pull/272/files"); err != nil {
		t.Fatalf("ValidatePRURLNumber(valid suffix) = %v, want nil", err)
	}
}

// TestFixerPass_SpawnFailureParksAfterBoundedRetries is the reviewer-arm
// ledger's fixer-spawn symmetry: a persistently failing fixer spawn parks
// pending_approval after maxAttempts instead of retrying forever.
func TestFixerPass_SpawnFailureParksAfterBoundedRetries(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	worktree := seedOutboxWorktree(t)
	seedFixEpisode(t, pool, "tpr-fix-spawn", "uuid-tpr-fix-spawn", worktree, 1)
	gh := &fakeGh{}
	sp := &fakeSpawner{t: t, pool: pool, failErr: errors.New("spawn refused")}

	const maxAttempts = 2
	for i := 1; i <= maxAttempts; i++ {
		if err := fixerPassWith(ctx, pool, gh, sp, DefaultImplementorIdleAfter, maxAttempts, parkFanout{}); err != nil {
			t.Fatalf("fixerPassWith %d: %v", i, err)
		}
		want := "changes_requested"
		if i == maxAttempts {
			want = "pending_approval"
		}
		if got := taskCol(t, pool, "tpr-fix-spawn", "status"); got != want {
			t.Fatalf("status after %d failures = %q, want %q", i, got, want)
		}
	}
	if sp.attempts != maxAttempts {
		t.Fatalf("spawn attempts = %d, want %d", sp.attempts, maxAttempts)
	}
	if n := count(t, pool, `SELECT count(*) FROM task_context
		WHERE task_id='tpr-fix-spawn' AND kind='observation' AND content LIKE 'dispatch_failure:%'`); n != 1 {
		t.Fatalf("park escalation rows = %d, want exactly 1", n)
	}
}
