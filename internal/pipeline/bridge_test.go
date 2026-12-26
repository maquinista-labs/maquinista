package pipeline

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

// testPool spins a disposable Postgres with the full migration chain applied.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := testPoolDSN(t)
	return pool
}

// initBridge applies the full migration chain to a fresh test database.
func initBridge(pool *pgxpool.Pool) error {
	if _, err := db.RunMigrations(pool); err != nil {
		return fmt.Errorf("RunMigrations: %w", err)
	}
	return nil
}

// testPoolDSN is testPool plus the fresh database's DSN (for the done-script
// test, which hands it to a subprocess).
func testPoolDSN(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	return dbtest.PgContainerWithInitDSN(t, initBridge)
}

// runBridge runs a database-backed body with a whole-body retry when the
// shared Postgres container disappears mid-test. Setup-only retries cannot
// help once the body is executing: the next query then surfaces a raw
// "unexpected EOF" and reds the package for an infra hiccup rather than a
// real claim bug.
func runBridge(t *testing.T, body func(context.Context, *pgxpool.Pool) error) {
	t.Helper()
	dbtest.RunWithInit(t, initBridge, func(pool *pgxpool.Pool) error {
		return body(context.Background(), pool)
	})
}

// execOK is the local mustExec (the db package one is not importable).
func execOK(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func seedIssue(n int) Issue {
	return Issue{
		ID:          fmt.Sprintf("uuid-%d", n),
		Key:         fmt.Sprintf("MAQ-%d", 100+n),
		Title:       fmt.Sprintf("Do thing %d", n),
		Description: "the body",
		URL:         fmt.Sprintf("https://linear.app/maq/MAQ-%d", 100+n),
		Priority:    2,
		Labels:      []string{PipelineLabelName},
	}
}

func TestClaim_InsertsTaskRow(t *testing.T) {
	runBridge(t, func(ctx context.Context, pool *pgxpool.Pool) error {
		iss := seedIssue(1)
		created, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil)
		if err != nil {
			return fmt.Errorf("ClaimIssue: %w", err)
		}
		if !created {
			return fmt.Errorf("first claim should create")
		}

		var status, title, project string
		var meta map[string]any
		if err := pool.QueryRow(ctx, `
			SELECT status, title, project_id, metadata FROM tasks
			WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
		).Scan(&status, &title, &project, &meta); err != nil {
			return fmt.Errorf("task row: %w", err)
		}
		if status != "ready" {
			return fmt.Errorf("status = %q, want ready (scheduler-claimable)", status)
		}
		if want := "[MAQ-101] Do thing 1"; title != want {
			return fmt.Errorf("title = %q, want %q", title, want)
		}
		if project != "brisa" {
			return fmt.Errorf("project_id = %q, want brisa", project)
		}
		if got, _ := meta["ticket_url"].(string); got != iss.URL {
			return fmt.Errorf("metadata.ticket_url = %q, want %q", got, iss.URL)
		}
		if got := fmt.Sprint(meta["board_priority"]); got != fmt.Sprint(iss.Priority) {
			return fmt.Errorf("metadata.board_priority = %q, want %d", got, iss.Priority)
		}
		return nil
	})
}

func TestClaim_InsertsMapRow(t *testing.T) {
	runBridge(t, func(ctx context.Context, pool *pgxpool.Pool) error {
		iss := seedIssue(2)
		created, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil)
		if err != nil {
			return fmt.Errorf("ClaimIssue: %w", err)
		}
		if !created {
			return fmt.Errorf("ClaimIssue: created=false, want a fresh claim")
		}

		var pend, last *string
		var attempts int
		if err := pool.QueryRow(ctx, `
			SELECT pending_state, last_synced_state, attempts
			FROM ticket_issue_map WHERE issue_id = $1`, iss.ID,
		).Scan(&pend, &last, &attempts); err != nil {
			return fmt.Errorf("map row: %w", err)
		}
		if pend == nil || *pend != ColInProgress.String() {
			return fmt.Errorf("pending_state = %v, want %q", pend, ColInProgress.String())
		}
		if last != nil {
			return fmt.Errorf("last_synced_state = %v, want NULL on a fresh claim", last)
		}
		if attempts != 0 {
			return fmt.Errorf("attempts = %d, want 0", attempts)
		}
		return nil
	})
}

func TestClaim_Idempotent(t *testing.T) {
	runBridge(t, func(ctx context.Context, pool *pgxpool.Pool) error {
		iss := seedIssue(3)
		if _, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil); err != nil {
			return fmt.Errorf("first claim: %w", err)
		}
		created, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil)
		if err != nil {
			return fmt.Errorf("second claim: %w", err)
		}
		if created {
			return fmt.Errorf("second claim should not create")
		}

		var tasks, maps int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID).Scan(&tasks); err != nil || tasks != 1 {
			return fmt.Errorf("tasks rows for issue = %d (err=%v), want exactly 1", tasks, err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&maps); err != nil || maps != 1 {
			return fmt.Errorf("map rows for issue = %d (err=%v), want exactly 1", maps, err)
		}
		var pend string
		if err := pool.QueryRow(ctx, `SELECT pending_state FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&pend); err != nil || pend != ColInProgress.String() {
			return fmt.Errorf("map row changed on re-claim: pend=%q err=%v", pend, err)
		}
		return nil
	})
}

