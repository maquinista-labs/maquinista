package pipeline

// ADR-0016 R-07 dogfood pilot, encoded as an executable end-to-end test.
//
// The pilot's claim is the whole chain, not one helper: a foreign-repo
// ticket (repo:<slug> label) is claimed through the real intake path,
// provisions the foreign repo's sibling worktree, receives an
// implementation commit pushed to that repo's remote, gets a PR recorded,
// survives the merge queue's repo-mismatch guard, and merges unattended in
// gh mode — ending with exactly one task_run_logs row at the guarded done
// transition. The back-compat leg is the same chain for a label-free
// ticket: it must keep using the deployment repo, byte-identical to the
// pre-ADR behavior, even when a populated registry is present.
//
// GitHub is faked at the GhRunner seam (the same boundary every merge test
// uses); git remotes are real local bare repos, so claim → worktree →
// commit/push → rebase/push → cleanup run the actual machinery. This is the
// repeatable proof MAQ-70 asks for. The live arapuka leg is an operator
// action on the real deployment; the test pins the behavior it depends on.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// pilotRepo builds a bare origin plus an admin clone with a main branch and
// a pushed initial commit — enough for a ticket's sibling worktree to branch
// from origin/main and for the merge legs to fetch/push. ownerRepo (e.g.
// "acme/arapuka") becomes both the bare remote's relative path and the
// parseable origin URL, so the R-05 identity guard runs for real instead of
// being skipped as an unreadable local path.
func pilotRepo(t *testing.T, ownerRepo string) string {
	t.Helper()
	base := t.TempDir()
	origin := filepath.Join(base, filepath.FromSlash(ownerRepo))
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "init", "--bare", ".")
	gitRun(t, root, "init")
	gitRun(t, root, "config", "user.email", "pilot@test")
	gitRun(t, root, "config", "user.name", "pilot")
	gitRun(t, root, "checkout", "-B", "main")
	gitCommitFile(t, root, "README.md", "# "+ownerRepo+"\n")
	// A relative URL resolves from the admin clone AND from its sibling
	// worktree to the same bare repo, while staying parseable as owner/repo.
	gitRun(t, root, "remote", "add", "origin", "../"+ownerRepo)
	gitRun(t, root, "push", "origin", "main")
	gitRun(t, root, "remote", "set-head", "origin", "main")
	return root
}

