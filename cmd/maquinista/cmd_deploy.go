package main

// maquinista deploy — internalizes scripts/deploy-barceloneta.sh as a
// first-class verb (MAQ-23). Runs ON the runtime box: pull what playa
// pushed, build staged, migrate, swap the binary in runbook §9 order
// (stop → wait pgrep clear → cp → start), then a 30s health check that
// gates the exit code. The post-merge systemd path unit invokes it with
// --wait-idle (ADR-0024); --check-freshness is the hourly alarm.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/maquinista-labs/maquinista/internal/deploy"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/taskscheduler"
	"github.com/spf13/cobra"
)

const (
	// deployStagingName is where the fresh binary lands. Building staged
	// keeps the swap atomic-ish and honors §9: the running binary is
	// only replaced after the unit is stopped (no ETXTBSY, no half-old
	// process serving new requests).
	deployStagingName = ".maquinista.deploy-next"
	// deployWaitProc is the systemd ExecStart signature the swap waits
	// on (runbook §9: stop → wait `pgrep -f 'maquinista orchestrator
	// start'` clear → cp → start).
	deployWaitProc = "maquinista orchestrator start"
	// deployHealthWindow is the post-start journal observation period.
	deployHealthWindow = 30 * time.Second
	// deployWaitTimeout caps how long the swap waits for the old
	// orchestrator process to exit after `systemctl stop`.
	deployWaitTimeout = 60 * time.Second
)

var (
	deployDryRun         bool
	deployYes            bool
	deployCheckFreshness bool
	deployWaitIdle       bool
)

var deployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy this checkout to the runtime: pull, build, migrate, swap binary, health check",
	Long: `Ship already-merged main changes to this box's maquinista runtime
(internalizes scripts/deploy-barceloneta.sh).

Preflight (read-only):
  - resolves the runtime checkout: MAQUINISTA_DEPLOY_DIR > dir of this
    binary > ~/code/maquinista > cwd
  - refuses on branch != main, uncommitted changes, or unpushed commits
  - refuses from inside a box tmux pane without --yes (the restart kills
    panes — the r1-suicide class)
  - refuses while task-bound agents are mid-flight without --yes (swaps
    are only safe between rounds); --wait-idle waits for live agents AND
    the merge queue to drain, then re-checks immediately before the swap

--check-freshness compares the binary's embedded vcs.revision (the same
value 'go version -m' prints) with origin/main after a fetch, alarms on
divergence, and exits non-zero. That is the hourly guard; it never
deploys by itself.

Sequence: git pull --rebase origin main → make dashboard-check (refuse
stale embedded UI) → SKIP_DASHBOARD=1 make build-go
(staged) → staged binary ` + "`migrate`" + ` → systemctl stop → wait for the
orchestrator process to exit → cp into place → systemctl start → health
check (unit active + panic/fatal/ERROR journal scan over the first 30s)
that gates the exit code.`,
	RunE: runDeploy,
}

func init() {
	deployCmd.Flags().BoolVar(&deployDryRun, "dry-run", false, "print the plan and preflight result without touching the box")
	deployCmd.Flags().BoolVar(&deployYes, "yes", false, "override the self-deploy and workers-mid-flight guards")
	deployCmd.Flags().BoolVar(&deployCheckFreshness, "check-freshness", false, "compare the runtime binary's embedded VCS revision with origin/main; alarm + non-zero exit on divergence")
	deployCmd.Flags().BoolVar(&deployWaitIdle, "wait-idle", false, "wait for live task-bound agents and pending/merging queue entries to drain before deploying")
	rootCmd.AddCommand(deployCmd)
}

// deployCtx carries everything the plan/execute phases need.
type deployCtx struct {
	repoDir  string
	unit     string
	branch   string
	head     string
	waitIdle bool
}