// TestValidateIntakeIssue pins the MAQ-366/MAQ-434 validator: a card may be
// claimed when it carries a machine queue label. A missing board priority is
// self-healed by intake, not rejected — rejecting it stranded the card in
// Todo with no task (the ops-validator's bridge-stall shape).
func TestValidateIntakeIssue(t *testing.T) {
	valid := seedIssue(80)
	if err := ValidateIntakeIssue(valid); err != nil {
		t.Fatalf("valid card rejected: %v", err)
	}

	heal := seedIssue(81)
	heal.Labels = []string{HealLabelName}
	if err := ValidateIntakeIssue(heal); err != nil {
		t.Fatalf("heal card rejected: %v", err)
	}

	// A machine card with no priority is still promotable: intake defaults it
	// and records the self-heal on the task.
	noPriority := seedIssue(82)
	noPriority.Priority = 0
	if err := ValidateIntakeIssue(noPriority); err != nil {
		t.Fatalf("priority-less machine card rejected: %v (intake must self-heal it)", err)
	}

	for _, tc := range []struct {
		name string
		card Issue
	}{
		{"missing queue label", Issue{Key: "MAQ-2", Priority: 2}},
		{"missing queue label and priority", Issue{Key: "MAQ-3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIntakeIssue(tc.card)
			if err == nil {
				t.Fatal("card without a machine queue label accepted")
			}
			if !strings.Contains(err.Error(), "pipeline") {
				t.Errorf("error %q must name the missing queue label", err)
			}
		})
	}
}

// TestClaim_RejectsUnpromotableCard pins the claim primitive guard: even a
// direct caller cannot mint a task for a card with no machine queue label.
// A priority-less machine card is NOT rejected — it is self-healed (see
// TestClaim_DefaultsMissingPriority).
func TestClaim_RejectsUnpromotableCard(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	iss := Issue{ID: "uuid-invalid-label", Key: "MAQ-202", Priority: 2}
	created, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil)
	if err == nil {
		t.Fatalf("ClaimIssue accepted a card without a machine queue label (created=%v)", created)
	}
	if created {
		t.Errorf("created = true, want false")
	}
	var tasks int
	if qerr := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID).Scan(&tasks); qerr != nil {
		t.Fatalf("task count: %v", qerr)
	}
	if tasks != 0 {
		t.Errorf("task rows = %d, want 0", tasks)
	}
}

// TestClaim_DefaultsMissingPriority pins the MAQ-434 self-heal: a Todo
// machine card whose Linear priority is 0/No priority claims at the default
// priority instead of being rejected and stranded with no task row.
func TestClaim_DefaultsMissingPriority(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	iss := seedIssue(84)
	iss.Priority = 0
	created, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil)
	if err != nil || !created {
		t.Fatalf("ClaimIssue: created=%v err=%v, want a self-healed claim", created, err)
	}

	var priority int
	var defaulted bool
	if err := pool.QueryRow(ctx, `
		SELECT priority, COALESCE((metadata->>'priority_defaulted')::boolean, false)
		FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
	).Scan(&priority, &defaulted); err != nil {
		t.Fatalf("task row: %v", err)
	}
	if priority != DefaultClaimPriority {
		t.Errorf("priority = %d, want the default %d", priority, DefaultClaimPriority)
	}
	if !defaulted {
		t.Error("metadata.priority_defaulted = false, want true (self-heal must be queryable)")
	}
	var note string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = (SELECT id FROM tasks WHERE metadata->>'ticket_issue_id' = $1)
		  AND kind = 'observation'
		ORDER BY created_at DESC LIMIT 1`, iss.ID,
	).Scan(&note); err != nil {
		t.Fatalf("self-heal observation: %v", err)
	}
	if !strings.Contains(note, "priority was missing") || !strings.Contains(note, "self-healed") {
		t.Errorf("observation %q must name the missing priority and the self-heal", note)
	}
}

// TestClaimReady_SelfHealsMissingPriority pins the intake tick: a
// priority-less machine card is claimed (not skipped), so it can never sit in
// Todo with no task and look like a stalled bridge. A card with no machine
// queue label is still rejected.
func TestClaimReady_SelfHealsMissingPriority(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	noPriority := seedIssue(85)
	noPriority.Priority = 0
	noLabel := seedIssue(86)
	noLabel.Labels = nil
	prov := &fakeTickets{todo: []Issue{noPriority, noLabel}}
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa"}

	seen, claimed, err := claimReady(ctx, pool, prov, cfg)
	if err != nil {
		t.Fatalf("claimReady: %v", err)
	}
	if seen != 2 || claimed != 1 {
		t.Fatalf("seen/claimed = %d/%d, want 2/1 (only the unlabeled card is rejected)", seen, claimed)
	}

	var status string
	var priority int
	if err := pool.QueryRow(ctx, `
		SELECT t.status, t.priority
		FROM tasks t WHERE t.metadata->>'ticket_issue_id' = $1`, noPriority.ID,
	).Scan(&status, &priority); err != nil {
		t.Fatalf("priority-less card task: %v", err)
	}
	if status != "ready" || priority != DefaultClaimPriority {
		t.Errorf("task status/priority = %q/%d, want ready/%d", status, priority, DefaultClaimPriority)
	}

	var tasks, maps int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, noLabel.ID).Scan(&tasks); err != nil {
		t.Fatalf("unlabeled task count: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_issue_map WHERE issue_id = $1`, noLabel.ID).Scan(&maps); err != nil {
		t.Fatalf("unlabeled map count: %v", err)
	}
	if tasks != 0 || maps != 0 {
		t.Errorf("unlabeled card: tasks/maps = %d/%d, want 0/0 (rejected before claim)", tasks, maps)
	}
}