// pilotLeg drives one ticket through claim, implementation, PR recording and
// an unattended gh-mode merge, then asserts the run-log row captured at the
// guarded done transition. expectedRepoRoot is the repo the sibling worktree
// must belong to (foreign for repo:<slug>, deployment for label-free).
func pilotLeg(t *testing.T, pool *pgxpool.Pool, n int, labels []string, registry, deploymentRoot, expectedRepoRoot, wantRepoSlug, prURL string) {
	t.Helper()
	ctx := context.Background()
	t.Setenv(ReposEnv, registry)

	iss := seedIssue(n)
	iss.Labels = labels
	cfg := TicketsConfig{TeamID: "team-maq", Project: "brisa", Repo: deploymentRoot}
	prov := &fakeTickets{
		todo: []Issue{iss},
		cols: map[Column]string{ColDone: "col-done"},
	}

	// 1. Claim through the real intake path.
	seen, claimed, err := claimReady(ctx, pool, prov, cfg)
	if err != nil || seen != 1 || claimed != 1 {
		t.Fatalf("claimReady: seen=%d claimed=%d err=%v, want 1/1", seen, claimed, err)
	}

	var taskID, worktree string
	if err := pool.QueryRow(ctx, `
		SELECT id, COALESCE(worktree_path, '')
		FROM   tasks
		WHERE  metadata->>'ticket_issue_id' = $1`, iss.ID,
	).Scan(&taskID, &worktree); err != nil {
		t.Fatalf("task row: %v", err)
	}
	slug := SlugFromKey(iss.Key)
	wantWT := SiblingDir(expectedRepoRoot, slug)
	if worktree != wantWT {
		t.Fatalf("worktree = %q, want sibling of the task repo %q", worktree, wantWT)
	}
	t.Cleanup(func() {
		// Best effort if the merge never reached its cleanup step. The happy
		// path removes the worktree/branch itself.
		_ = gitRunCleanup(expectedRepoRoot, "worktree", "remove", "--force", wantWT)
		_ = gitRunCleanup(expectedRepoRoot, "branch", "-D", slug)
	})

	branch := gitRun(t, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	if branch != slug {
		t.Fatalf("branch = %q, want %q", branch, slug)
	}

	// 2. Implementation in the task worktree, pushed to the task repo's remote.
	gitCommitFile(t, worktree, "pilot/"+slug+".md", "# pilot deliverable\n")
	gitRun(t, worktree, "push", "origin", branch)

	// 3. Record the PR the agent opened, plus the review verdict that makes
	// the task mergeable. The origin URL parses as the same owner/repo as the
	// PR, so the R-05 guard compares identities and takes the normal path.
	execOK(t, pool, `
		UPDATE tasks SET status = 'ready_to_merge', pr_url = $2, pr_state = 'open'
		WHERE id = $1`, taskID, prURL)
	execOK(t, pool, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, 'reviewer-pilot', 'verdict', 'VERDICT: approve')`, taskID)

	// 4. Unattended merge: enqueue pass + drain pass, no approve verb, no
	// human leg. gh is fake at its seam; everything else is real.
	gh := &fakeGh{checks: ChecksGreen}
	mcfg := MergeConfig{Mode: MergeModeGH, AutoMerge: true, Gh: gh}
	if enqueued, err := RunMergeEnqueuePass(ctx, pool, mcfg); err != nil || enqueued != 1 {
		t.Fatalf("merge enqueue: enqueued=%d err=%v, want 1", enqueued, err)
	}
	if processed, err := RunMergeDrainPass(ctx, pool, mcfg, prov, "team-maq"); err != nil || !processed {
		t.Fatalf("merge drain: processed=%v err=%v, want true", processed, err)
	}
	if gh.mergeCalls != 1 {
		t.Fatalf("squash-merge calls = %d, want 1 (unattended merge)", gh.mergeCalls)
	}

	if status, prState := taskRow(t, pool, taskID); status != "done" || prState != "merged" {
		t.Fatalf("task = %s/%s, want done/merged", status, prState)
	}

	// 5. The run-log row is the evidence leg (ADR-0016 R-08; MAQ-70 AC3):
	// exactly one row, captured by the guarded done transition, carrying the
	// merged branch, the target PR URL and the review timeline.
	if n := runLogCount(t, pool, taskID); n != 1 {
		t.Fatalf("run-log rows = %d, want 1", n)
	}
	r, err := db.RunLogForTask(pool, taskID)
	if err != nil || r == nil {
		t.Fatalf("RunLogForTask: %v (row %v)", err, r)
	}
	if r.Branch != branch {
		t.Errorf("run-log branch = %q, want %q", r.Branch, branch)
	}
	if r.PRURL != prURL {
		t.Errorf("run-log PR = %q, want %q", r.PRURL, prURL)
	}
	if r.RepoSlug != wantRepoSlug {
		t.Errorf("run-log repo = %q, want %q", r.RepoSlug, wantRepoSlug)
	}
	if !strings.Contains(r.Verdict, "approve") {
		t.Errorf("run-log verdict = %q, want the approve timeline", r.Verdict)
	}
	if !strings.Contains(r.Body, prURL) || !strings.Contains(r.Body, branch) {
		t.Errorf("run-log body missing PR/branch:\n%s", r.Body)
	}

	// No workaround/park survived the leg: the queue entry is merged and the
	// task never needed pending_approval.
	var parked int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'observation'
		  AND content ILIKE '%pending_approval%'`, taskID).Scan(&parked); err != nil {
		t.Fatalf("park observation count: %v", err)
	}
	if parked != 0 {
		t.Errorf("task recorded %d pending_approval workaround observations, want 0", parked)
	}
}

// gitRunCleanup is the best-effort, non-fatal sibling of gitRun for test
// cleanup after a failed leg.
func gitRunCleanup(dir string, args ...string) error {
	return exec.Command("git", append([]string{"-C", dir}, args...)...).Run()
}

func TestPilot_ForeignRepoTicketEndToEndUnattended(t *testing.T) {
	pool := testPool(t)
	foreignRoot := pilotRepo(t, "acme/arapuka")
	deploymentRoot := pilotRepo(t, "maquinista-labs/maquinista")
	registry := fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, foreignRoot)

	pilotLeg(t, pool, 70,
		[]string{PipelineLabelName, "repo:arapuka"},
		registry, deploymentRoot, foreignRoot, "acme/arapuka",
		"https://github.com/acme/arapuka/pull/70")
}

// Back-compat leg (MAQ-70 AC2): a label-free ticket behaves exactly like
// today even when the deployment carries a populated registry. Same chain,
// same run-log capture, deployment sibling instead of the foreign one.
func TestPilot_LabelFreeTicketBackCompat(t *testing.T) {
	pool := testPool(t)
	foreignRoot := pilotRepo(t, "acme/arapuka")
	deploymentRoot := pilotRepo(t, "maquinista-labs/maquinista")
	// The registry is populated and valid: ignoring it for label-free tickets
	// must be by construction, not because it is empty.
	registry := fmt.Sprintf(`{"arapuka":{"path":%q,"gate":"none"}}`, foreignRoot)

	pilotLeg(t, pool, 71,
		[]string{PipelineLabelName},
		registry, deploymentRoot, deploymentRoot, "maquinista-labs/maquinista",
		"https://github.com/maquinista-labs/maquinista/pull/71")
}