func runDeploy(cmd *cobra.Command, args []string) error {
	repoDir, err := deployRepoDir()
	if err != nil {
		return err
	}
	// Load the repo's .env so DATABASE_URL is available for the
	// mid-flight workers check regardless of the caller's cwd. Existing
	// environment wins (godotenv never overrides).
	_ = godotenv.Load(filepath.Join(repoDir, ".env"))

	unit := os.Getenv("MAQUINISTA_DEPLOY_UNIT")
	if unit == "" {
		unit = "maquinista"
	}

	dc := &deployCtx{repoDir: repoDir, unit: unit, waitIdle: deployWaitIdle}

	// Freshness mode is read-only apart from a fetch: it never pulls, builds,
	// or restarts. It runs before branch/worker preflight so an hourly timer
	// works even if the checkout is on another branch (the alarm is the point).
	if deployCheckFreshness {
		return checkDeployFreshness(cmd.Context(), dc.repoDir)
	}

	// ---- preflight ---------------------------------------------------------

	// Guard 1: self-deploy from a box pane (r1-suicide class).
	if isBoxPane() && !deployYes {
		return fmt.Errorf("refusing: running inside tmux session %q — the restart would kill this pane mid-deploy; re-run with --yes to deploy anyway",
			orchestratorSessionName())
	}

	// Guard 2: git state. Deploy ships PUSHED main only.
	if err := dc.preflightGit(); err != nil {
		return err
	}

	// Guard 3: workers mid-flight. Restart kills every tmux pane,
	// decapitating task-bound agents mid-task. "Mid-flight" is the liveness
	// predicate (running/idle/working/spawning), never the uq slot
	// predicate — see liveWorkerAgents. --wait-idle turns the refusal
	// into a drain wait (the post-merge service uses this mode); --yes keeps
	// its explicit override meaning.
	if deployWaitIdle {
		if err := connectDB(); err != nil {
			if !deployYes {
				return fmt.Errorf("refusing: cannot wait for an idle pipeline (db: %v); fix DATABASE_URL or pass --yes", err)
			}
			fmt.Printf("WARN: db unreachable (%v) — cannot wait for idle, skipping the drain check (--yes)\n", err)
		} else if err := waitForDeployIdle(cmd.Context(), pool, deployIdleTimeout()); err != nil {
			return err
		}
	} else if err := connectDB(); err != nil {
		if !deployYes {
			return fmt.Errorf("refusing: cannot check workers mid-flight (db: %v); fix DATABASE_URL or pass --yes", err)
		}
		fmt.Printf("WARN: db unreachable (%v) — skipping workers check (--yes)\n", err)
	} else {
		workers, err := liveWorkerAgents(context.Background(), pool)
		if err != nil {
			if !deployYes {
				return fmt.Errorf("refusing: workers check failed: %w (pass --yes to deploy anyway)", err)
			}
			fmt.Printf("WARN: workers check failed (%v) — continuing (--yes)\n", err)
		} else if len(workers) > 0 && !deployYes {
			return fmt.Errorf("refusing: %d worker(s) mid-flight (%s) — a restart would kill them; retry between rounds or pass --yes",
				len(workers), strings.Join(workers, ", "))
		} else if len(workers) > 0 {
			fmt.Printf("WARN: deploying with %d worker(s) mid-flight (%s) (--yes)\n", len(workers), strings.Join(workers, ", "))
		}
	}

	// ---- plan ---------------------------------------------------------------

	dc.printPlan()

	if deployDryRun {
		fmt.Println("(dry-run) nothing touched")
		return nil
	}

	// ---- execute ------------------------------------------------------------

	return dc.execute()
}