func TestClaim_SchedulerQueryMatches(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	iss := seedIssue(4)
	if _, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil); err != nil {
		t.Fatalf("ClaimIssue: %v", err)
	}

	// The literal task-scheduler claim query (taskscheduler.go:94-105 shape).
	var taskID string
	var role *string
	err := pool.QueryRow(ctx, `
		SELECT id, metadata->>'role'
		FROM tasks t
		WHERE status = 'ready'
		  AND NOT EXISTS (
		        SELECT 1 FROM agents a
		        WHERE a.task_id = t.id AND a.status <> 'dead'
		      )
		ORDER BY priority DESC, created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1
	`).Scan(&taskID, &role)
	if err != nil {
		t.Fatalf("scheduler query did not match the claimed task: %v", err)
	}
	var want string
	if err := pool.QueryRow(ctx, `SELECT id FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID).Scan(&want); err != nil {
		t.Fatalf("seeded task: %v", err)
	}
	if taskID != want {
		t.Errorf("scheduler claimed %q, want the bridge task %q", taskID, want)
	}
	if role != nil {
		t.Errorf("bridge task carries role %q, want NULL (EX-02 seeds souls)", *role)
	}
}

// --- MAQ-13: bridge-claimed tasks must land with a usable sibling worktree.

// initTestRepo builds a minimal git checkout with an origin/main remote
// tracking ref — enough for EnsureIssueWorktree to branch from origin/main.
func initTestRepo(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	run("config", "user.email", "test@maquinista")
	run("config", "user.name", "test")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "init")
	// origin/main remote-tracking ref without a real remote.
	sha := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", dir, "rev-parse", "HEAD")))
	if out, err := exec.Command("git", "-C", dir, "update-ref", "refs/remotes/origin/main", sha).CombinedOutput(); err != nil {
		t.Fatalf("update-ref: %v: %s", err, out)
	}
	return dir
}

func mustOut(t *testing.T, ctx context.Context, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(args[0], args[1:]...).Output()
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out
}

func TestSlugFromKey(t *testing.T) {
	cases := map[string]string{
		"MAQ-13":    "maq13",
		"BRISA-101": "brisa101",
		"abc":       "abc",
		"--":        "",
	}
	for in, want := range cases {
		if got := SlugFromKey(in); got != want {
			t.Errorf("SlugFromKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSiblingDir(t *testing.T) {
	got := SiblingDir("/home/u/code/maquinista", "maq13")
	want := "/home/u/code/maquinista.maq13"
	if got != want {
		t.Errorf("SiblingDir = %q, want %q", got, want)
	}
}

func TestEnsureIssueWorktree_CreatesFromOriginMain(t *testing.T) {
	repo := initTestRepo(t)
	iss := Issue{ID: "uuid-wt", Key: "MAQ-13", Title: "t"}

	wt, err := EnsureIssueWorktree(repo, iss)
	if err != nil {
		t.Fatalf("EnsureIssueWorktree: %v", err)
	}
	// House convention: sibling dir, never inside the repo.
	if want := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".maq13"); wt != want {
		t.Errorf("worktree = %q, want %q", wt, want)
	}
	if fi, err := os.Stat(filepath.Join(wt, ".git")); err != nil || fi == nil {
		t.Fatalf("created path is not a worktree (no .git): %v", err)
	}
	branch := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", wt, "branch", "--show-current")))
	if branch != "maq13" {
		t.Errorf("branch = %q, want maq13", branch)
	}

	// Idempotent: second call reuses the same worktree.
	wt2, err := EnsureIssueWorktree(repo, iss)
	if err != nil || wt2 != wt {
		t.Errorf("reuse: wt2=%q err=%v, want %q", wt2, err, wt)
	}
}

func TestEnsureIssueWorktree_AttachesExistingBranch(t *testing.T) {
	repo := initTestRepo(t)
	// Branch exists (worktree was removed, branch kept).
	if out, err := exec.Command("git", "-C", repo, "branch", "maq7").CombinedOutput(); err != nil {
		t.Fatalf("branch: %v: %s", err, out)
	}
	wt, err := EnsureIssueWorktree(repo, Issue{ID: "u", Key: "MAQ-7"})
	if err != nil {
		t.Fatalf("EnsureIssueWorktree: %v", err)
	}
	branch := strings.TrimSpace(string(mustOut(t, context.Background(), "git", "-C", wt, "branch", "--show-current")))
	if branch != "maq7" {
		t.Errorf("branch = %q, want maq7 (attach)", branch)
	}
}

// TestClaim_GateNoneObservation (ADR-0016 R-04 AC 2): a ticket pointing at
// a repo explicitly configured `gate: "none"` must get a task observation
// AT CLAIM — the opt-out is a visible per-task fact, not a silent config
// flip. A `gate: "go"` (or label-free) claim writes no such observation.
func TestClaim_GateNoneObservation(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	t.Setenv(ReposEnv, `{"arapuka":{"path":"/srv/arapuka","gate":"none"},"maquinista":{"path":"/srv/maquinista","gate":"go"}}`)

	claim := func(n int, slug string) (taskID, observation string) {
		t.Helper()
		iss := seedIssue(n)
		iss.Labels = []string{"pipeline", "repo:" + slug}
		if _, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", nil); err != nil {
			t.Fatalf("ClaimIssue(%s): %v", slug, err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT id FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
		).Scan(&taskID); err != nil {
			t.Fatalf("task for %s: %v", slug, err)
		}
		err := pool.QueryRow(ctx, `
			SELECT COALESCE(string_agg(content, '\n'), '')
			FROM task_context WHERE task_id = $1 AND agent_id = 'pipeline'`, taskID,
		).Scan(&observation)
		if err != nil {
			t.Fatalf("observation for %s: %v", slug, err)
		}
		return taskID, observation
	}

	_, obs := claim(20, "arapuka")
	for _, want := range []string{"gate profile", GateProfileNone, ReposEnv, "explicitly skipped"} {
		if !strings.Contains(obs, want) {
			t.Errorf("gate-none claim observation %q missing %q", obs, want)
		}
	}

	_, obs = claim(21, "maquinista")
	if obs != "" {
		t.Errorf("gate-go claim must not record an opt-out observation, got %q", obs)
	}
}

// TestClaimGateProfile_WorktreeMismatchIsNotObserved: R-04's claim profile
// comes from the label, but the merge gate reads the actual worktree. In this
// base (before R-03 provisions labeled repos) a `none` label over a
// deployment-repo worktree must not record a skip the gate will contradict;
// a matching worktree (or no worktree yet) still surfaces the label profile.
func TestClaimGateProfile_WorktreeMismatchIsNotObserved(t *testing.T) {
	repo := initTestRepo(t)
	foreign := t.TempDir()
	iss := seedIssue(22)
	iss.Labels = []string{"pipeline", "repo:arapuka"}

	t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, foreign))
	if slug, profile := claimGateProfile(iss, &repo); slug != "arapuka" || profile != GateProfileGo {
		t.Errorf("mismatched worktree: slug=%q profile=%q, want arapuka/go (worktree wins)", slug, profile)
	}

	t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, repo))
	if _, profile := claimGateProfile(iss, &repo); profile != GateProfileNone {
		t.Errorf("matching worktree: profile=%q, want %s", profile, GateProfileNone)
	}

	// Operator config may name the same repo through a symlink; the common
	// dir and the registry path must still be recognized as one repo.
	link := filepath.Join(t.TempDir(), "arapuka")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, link))
	if _, profile := claimGateProfile(iss, &repo); profile != GateProfileNone {
		t.Errorf("symlinked registry path: profile=%q, want %s", profile, GateProfileNone)
	}

	if _, profile := claimGateProfile(iss, nil); profile != GateProfileNone {
		t.Errorf("worktree not provisioned yet: profile=%q, want the label-declared %s", profile, GateProfileNone)
	}
}

func TestClaim_SetsWorktreePath(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	repo := initTestRepo(t)
	iss := seedIssue(9)
	wt, err := EnsureIssueWorktree(repo, iss)
	if err != nil {
		t.Fatalf("EnsureIssueWorktree: %v", err)
	}
	created, err := ClaimIssue(ctx, pool, iss, "team-maq", "brisa", &wt)
	if err != nil || !created {
		t.Fatalf("ClaimIssue: created=%v err=%v", created, err)
	}
	var got *string
	if err := pool.QueryRow(ctx,
		`SELECT worktree_path FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
	).Scan(&got); err != nil {
		t.Fatalf("task row: %v", err)
	}
	if got == nil || *got != wt {
		t.Errorf("worktree_path = %v, want %q", got, wt)
	}
}