// preflightGit verifies branch == main, a clean tree, and that local
// main has no unpushed commits (deploy = ship what was PUSHED).
func (dc *deployCtx) preflightGit() error {
	branch, err := git.CurrentBranch(dc.repoDir)
	if err != nil {
		return fmt.Errorf("current branch: %w", err)
	}
	dc.branch = branch
	if branch != "main" {
		return fmt.Errorf("refusing: deploy runs from main, current branch is %q (cd %s && git checkout main)", branch, dc.repoDir)
	}

	dirty, err := git.HasUncommittedChanges(dc.repoDir)
	if err != nil {
		return fmt.Errorf("uncommitted check: %w", err)
	}
	if dirty {
		return fmt.Errorf("refusing: %s has uncommitted changes — commit or stash first (git pull --rebase would fail midway)", dc.repoDir)
	}

	if out, err := runCapture("git", "-C", dc.repoDir, "fetch", "origin", "main"); err != nil {
		return fmt.Errorf("refusing: cannot verify local main == origin/main (fetch failed: %v)\n%s", err, out)
	}
	head, err := git.RevParse(dc.repoDir, "HEAD")
	if err != nil {
		return fmt.Errorf("rev-parse HEAD: %w", err)
	}
	dc.head = head
	origin, err := git.RevParse(dc.repoDir, "origin/main")
	if err != nil {
		return fmt.Errorf("rev-parse origin/main: %w", err)
	}
	if head != origin {
		// Being BEHIND origin/main is fine — the pull step fast-forwards.
		// Only local commits origin hasn't seen are a refusal.
		n, err := gitRevListCount(dc.repoDir, "origin/main..main")
		if err != nil {
			return fmt.Errorf("refusing: local main (%s) != origin/main (%s) and rev-list failed: %v", short7(head), short7(origin), err)
		}
		if n > 0 {
			return fmt.Errorf("refusing: local main has %d unpushed commit(s) — deploy ships pushed main only (git push origin main first)", n)
		}
	}
	return nil
}

// printPlan renders the deployment plan (also the --dry-run output).
func (dc *deployCtx) printPlan() {
	fmt.Println("==> deploy plan")
	fmt.Printf("    repo:  %s (branch %s @ %s)\n", dc.repoDir, dc.branch, short7(dc.head))
	fmt.Printf("    unit:  %s\n", dc.unit)
	if dc.waitIdle {
		fmt.Printf("    idle:  wait for live task-bound agents + pending/merging queue entries to drain (re-checked before the swap)\n")
	}
	fmt.Printf("    steps:\n")
	fmt.Printf("      1. git pull --rebase origin main\n")
	fmt.Printf("      2. make dashboard-check (refuse a stale embedded UI bundle)\n")
	fmt.Printf("      3. SKIP_DASHBOARD=1 make build-go (staged → %s)\n", deployStagingName)
	fmt.Printf("      4. %s migrate\n", deployStagingName)
	fmt.Printf("      5. sudo -n systemctl stop %s\n", dc.unit)
	fmt.Printf("      6. wait for %q processes to exit\n", deployWaitProc)
	fmt.Printf("      7. cp %s → %s\n", deployStagingName, dc.binaryPath())
	fmt.Printf("      8. sudo -n systemctl start %s\n", dc.unit)
	fmt.Printf("      9. health check: unit active + journal scan over first %s (gates exit code)\n", deployHealthWindow)
}