// --- ADR-0016 R-03: repo:<slug> labels resolve the task's repo per ticket.

// repoWithForeignBase builds a repo whose origin/trunk points at the first
// commit while origin/main points at a newer commit — enough to prove a
// foreign registry base actually selects the branch point.
func repoWithForeignBase(t *testing.T) (repo, trunkSHA string) {
	t.Helper()
	ctx := context.Background()
	repo = initTestRepo(t)
	run := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	trunkSHA = strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", repo, "rev-parse", "HEAD")))
	if err := os.WriteFile(filepath.Join(repo, "newer.txt"), []byte("newer"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "newer main")
	mainSHA := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", repo, "rev-parse", "HEAD")))
	if out, err := exec.Command("git", "-C", repo, "update-ref", "refs/remotes/origin/main", mainSHA).CombinedOutput(); err != nil {
		t.Fatalf("update-ref origin/main: %v: %s", err, out)
	}
	if out, err := exec.Command("git", "-C", repo, "update-ref", "refs/remotes/origin/trunk", trunkSHA).CombinedOutput(); err != nil {
		t.Fatalf("update-ref origin/trunk: %v: %s", err, out)
	}
	return repo, trunkSHA
}

// TestClaimReady_RepoLabels pins the R-03 claim paths end to end with one
// disposable Postgres: a labeled ticket provisions the foreign repo's sibling
// (registry base wins), an unknown label is refused into pending_approval with
// one observation, and a ticket without a repo:<slug> label keeps the deployment
// repo. One pool keeps this addition to the package's test-database churn bounded.
func TestClaimReady_RepoLabels(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	t.Run("labeled ticket provisions foreign sibling", func(t *testing.T) {
		foreign, trunkSHA := repoWithForeignBase(t)
		deployment := initTestRepo(t)
		t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q,"base":"origin/trunk"}}`, foreign))

		iss := seedIssue(30)
		iss.Labels = []string{"pipeline", "repo:arapuka"}
		cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa", Repo: deployment}

		seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
		if err != nil {
			t.Fatalf("claimReady: %v", err)
		}
		if seen != 1 || claimed != 1 {
			t.Fatalf("seen/claimed = %d/%d, want 1/1", seen, claimed)
		}

		var status string
		var wt *string
		if err := pool.QueryRow(ctx, `
			SELECT status, worktree_path FROM tasks
			WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
		).Scan(&status, &wt); err != nil {
			t.Fatalf("task row: %v", err)
		}
		if status != "ready" {
			t.Errorf("status = %q, want ready", status)
		}
		wantWT := SiblingDir(foreign, "maq130")
		if wt == nil || *wt != wantWT {
			t.Fatalf("worktree_path = %v, want foreign sibling %q", wt, wantWT)
		}
		t.Cleanup(func() {
			_ = exec.Command("git", "-C", foreign, "worktree", "remove", "--force", wantWT).Run()
			_ = exec.Command("git", "-C", foreign, "branch", "-D", "maq130").Run()
		})
		if fi, err := os.Stat(filepath.Join(wantWT, ".git")); err != nil || fi == nil {
			t.Fatalf("foreign worktree missing .git: %v", err)
		}
		if branch := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", *wt, "branch", "--show-current"))); branch != "maq130" {
			t.Errorf("branch = %q, want maq130", branch)
		}
		if head := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", *wt, "rev-parse", "HEAD"))); head != trunkSHA {
			t.Errorf("worktree HEAD = %s, want origin/trunk %s (registry base must win)", head, trunkSHA)
		}
		// Never the deployment repo: its sibling is a different directory.
		if _, err := os.Stat(SiblingDir(deployment, "maq130")); !os.IsNotExist(err) {
			t.Errorf("deployment sibling exists (err=%v) — foreign label fell back to deployment", err)
		}
	})

	t.Run("unknown slug parks pending_approval", func(t *testing.T) {
		deployment := initTestRepo(t)
		t.Setenv(ReposEnv, fmt.Sprintf(`{"arapuka":{"path":%q}}`, deployment))

		iss := seedIssue(31)
		iss.Labels = []string{"pipeline", "repo:missing"}
		cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa", Repo: deployment}
		prov := &fakeTickets{todo: []Issue{iss}}

		seen, claimed, err := claimReady(ctx, pool, prov, cfg)
		if err != nil {
			t.Fatalf("claimReady: %v", err)
		}
		if seen != 1 || claimed != 1 {
			t.Fatalf("seen/claimed = %d/%d, want 1/1 (claim is recorded as refused)", seen, claimed)
		}

		var status string
		var wt *string
		var taskID string
		if err := pool.QueryRow(ctx, `
			SELECT id, status, worktree_path FROM tasks
			WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
		).Scan(&taskID, &status, &wt); err != nil {
			t.Fatalf("task row: %v", err)
		}
		if status != "pending_approval" {
			t.Errorf("status = %q, want pending_approval (unknown slug must never be guessed)", status)
		}
		if wt != nil {
			t.Errorf("worktree_path = %v, want NULL (no worktree for a refused claim)", wt)
		}
		var observation string
		if err := pool.QueryRow(ctx, `
			SELECT content FROM task_context
			WHERE task_id = $1 AND kind = 'observation'
			ORDER BY created_at DESC LIMIT 1`, taskID,
		).Scan(&observation); err != nil {
			t.Fatalf("claim observation: %v", err)
		}
		for _, want := range []string{"missing", ReposEnv} {
			if !strings.Contains(observation, want) {
				t.Errorf("observation %q must name %q (precise refusal)", observation, want)
			}
		}
		// No fallback sibling in the deployment repo.
		if _, err := os.Stat(SiblingDir(deployment, "maq131")); !os.IsNotExist(err) {
			t.Errorf("deployment sibling exists (err=%v) — unknown slug was guessed", err)
		}
		// The map row still makes this claim single-owner: re-ticks create nothing.
		seen2, claimed2, err := claimReady(ctx, pool, prov, cfg)
		if err != nil {
			t.Fatalf("re-claim: %v", err)
		}
		if seen2 != 1 || claimed2 != 0 {
			t.Errorf("re-claim seen/claimed = %d/%d, want 1/0", seen2, claimed2)
		}
		var tasks, observations int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID).Scan(&tasks); err != nil || tasks != 1 {
			t.Errorf("tasks rows = %d (err=%v), want 1", tasks, err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM task_context
			WHERE task_id = $1 AND kind = 'observation'`, taskID).Scan(&observations); err != nil || observations != 1 {
			t.Errorf("observation rows = %d (err=%v), want 1 (exactly-once refusal)", observations, err)
		}
	})

	t.Run("repo-label-free ticket keeps deployment repo", func(t *testing.T) {
		deployment := initTestRepo(t)
		// A populated registry must not affect a ticket without a repo:<slug> label.
		t.Setenv(ReposEnv, `{"arapuka":{"path":"/srv/arapuka","base":"origin/trunk"}}`)

		iss := seedIssue(32) // pipeline label, no repo:<slug>
		cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa", Repo: deployment}

		seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
		if err != nil {
			t.Fatalf("claimReady: %v", err)
		}
		if seen != 1 || claimed != 1 {
			t.Fatalf("seen/claimed = %d/%d, want 1/1", seen, claimed)
		}

		var status string
		var wt *string
		if err := pool.QueryRow(ctx, `
			SELECT status, worktree_path FROM tasks
			WHERE metadata->>'ticket_issue_id' = $1`, iss.ID,
		).Scan(&status, &wt); err != nil {
			t.Fatalf("task row: %v", err)
		}
		if status != "ready" {
			t.Errorf("status = %q, want ready", status)
		}
		wantWT := SiblingDir(deployment, "maq132")
		if wt == nil || *wt != wantWT {
			t.Fatalf("worktree_path = %v, want deployment sibling %q", wt, wantWT)
		}
		t.Cleanup(func() {
			_ = exec.Command("git", "-C", deployment, "worktree", "remove", "--force", wantWT).Run()
			_ = exec.Command("git", "-C", deployment, "branch", "-D", "maq132").Run()
		})
		if branch := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", *wt, "branch", "--show-current"))); branch != "maq132" {
			t.Errorf("branch = %q, want maq132", branch)
		}
		wantBase := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", deployment, "rev-parse", "refs/remotes/origin/main")))
		if head := strings.TrimSpace(string(mustOut(t, ctx, "git", "-C", *wt, "rev-parse", "HEAD"))); head != wantBase {
			t.Errorf("repo-label-free worktree HEAD = %s, want deployment origin/main %s", head, wantBase)
		}
	})
}

// TestClaimReady_ReclaimsCompletedMapping pins the board-driven re-entry:
// when a card is moved back to Todo after its mapped task reached Done, the
// intake pass claims it as a FRESH task and repoints the map row. Before
// this, the map row (the single-owner claim) considered the issue claimed
// forever, so the card sat in Todo with no active task — the MAQ-86 shape.
func TestClaimReady_ReclaimsCompletedMapping(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	iss := seedIssue(5)
	prov := &fakeTickets{todo: []Issue{iss}}
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa"}

	seen, claimed, err := claimReady(ctx, pool, prov, cfg)
	if err != nil || seen != 1 || claimed != 1 {
		t.Fatalf("first claim: seen=%d claimed=%d err=%v, want 1/1", seen, claimed, err)
	}
	var oldTaskID string
	if err := pool.QueryRow(ctx, `
		SELECT task_id FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&oldTaskID); err != nil {
		t.Fatalf("map row: %v", err)
	}
	execOK(t, pool, `UPDATE tasks SET status = 'done', done_at = NOW() WHERE id = $1`, oldTaskID)

	// The card is back in Todo (the fake provider still lists it): intake
	// must treat it as new work, not as an already-claimed no-op.
	seen, claimed, err = claimReady(ctx, pool, prov, cfg)
	if err != nil || seen != 1 || claimed != 1 {
		t.Fatalf("reclaim: seen=%d claimed=%d err=%v, want 1/1", seen, claimed, err)
	}
	var newTaskID, status string
	if err := pool.QueryRow(ctx, `
		SELECT m.task_id, t.status
		FROM   ticket_issue_map m JOIN tasks t ON t.id = m.task_id
		WHERE  m.issue_id = $1`, iss.ID).Scan(&newTaskID, &status); err != nil {
		t.Fatalf("remapped task: %v", err)
	}
	if newTaskID == oldTaskID {
		t.Error("map row still points at the completed task; want a fresh task")
	}
	if status != "ready" {
		t.Errorf("new task status = %q, want ready", status)
	}
	var oldStatus string
	if err := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id = $1`, oldTaskID).Scan(&oldStatus); err != nil || oldStatus != "done" {
		t.Errorf("completed task status = %q (err=%v), want done (history preserved)", oldStatus, err)
	}
	var note string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = 'observation'
		ORDER BY created_at DESC LIMIT 1`, newTaskID).Scan(&note); err != nil {
		t.Fatalf("reclaim observation: %v", err)
	}
	if !strings.Contains(note, "re-entered the pipeline") || !strings.Contains(note, oldTaskID) {
		t.Errorf("observation %q must name the re-entry and the completed task", note)
	}

	// A third tick sees the fresh task as the live claim: no duplicate.
	seen, claimed, err = claimReady(ctx, pool, prov, cfg)
	if err != nil || seen != 1 || claimed != 0 {
		t.Fatalf("post-reclaim tick: seen=%d claimed=%d err=%v, want 1/0", seen, claimed, err)
	}
}

// TestClaimReady_ReclaimsNonLiveMappings pins the MAQ-358 fix: a Todo card
// whose mapped task is parked or terminal (not just done) was blocked by the
// single-owner map row forever. A card promoted back to Todo must re-enter
// intake as a fresh task; a mapping to a live task keeps the no-op.
func TestClaimReady_ReclaimsNonLiveMappings(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa"}

	for i, stale := range []string{"pending_approval", "failed"} {
		iss := seedIssue(50 + i)
		prov := &fakeTickets{todo: []Issue{iss}}

		seen, claimed, err := claimReady(ctx, pool, prov, cfg)
		if err != nil || seen != 1 || claimed != 1 {
			t.Fatalf("%s: first claim: seen=%d claimed=%d err=%v, want 1/1", stale, seen, claimed, err)
		}
		var oldTaskID string
		if err := pool.QueryRow(ctx, `
			SELECT task_id FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&oldTaskID); err != nil {
			t.Fatalf("%s: map row: %v", stale, err)
		}
		execOK(t, pool, `UPDATE tasks SET status = $2 WHERE id = $1`, oldTaskID, stale)

		// The board already recorded the old derived column (the exact drift
		// shape: sync has nothing left to push, so only intake can recover).
		execOK(t, pool, `
			UPDATE ticket_issue_map
			SET pending_state = 'Needs Human', last_synced_state = 'Needs Human'
			WHERE issue_id = $1`, iss.ID)

		// The human moved the card back to Todo after the task parked: the
		// provider's updatedAt is the board-move evidence the guard reads.
		iss.UpdatedAt = time.Now().Add(time.Minute)
		seen, claimed, err = claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
		if err != nil || seen != 1 || claimed != 1 {
			t.Fatalf("%s: reclaim: seen=%d claimed=%d err=%v, want 1/1", stale, seen, claimed, err)
		}
		var newTaskID, status, oldStatus, note string
		if err := pool.QueryRow(ctx, `
			SELECT m.task_id, t.status
			FROM   ticket_issue_map m JOIN tasks t ON t.id = m.task_id
			WHERE  m.issue_id = $1`, iss.ID).Scan(&newTaskID, &status); err != nil {
			t.Fatalf("%s: remapped task: %v", stale, err)
		}
		if newTaskID == oldTaskID {
			t.Errorf("%s: map row still points at the stale task; want a fresh task", stale)
		}
		if status != "ready" {
			t.Errorf("%s: new task status = %q, want ready", stale, status)
		}
		if err := pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id = $1`, oldTaskID).Scan(&oldStatus); err != nil || oldStatus != stale {
			t.Errorf("%s: old task status = %q (err=%v), want %q preserved", stale, oldStatus, err, stale)
		}
		if err := pool.QueryRow(ctx, `
			SELECT content FROM task_context
			WHERE task_id = $1 AND kind = 'observation'
			ORDER BY created_at DESC LIMIT 1`, newTaskID).Scan(&note); err != nil {
			t.Fatalf("%s: reclaim observation: %v", stale, err)
		}
		if !strings.Contains(note, "re-entered the pipeline") || !strings.Contains(note, stale) {
			t.Errorf("%s: observation %q must name the re-entry and the stale status", stale, note)
		}
	}

	// A timestamp-less pending_approval park is not Todo-is-intake: without
	// board-move evidence, reclaiming it on every tick would clone the
	// parked task (the refused-claim shape). It stays a single-owner no-op.
	parked := seedIssue(62)
	parkedProv := &fakeTickets{todo: []Issue{parked}}
	if _, claimed, err := claimReady(ctx, pool, parkedProv, cfg); err != nil || claimed != 1 {
		t.Fatalf("parked-no-timestamp: first claim: claimed=%d err=%v, want 1", claimed, err)
	}
	execOK(t, pool, `
		UPDATE tasks SET status = 'pending_approval'
		WHERE metadata->>'ticket_issue_id' = $1`, parked.ID)
	seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{parked}}, cfg)
	if err != nil || seen != 1 || claimed != 0 {
		t.Fatalf("parked-no-timestamp: second tick: seen=%d claimed=%d err=%v, want 1/0", seen, claimed, err)
	}
	var parkedTasks int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, parked.ID).Scan(&parkedTasks); err != nil || parkedTasks != 1 {
		t.Errorf("parked-no-timestamp: task rows = %d (err=%v), want exactly 1", parkedTasks, err)
	}

	// A failed mapping without a provider timestamp still keeps the
	// Todo-is-intake rule: unlike a park it is not a bridge-authored human
	// wait, and its old task already ran, so Todo means run it again.
	failedZero := seedIssue(63)
	failedZeroProv := &fakeTickets{todo: []Issue{failedZero}}
	if _, claimed, err := claimReady(ctx, pool, failedZeroProv, cfg); err != nil || claimed != 1 {
		t.Fatalf("failed-no-timestamp: first claim: claimed=%d err=%v, want 1", claimed, err)
	}
	execOK(t, pool, `
		UPDATE tasks SET status = 'failed'
		WHERE metadata->>'ticket_issue_id' = $1`, failedZero.ID)
	seen, claimed, err = claimReady(ctx, pool, &fakeTickets{todo: []Issue{failedZero}}, cfg)
	if err != nil || seen != 1 || claimed != 1 {
		t.Fatalf("failed-no-timestamp: second tick: seen=%d claimed=%d err=%v, want 1/1", seen, claimed, err)
	}

	// A stale timestamp is not a board move: the card simply has not been
	// mirrored since the task parked. Reclaiming here would duplicate work
	// on the next bridge tick, before sync has a chance to push Needs Human.
	lagging := seedIssue(61)
	laggingProv := &fakeTickets{todo: []Issue{lagging}}
	if _, claimed, err := claimReady(ctx, pool, laggingProv, cfg); err != nil || claimed != 1 {
		t.Fatalf("lagging: first claim: claimed=%d err=%v, want 1", claimed, err)
	}
	execOK(t, pool, `
		UPDATE tasks SET status = 'pending_approval'
		WHERE metadata->>'ticket_issue_id' = $1`, lagging.ID)
	lagging.UpdatedAt = time.Now().Add(-time.Hour)
	seen, claimed, err = claimReady(ctx, pool, &fakeTickets{todo: []Issue{lagging}}, cfg)
	if err != nil || seen != 1 || claimed != 0 {
		t.Fatalf("lagging: second tick: seen=%d claimed=%d err=%v, want 1/0", seen, claimed, err)
	}

	// A live mapping is still a single-owner no-op: the card may merely be
	// lagging one sync tick, and reclaiming it would duplicate active work.
	live := seedIssue(60)
	prov := &fakeTickets{todo: []Issue{live}}
	if _, claimed, err := claimReady(ctx, pool, prov, cfg); err != nil || claimed != 1 {
		t.Fatalf("live: first claim: claimed=%d err=%v, want 1", claimed, err)
	}
	execOK(t, pool, `
		UPDATE tasks SET status = 'review'
		WHERE metadata->>'ticket_issue_id' = $1`, live.ID)
	seen, claimed, err = claimReady(ctx, pool, prov, cfg)
	if err != nil || seen != 1 || claimed != 0 {
		t.Fatalf("live: second tick: seen=%d claimed=%d err=%v, want 1/0", seen, claimed, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, live.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("live: task rows = %d (err=%v), want exactly 1", n, err)
	}
}

// TestClaimReady_ReclaimsStrandedTodoCards pins the MAQ-380 bridge-stall
// class: a Todo card whose mapped task is non-live can never be rescued by
// sync when the map already mirrors that status (there is nothing left to
// push), and a stale provider updatedAt/status_since comparison (clock skew)
// must not keep it blocked forever. Intake recovers it either because sync is
// settled on the stale status or because the task has been non-live past the
// grace window.
func TestClaimReady_ReclaimsStrandedTodoCards(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa"}

	// claimParked seeds a fresh claim then parks it with the given map
	// bookkeeping and age. updatedAt is deliberately OLDER than status_since
	// (the clock-skew shape that defeated the timestamp-only guard).
	claimParked := func(n int, pending, last, ageSQL string) Issue {
		t.Helper()
		iss := seedIssue(n)
		prov := &fakeTickets{todo: []Issue{iss}}
		if seen, claimed, err := claimReady(ctx, pool, prov, cfg); err != nil || seen != 1 || claimed != 1 {
			t.Fatalf("%d: first claim: seen=%d claimed=%d err=%v, want 1/1", n, seen, claimed, err)
		}
		execOK(t, pool, `
			UPDATE tasks SET status = 'pending_approval'
			WHERE metadata->>'ticket_issue_id' = $1`, iss.ID)
		execOK(t, pool, `
			UPDATE tasks SET status_since = NOW() - $2::interval
			WHERE metadata->>'ticket_issue_id' = $1`, iss.ID, ageSQL)
		execOK(t, pool, `
			UPDATE ticket_issue_map
			SET pending_state = $2, last_synced_state = $3
			WHERE issue_id = $1`, iss.ID, pending, last)
		iss.UpdatedAt = time.Now().Add(-2 * time.Hour)
		return iss
	}

	t.Run("sync settled on Needs Human", func(t *testing.T) {
		iss := claimParked(70, ColNeedsHuman.String(), ColNeedsHuman.String(), "0 seconds")
		seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
		if err != nil || seen != 1 || claimed != 1 {
			t.Fatalf("seen=%d claimed=%d err=%v, want 1/1 (sync has nothing left to push)", seen, claimed, err)
		}
	})

	t.Run("aged past the reclaim grace", func(t *testing.T) {
		iss := claimParked(71, ColInReview.String(), ColInReview.String(), "1 hour")
		seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
		if err != nil || seen != 1 || claimed != 1 {
			t.Fatalf("seen=%d claimed=%d err=%v, want 1/1 (sync had ample time to move the card)", seen, claimed, err)
		}
	})

	t.Run("still inside the grace defers to sync", func(t *testing.T) {
		iss := claimParked(72, ColInReview.String(), ColInReview.String(), "0 seconds")
		seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
		if err != nil || seen != 1 || claimed != 0 {
			t.Fatalf("seen=%d claimed=%d err=%v, want 1/0 (card may simply be one sync tick behind)", seen, claimed, err)
		}
		var tasks int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM tasks WHERE metadata->>'ticket_issue_id' = $1`, iss.ID).Scan(&tasks); err != nil || tasks != 1 {
			t.Errorf("task rows = %d (err=%v), want 1 (no duplicate)", tasks, err)
		}
	})
}