// execute runs the plan for real.
func (dc *deployCtx) execute() error {
	// 1. pull — fast-forward to what playa pushed.
	fmt.Printf("==> git pull --rebase origin main (was %s)\n", short7(dc.head))
	if out, err := runCaptureDir(dc.repoDir, "git", "pull", "--rebase", "origin", "main"); err != nil {
		return fmt.Errorf("pull --rebase: %w\n%s", err, out)
	}
	head, err := git.RevParse(dc.repoDir, "HEAD")
	if err != nil {
		return fmt.Errorf("rev-parse HEAD: %w", err)
	}
	commit, err := runCaptureDir(dc.repoDir, "git", "log", "-1", "--format=%s")
	if err != nil {
		commit = ""
	}
	fmt.Printf("==> now at %s %s\n", short7(head), strings.TrimSpace(commit))

	// 2. Dashboard bundle freshness — the embedded UI is whatever
	// standalone.tgz is committed. Never silently ship a bundle built from
	// different sources; the override is an explicit operator decision.
	if os.Getenv("MAQ_DEPLOY_ALLOW_STALE_DASHBOARD") == "1" {
		fmt.Println("==> WARN: MAQ_DEPLOY_ALLOW_STALE_DASHBOARD=1 — skipping dashboard freshness check")
	} else {
		fmt.Println("==> checking dashboard bundle freshness")
		if out, err := runCaptureDir(dc.repoDir, "make", "dashboard-check"); err != nil {
			return fmt.Errorf("dashboard bundle is stale — refusing to deploy: %w\n%s\nRepack with Node 22 (make dashboard-repack), commit standalone.tgz + maquinista-ui/SOURCE.sha, and deploy that commit. Explicit override: MAQ_DEPLOY_ALLOW_STALE_DASHBOARD=1", err, out)
		}
	}

	// 3. build staged (SKIP_DASHBOARD=1 — dashboard ships as standalone.tgz).
	staging := filepath.Join(dc.repoDir, deployStagingName)
	_ = os.Remove(staging)
	fmt.Println("==> building (SKIP_DASHBOARD=1 make build-go)")
	if out, err := dc.buildStaged(staging); err != nil {
		return fmt.Errorf("build: %w\n%s", err, out)
	}

	// 4. migrate — migrations only ever ADD files, so running the staged
	// binary before the swap is safe and idempotent.
	fmt.Println("==> migrating")
	if out, err := runCaptureDir(dc.repoDir, "./"+deployStagingName, "migrate"); err != nil {
		return fmt.Errorf("migrate: %w\n%s", err, out)
	}

	// 5–8. binary swap, runbook §9 order. The drain check ran before the
	// build, but a merge/task can start during a multi-minute build or gate:
	// re-check immediately before stopping the unit, the destructive step.
	if dc.waitIdle && pool != nil {
		workers, merges, err := deployIdleState(context.Background(), pool)
		if err != nil {
			return fmt.Errorf("re-checking idle before the swap: %w", err)
		}
		if len(workers) > 0 || merges > 0 {
			return fmt.Errorf("aborting swap — pipeline became busy during the build (%d live worker(s), %d merge(s) active); the deploy request is kept and will retry", len(workers), merges)
		}
	}
	fmt.Printf("==> swapping binary (stop → wait → cp → start)\n")
	startAt := time.Now()
	if out, err := runCapture("sudo", "-n", "systemctl", "stop", dc.unit); err != nil {
		return fmt.Errorf("stop %s: %w\n%s", dc.unit, err, out)
	}
	if err := waitOrchestratorExit(deployWaitTimeout); err != nil {
		// Best-effort: bring the unit back up on the old binary.
		_, _ = runCapture("sudo", "-n", "systemctl", "start", dc.unit)
		return fmt.Errorf("%w (attempted to restart %s on the old binary)", err, dc.unit)
	}
	if err := copyBinary(staging, dc.binaryPath()); err != nil {
		_, _ = runCapture("sudo", "-n", "systemctl", "start", dc.unit)
		return fmt.Errorf("swap: %w (attempted to restart %s on the old binary)", err, dc.unit)
	}
	if out, err := runCapture("sudo", "-n", "systemctl", "start", dc.unit); err != nil {
		return fmt.Errorf("start %s: %w\n%s", dc.unit, err, out)
	}
	_ = os.Remove(staging)

	// 9. health check — gates the exit code (criterion 1: exit 0 only on green).
	return dc.healthCheck(startAt, head)
}