// TestClaimReady_ReclaimsSettledInfraFailedMapping (MAQ-466 review): a failed
// infrastructure stop now derives Backlog, so once sync has mirrored that
// column the bridge recognizes the card as settled and can reclaim it. Before
// the stopReason-aware helper, reclaimSettled compared against Needs Human and
// this settled card looked unsynced forever.
func TestClaimReady_ReclaimsSettledInfraFailedMapping(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa"}
	iss := seedIssue(63)

	if _, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg); err != nil || claimed != 1 {
		t.Fatalf("first claim: claimed=%d err=%v, want 1/nil", claimed, err)
	}
	var oldTaskID string
	if err := pool.QueryRow(ctx, `
		SELECT task_id FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&oldTaskID); err != nil {
		t.Fatalf("map row: %v", err)
	}
	execOK(t, pool, `
		UPDATE tasks
		SET status = 'failed', metadata = '{"stop_reason":"infra","infra_cause":"egress_loss"}'
		WHERE id = $1
	`, oldTaskID)
	execOK(t, pool, `
		UPDATE ticket_issue_map
		SET pending_state = 'Backlog', last_synced_state = 'Backlog'
		WHERE issue_id = $1
	`, iss.ID)
	// Keep the provider timestamp before the task's status_since and inside
	// todoReclaimGrace, and make it non-zero: neither boardMoved nor aged nor
	// the failed-zero-timestamp escape may carry this reclaim. Only the
	// settled Backlog mapping can.
	iss.UpdatedAt = time.Now().Add(-time.Minute)

	seen, claimed, err := claimReady(ctx, pool, &fakeTickets{todo: []Issue{iss}}, cfg)
	if err != nil || seen != 1 || claimed != 1 {
		t.Fatalf("settled infra reclaim: seen=%d claimed=%d err=%v, want 1/1", seen, claimed, err)
	}
	var newTaskID string
	if err := pool.QueryRow(ctx, `
		SELECT task_id FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&newTaskID); err != nil {
		t.Fatalf("remapped task: %v", err)
	}
	if newTaskID == oldTaskID {
		t.Fatal("map row still points at the settled failed task; want a fresh intake row")
	}
}