// buildStaged runs SKIP_DASHBOARD=1 make build-go with the binary output
// redirected to `staging` (§9 keeps the running binary untouched until
// the swap). PATH is augmented with /usr/local/go/bin — go is not on the
// non-interactive ssh PATH on the box.
func (dc *deployCtx) buildStaged(staging string) (string, error) {
	cmd := exec.Command("make", "build-go", "BINARY="+staging)
	cmd.Dir = dc.repoDir
	cmd.Env = append(os.Environ(), "SKIP_DASHBOARD=1", "PATH="+augmentedPATH())
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// healthCheck watches the unit for deployHealthWindow: the unit must be
// active after the window and the journal since startAt must be free of
// panic/fatal/ERROR lines (the script's grep, now gating). Any failure
// is a non-zero exit for the verb.
func (dc *deployCtx) healthCheck(startAt time.Time, head string) error {
	fmt.Printf("==> health check: watching %s for %s\n", dc.unit, deployHealthWindow)

	if err := waitUnitActive(dc.unit, 15*time.Second); err != nil {
		dc.dumpJournal(startAt)
		return err
	}

	// Sleep out the observation window (measured from the restart).
	if d := time.Until(startAt.Add(deployHealthWindow)); d > 0 {
		time.Sleep(d)
	}

	if err := exec.Command("systemctl", "is-active", "--quiet", dc.unit).Run(); err != nil {
		dc.dumpJournal(startAt)
		return fmt.Errorf("%s is not active %s after restart", dc.unit, deployHealthWindow)
	}

	lines, err := journalErrorLines(dc.unit, startAt)
	if err != nil {
		return fmt.Errorf("journal scan failed: %w", err)
	}
	if len(lines) > 0 {
		fmt.Printf("FAIL: error lines in the first %s of journal:\n", deployHealthWindow)
		for i, ln := range lines {
			if i >= 10 {
				fmt.Printf("  ... and %d more\n", len(lines)-10)
				break
			}
			fmt.Printf("  %s\n", ln)
		}
		return fmt.Errorf("health check failed: %d error line(s) in journal since restart", len(lines))
	}

	fmt.Printf("==> OK: %s active, deployed %s. Agents are reconciled from the DB on start.\n", dc.unit, short7(head))
	return nil
}

func (dc *deployCtx) dumpJournal(since time.Time) {
	out, err := runCapture("journalctl", "-u", dc.unit, "--since", fmt.Sprintf("@%d", since.Unix()), "--no-pager")
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	tail := lines
	if len(tail) > 30 {
		tail = tail[len(tail)-30:]
	}
	fmt.Println("recent logs:")
	for _, ln := range tail {
		fmt.Printf("  %s\n", ln)
	}
}

func (dc *deployCtx) binaryPath() string {
	return filepath.Join(dc.repoDir, "maquinista")
}

// ---- preflight helpers -----------------------------------------------------

// deployRepoDir resolves the runtime checkout this verb deploys. The
// resolution lives in internal/deploy so the pipeline's post-merge request
// and the verb agree on what "the runtime checkout" means.
func deployRepoDir() (string, error) {
	return deploy.ResolveRepoDir()
}

// isRuntimeRepo reports whether dir looks like the maquinista checkout.
func isRuntimeRepo(dir string) bool {
	return deploy.IsRuntimeRepo(dir)
}

// isBoxPane reports whether this process runs inside a tmux pane of the
// orchestrator session — a restart would kill the caller mid-deploy.
// Unknown tmux state counts as box pane (conservative).
func isBoxPane() bool {
	if os.Getenv("TMUX") == "" {
		return false
	}
	name, err := currentTmuxSession()
	if err != nil {
		return true // inside tmux but can't tell which session — assume the worst
	}
	return name == orchestratorSessionName()
}

func currentTmuxSession() (string, error) {
	out, err := exec.Command("tmux", "display-message", "-p", "#S").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func orchestratorSessionName() string {
	if s := strings.TrimSpace(os.Getenv("TMUX_SESSION_NAME")); s != "" {
		return s
	}
	return "maquinista"
}

// liveWorkerAgents returns agent ids whose pane a restart would decapitate:
// task-bound AND actually live. The liveness predicate is
// taskscheduler.LiveAgentStatusSQL(), NOT the uq_agents_task_live uniqueness
// predicate (`status != 'dead'`): parked rows ('stopped'/'archived') still
// hold the uq slot for claim purposes, but their pane is already gone — the
// taskscheduler releases them on re-claim. Counting them here wedged the
// deploy gate on zombie rows while the pipeline was in fact empty (993
// consecutive "waiting for pipeline idle" polls, every merge of the day
// queued behind it).
func liveWorkerAgents(ctx context.Context, p *pgxpool.Pool) ([]string, error) {
	rows, err := p.Query(ctx, `SELECT id FROM agents WHERE task_id IS NOT NULL AND status IN (`+taskscheduler.LiveAgentStatusSQL()+`) ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ---- post-merge drain + freshness -----------------------------------------

const (
	// deployIdlePoll is how often --wait-idle re-reads the pipeline state.
	deployIdlePoll = 10 * time.Second
	// defaultDeployIdleTimeout bounds the drain wait. A request that cannot
	// find an idle window fails (and the systemd service retries with backoff)
	// rather than restarting under a live task.
	defaultDeployIdleTimeout = 6 * time.Hour
)

// deployIdleTimeout is MAQUINISTA_DEPLOY_WAIT_TIMEOUT, default 6h.
func deployIdleTimeout() time.Duration {
	v := strings.TrimSpace(os.Getenv("MAQUINISTA_DEPLOY_WAIT_TIMEOUT"))
	if v == "" {
		return defaultDeployIdleTimeout
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("deploy: invalid MAQUINISTA_DEPLOY_WAIT_TIMEOUT %q — using %s", v, defaultDeployIdleTimeout)
		return defaultDeployIdleTimeout
	}
	return d
}

// deployIdleState returns the two facts that make a restart unsafe: live
// task-bound workers and merge_queue entries the executor still owns. The
// pending/merging states are exactly the queue's "in flight" set.
func deployIdleState(ctx context.Context, p *pgxpool.Pool) (workers []string, merges int, err error) {
	workers, err = liveWorkerAgents(ctx, p)
	if err != nil {
		return nil, 0, fmt.Errorf("workers check: %w", err)
	}
	if err := p.QueryRow(ctx, `SELECT count(*) FROM merge_queue WHERE status IN ('pending','merging')`).Scan(&merges); err != nil {
		return nil, 0, fmt.Errorf("merge queue check: %w", err)
	}
	return workers, merges, nil
}

// waitForDeployIdle blocks until no task-bound worker is live and no merge
// entry is pending/merging, or until timeout. It is the post-merge service's
// "wait for the queue to empty" arm: the request stays on disk during the
// wait, so a failed deploy is retried instead of silently lost.
func waitForDeployIdle(ctx context.Context, p *pgxpool.Pool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	lastLog := time.Time{}
	for {
		workers, merges, err := deployIdleState(ctx, p)
		if err != nil {
			return fmt.Errorf("refusing: cannot verify pipeline idle: %w", err)
		}
		if len(workers) == 0 && merges == 0 {
			if !lastLog.IsZero() {
				fmt.Println("==> pipeline idle — proceeding with deploy")
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("refusing: pipeline did not go idle within %s (%d live worker(s), %d active merge(s)) — keeping the deploy request for a later retry",
				timeout, len(workers), merges)
		}
		if lastLog.IsZero() || time.Since(lastLog) >= 30*time.Second {
			fmt.Printf("==> waiting for pipeline idle: %d live worker(s), %d active merge(s)\n", len(workers), merges)
			lastLog = time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(deployIdlePoll):
		}
	}
}

// checkDeployFreshness is the hourly guard: after a fetch, the binary's
// embedded VCS revision must equal origin/main. Divergence is an ALARM (the
// Pipeline topic + journal + non-zero exit), never a silent log line. The
// revision comes from the same build info `go version -m` prints.
func checkDeployFreshness(ctx context.Context, repoDir string) error {
	want, err := fetchAndResolveOriginMain(repoDir)
	if err != nil {
		msg := fmt.Sprintf("deploy freshness: cannot resolve origin/main in %s: %v", repoDir, err)
		alertDeployFreshness(ctx, msg)
		return fmt.Errorf("%s", msg)
	}
	binary := filepath.Join(repoDir, "maquinista")
	got, err := deploy.BinaryRevision(binary)
	if err != nil {
		msg := fmt.Sprintf("deploy freshness: cannot read the runtime binary's revision (%s): %v", binary, err)
		alertDeployFreshness(ctx, msg)
		return fmt.Errorf("%s", msg)
	}
	if got == want {
		fmt.Printf("==> deploy freshness OK: binary %s == origin/main\n", short7(got))
		return nil
	}
	msg := fmt.Sprintf("deploy freshness: runtime binary is %s but origin/main is %s — the post-merge deploy did not land. Inspect maquinista-deploy.service / .deploy-requests.", short7(got), short7(want))
	alertDeployFreshness(ctx, msg)
	return fmt.Errorf("%s", msg)
}

func fetchAndResolveOriginMain(repoDir string) (string, error) {
	if out, err := runCaptureDir(repoDir, "git", "fetch", "origin", "main"); err != nil {
		return "", fmt.Errorf("fetch: %w (%s)", err, strings.TrimSpace(out))
	}
	return git.RevParse(repoDir, "origin/main")
}

// alertDeployFreshness makes the divergence visible on both surfaces the
// operator watches: the Pipeline topic (via the stock notifier path) and the
// systemd journal. A DB failure must not turn the alarm into silence — the
// journal line is always written first.
func alertDeployFreshness(ctx context.Context, msg string) {
	log.Printf("deploy: FRESHNESS ALERT: %s", msg)
	if err := connectDB(); err != nil {
		log.Printf("deploy: freshness alarm could not reach the DB (Pipeline topic): %v", err)
		return
	}
	if pool == nil {
		return
	}
	pipeline.Notifyf(ctx, pool, "🚨 %s", msg)
}

// ---- swap helpers ----------------------------------------------------------

// waitOrchestratorExit polls pgrep until no `maquinista orchestrator
// start` process remains (§9 binary-swap order). pgrep exit 1 = none.
func waitOrchestratorExit(timeout time.Duration) error {
	return waitProcsGone("pgrep", []string{"-f", deployWaitProc}, time.Second, timeout)
}

func waitProcsGone(bin string, args []string, interval, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := exec.Command(bin, args...).Run()
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				return nil // no matching process — clear to swap
			}
			return fmt.Errorf("pgrep: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout: %q processes still running after %s", deployWaitProc, timeout)
		}
		time.Sleep(interval)
	}
}

func copyBinary(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".deploy-tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst) // same dir → atomic replace
}

// ---- health helpers --------------------------------------------------------

// journalErrRe mirrors the deploy script's `grep -iE "panic|fatal|ERROR"`.
var journalErrRe = regexp.MustCompile(`(?i)panic|fatal|error`)

// journalErrorLines returns journal lines for `unit` since `since` that
// look like panics/fatals/errors.
func journalErrorLines(unit string, since time.Time) ([]string, error) {
	out, err := runCapture("journalctl", "-u", unit, "--since", fmt.Sprintf("@%d", since.Unix()), "--no-pager")
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, ln := range strings.Split(out, "\n") {
		if journalErrRe.MatchString(ln) {
			lines = append(lines, ln)
		}
	}
	return lines, nil
}

func waitUnitActive(unit string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if exec.Command("systemctl", "is-active", "--quiet", unit).Run() == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s not active within %s after restart", unit, timeout)
		}
		time.Sleep(time.Second)
	}
}

// ---- small exec helpers ----------------------------------------------------

// augmentedPATH keeps go reachable in non-interactive ssh / cron contexts
// (go lives in /usr/local/go/bin on the box and is NOT on the default
// non-interactive PATH).
func augmentedPATH() string {
	path := os.Getenv("PATH")
	for _, want := range []string{"/usr/local/go/bin", "/usr/local/bin", "/usr/bin", "/bin"} {
		if !strings.Contains(path, want+":") && !strings.HasSuffix(path, want) {
			path = want + ":" + path
		}
	}
	return path
}

func runCapture(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

func runCaptureDir(dir string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// gitRevListCount counts commits in `spec` (e.g. origin/main..main).
func gitRevListCount(repoDir, spec string) (int, error) {
	out, err := runCapture("git", "-C", repoDir, "rev-list", "--count", spec)
	if err != nil {
		return 0, err
	}
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d", &n); err != nil {
		return 0, fmt.Errorf("parsing rev-list output %q: %w", out, err)
	}
	return n, nil
}

func short7(rev string) string {
	if len(rev) > 7 {
		return rev[:7]
	}
	return rev
}
