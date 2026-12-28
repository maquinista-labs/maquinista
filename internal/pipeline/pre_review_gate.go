package pipeline

// Pre-review compilation gate (MAQ-362). A branch that does not compile used
// to reach the reviewer and only fail much later in the merge queue's quality
// gate — burning review rounds and leg time (MAQ-87 round 2: "go build ./...
// does not compile"). The review sandbox is read-only and the reviewer's job
// is the diff; since MAQ-492 the guest does carry the proof toolchain, but
// this host gate is still what proves the compiled artifact BEFORE a reviewer
// leg is spawned:
//
//   - the task branch's fetched remote tip is materialized in the same
//     throwaway gate tree the merge gate uses (not the task worktree's dirty
//     checkout), and `go build ./...` + `go vet ./...` run per Go module
//     under the strict gateEnv — the module cache is warm (GO* is preserved;
//     only TMPDIR/GOTMPDIR are redirected);
//   - a deterministic compile/vet failure is a red tree: review → ready,
//     with the failing invocation and its first compiler lines attached as a
//     task observation. That re-dispatches the implementation WITHOUT
//     bumping review_rounds; no reviewer ever sees the tree. Repeated
//     failures park pending_approval at maxPreReviewGateFailures;
//   - infrastructure trouble (missing toolchain, timeout, failed git/fetch)
//     is NOT a code verdict: the task parks pending_approval with an infra
//     diagnosis instead of being sent back as if the branch were red.
//
// A green result is stamped as a task observation keyed by the gated SHA, so
// a spawn retry on the next dispatch tick does not recompile the same tree.
// Cost on this repo with a warm cache is typically 1–2 min for both legs
// (the merge gate documents ~60–90 s for the build leg alone); the hard
// ceiling is preReviewGateTimeout, after which the gate gives up as infra.

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/git"
)

const (
	// preReviewGateTimeout bounds build + vet for one candidate. Runaway
	// insurance, not a latency target: a timeout is infrastructure trouble
	// and never rejects the branch.
	preReviewGateTimeout = 10 * time.Minute
	// maxPreReviewGateFailures is the runaway guard for a tree the
	// implementor cannot make compile. Failures 1..N-1 flow review → ready
	// (fresh implementation, no review round spent); failure N parks
	// pending_approval instead of cycling forever.
	maxPreReviewGateFailures = 3
	// preReviewGatePassPrefix / preReviewGateRejectionPrefix /
	// preReviewGateInfraPrefix are the task_context ledger anchors. The pass
	// marker carries the gated SHA so the same tree is not recompiled on
	// every dispatch tick; the rejection counter is task-lifetime (the same
	// break recurring is not progress).
	preReviewGatePassPrefix      = "pre-review gate passed on "
	preReviewGateRejectionPrefix = "pre-review gate: "
	preReviewGateInfraPrefix     = "pre-review gate infra: "
	preReviewGateActor           = "pre-review-gate"
	// vetGateStep is the second leg's name in payloads and logs.
	vetGateStep = "vet"
)

// vetGateCmd is the vet command the pre-review gate runs per materialized
// module. A var so tests can substitute a missing/failing binary; production
// always uses the stock Go toolchain from PATH.
var vetGateCmd = []string{"go", "vet", "./..."}

// runPreReviewGate materializes ref in a throwaway gate tree and runs the
// build + vet legs over every Go module in it. Outcomes mirror runBuildGate:
// passed=true is a green tree (or a non-Go gate profile); passed=false with
// output is a deterministic branch failure; err is infrastructure trouble
// (missing toolchain, timeout, materialization/fetch failure) and must never
// be charged to the branch. step ∈ {build, vet} and gateCmd name the failing
// leg for the attached payload.
func runPreReviewGate(ctx context.Context, worktreeDir, ref string) (passed bool, step, gateCmd, output string, err error) {
	profile, repoRoot := gateProfileForWorktree(worktreeDir)
	if profile == GateProfileNone {
		log.Printf("pipeline: pre-review gate: repo %s gate profile %s (%s) — compile/vet legs skipped; review is the gate", repoRoot, GateProfileNone, ReposEnv)
		return true, "", "", "", nil
	}
	dir, cleanup, err := gateTree(worktreeDir, ref)
	if err != nil {
		return false, "", "", "", fmt.Errorf("pre-review gate: %w", err)
	}
	defer cleanup()
	mods, err := goModuleRoots(dir)
	if err != nil {
		return false, "", "", "", fmt.Errorf("pre-review gate: %w", err)
	}
	if len(mods) == 0 {
		// Non-Go branch: nothing to compile or vet — vacuous pass, loud like
		// the merge gate's equivalent path.
		log.Printf("pipeline: pre-review gate: no go.mod in %s — non-Go worktree passes vacuously; declare an explicit gate profile in %s when a real gate exists", dir, ReposEnv)
		return true, "", "", "", nil
	}

	gateCtx, cancel := context.WithTimeout(ctx, preReviewGateTimeout)
	defer cancel()
	for _, mod := range mods {
		for _, leg := range []struct {
			step string
			cmd  []string
		}{
			{buildGateStep, buildGateCmd},
			{vetGateStep, vetGateCmd},
		} {
			cmdStr := renderModuleCmd(mod, leg.cmd)
			ok, out, runErr := runInModule(gateCtx, dir, mod, preReviewGateTimeout, leg.cmd)
			if runErr != nil {
				return false, leg.step, cmdStr, out, fmt.Errorf("pre-review %s gate: %w", leg.step, runErr)
			}
			if ok {
				continue
			}
			if mod != "." {
				out = "in ./" + mod + ":\n" + out
			}
			return false, leg.step, cmdStr, trimLines(out, maxBuildErrLines), nil
		}
	}
	return true, "", "", "", nil
}

// preReviewGatePass gates every review candidate before the reviewer spawn
// pass runs. A candidate that passes (or already passed on the same SHA) is
// left in review for dispatchPass; a red tree is routed back to
// implementation; an infra failure parks without a code verdict.
func preReviewGatePass(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, reviewCandidatesSQL)
	if err != nil {
		return err
	}
	type cand struct{ taskID, worktree string }
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.taskID, &c.worktree); err != nil {
			rows.Close()
			return err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, c := range cands {
		if _, err := gateOneReviewCandidate(ctx, pool, c.taskID, c.worktree); err != nil {
			log.Printf("pipeline: pre-review gate %s: %v", c.taskID, err)
		}
	}
	return nil
}

// gateOneReviewCandidate returns true when the spawn pass may proceed. A
// non-git/missing worktree is skipped here (legacy/fixture paths; the spawn
// path reports that failure itself) so the gate cannot turn an unreadable
// worktree into a false compile verdict. A real git worktree that cannot
// resolve its branch/fetch its tip is infrastructure, not a skip.
func gateOneReviewCandidate(ctx context.Context, pool *pgxpool.Pool, taskID, worktree string) (bool, error) {
	if _, err := git.RepoRoot(worktree); err != nil {
		log.Printf("pipeline: pre-review gate %s: worktree %s is not a readable git checkout — gate skipped; the spawn path reports the artifact problem", taskID, worktree)
		return true, nil
	}
	branch, err := git.CurrentBranch(worktree)
	if err != nil {
		return false, recordPreReviewGateInfra(ctx, pool, taskID, "", "", fmt.Errorf("resolve task branch: %w", err))
	}
	// The pushed remote tip is the artifact under review (a guest leg pushes
	// while the host worktree can stay stale). Pin its SHA before gating so
	// the build result belongs to an immutable tree.
	sha, err := resolveRemoteTip(worktree, branch)
	if err != nil {
		return false, recordPreReviewGateInfra(ctx, pool, taskID, branch, "", fmt.Errorf("resolve branch tip: %w", err))
	}
	passed, err := preReviewGateAlreadyPassed(ctx, pool, taskID, sha)
	if err != nil {
		return false, fmt.Errorf("pass marker: %w", err)
	}
	if passed {
		return true, nil
	}

	start := time.Now()
	ok, step, gateCmd, output, gateErr := runPreReviewGate(ctx, worktree, sha)
	elapsed := time.Since(start).Round(time.Millisecond)
	if gateErr != nil {
		log.Printf("pipeline: pre-review gate %s: infrastructure failure after %s (not a code verdict): %v", taskID, elapsed, gateErr)
		return false, recordPreReviewGateInfra(ctx, pool, taskID, branch, sha, gateErr)
	}
	if !ok {
		log.Printf("pipeline: pre-review gate %s: %s leg failed on %s in %s — returning the branch to implementation", taskID, step, shortSHA(sha), elapsed)
		return false, recordPreReviewGateRejection(ctx, pool, taskID, branch, step, gateCmd, output)
	}
	log.Printf("pipeline: pre-review gate %s: build+vet passed on %s in %s (warm module cache)", taskID, shortSHA(sha), elapsed)
	return true, recordPreReviewGatePass(ctx, pool, taskID, branch, sha, elapsed)
}

func preReviewGateAlreadyPassed(ctx context.Context, pool *pgxpool.Pool, taskID, sha string) (bool, error) {
	var exists bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = 'observation'
			  AND content LIKE $2
		)
	`, taskID, preReviewGatePassPrefix+sha+"%").Scan(&exists)
	return exists, err
}

func recordPreReviewGatePass(ctx context.Context, pool *pgxpool.Pool, taskID, branch, sha string, elapsed time.Duration) error {
	_, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, $2, 'observation', $3
		WHERE NOT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = 'observation' AND content LIKE $4
		)
	`, taskID, preReviewGateActor,
		fmt.Sprintf("%s%s (branch %s; build+vet %s, warm cache)", preReviewGatePassPrefix, sha, branch, elapsed),
		preReviewGatePassPrefix+sha+"%")
	return err
}

// recordPreReviewGateRejection routes a deterministic red tree back to
// implementation. The transition is guarded on still being in review with no
// live reviewer (a concurrent dispatch winner must not be clobbered), writes
// the compiler output into the same task journal the implementor reads, and
// does NOT touch review_rounds. Repeated failures park at the cap.
func recordPreReviewGateRejection(ctx context.Context, pool *pgxpool.Pool, taskID, branch, step, gateCmd, output string) error {
	var prior int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'observation' AND content LIKE $2
	`, taskID, preReviewGateRejectionPrefix+"%").Scan(&prior); err != nil {
		return fmt.Errorf("count previous pre-review rejections: %w", err)
	}
	failures := prior + 1
	landed := "ready"
	if failures >= maxPreReviewGateFailures {
		landed = "pending_approval"
	}
	cause := "does not compile"
	if step == vetGateStep {
		cause = "reports vet findings"
	}
	observation := fmt.Sprintf("%s%s failed on branch %s — `%s` %s:\n%s",
		preReviewGateRejectionPrefix, step, branch, gateCmd, cause, output)

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("route pre-review rejection: %w", err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE tasks
		SET    status = $2, claimed_by = NULL, claimed_at = NULL,
		       owner_agent_id = NULL,
		       done_at = NULL, pr_state = NULL
		WHERE  id = $1 AND status = 'review'
		  AND NOT EXISTS (
		        SELECT 1 FROM agents a
		        WHERE a.task_id = tasks.id AND a.status <> 'dead' AND a.role = '`+reviewerRole+`')
	`, taskID, landed)
	if err != nil {
		return fmt.Errorf("route pre-review rejection: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// A reviewer appeared or a human moved the task: custody stays there.
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'observation', $3)
	`, taskID, preReviewGateActor, observation); err != nil {
		return fmt.Errorf("record pre-review rejection: %w", err)
	}
	if landed == "pending_approval" {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, $2, 'verdict', $3)
		`, taskID, preReviewGateActor,
			fmt.Sprintf("VERDICT: needs_human (pre-review %s gate failed %d times — the branch still does not build)", step, failures)); err != nil {
			return fmt.Errorf("record pre-review park verdict: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("route pre-review rejection: %w", err)
	}

	if landed == "pending_approval" {
		notifyTaskf(ctx, pool, taskID,
			"🆘 Gate failed — %s: the pre-review %s gate failed on branch %s for the %dth time — `%s` %s. Parked needs-human instead of cycling another implementation. Fix and re-push, then requeue.\nCompiler/vet output (first %d lines):\n%s",
			taskTitle(ctx, pool, taskID), step, branch, failures, gateCmd, cause, maxBuildErrLines, output)
		return nil
	}
	notifyTaskf(ctx, pool, taskID,
		"🔁 Sent back to the implementor — %s: the pre-review %s gate failed on branch %s — `%s` %s. Sent back to the implementor with the build output; no review round was consumed (attempt %d of %d). No action needed.\nCompiler/vet output (first %d lines):\n%s",
		taskTitle(ctx, pool, taskID), step, branch, gateCmd, cause, failures, maxPreReviewGateFailures, maxBuildErrLines, output)
	return nil
}

// recordPreReviewGateInfra reports an infrastructure failure without calling
// the branch red: the task parks pending_approval with a needs-human verdict
// that names the failure as infra. A broken host toolchain must never become
// a compile rejection or a fresh review round.
func recordPreReviewGateInfra(ctx context.Context, pool *pgxpool.Pool, taskID, branch, sha string, cause error) error {
	detail := fmt.Sprintf("%s%v", preReviewGateInfraPrefix, cause)
	if branch != "" || sha != "" {
		detail += fmt.Sprintf(" (branch %s, commit %s)", branch, shortSHA(sha))
	}
	detail += " — infrastructure failure, not a code rejection; no build/vet verdict was taken."

	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("record pre-review infra: %w", err)
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE tasks SET status = 'pending_approval'
		WHERE  id = $1 AND status = 'review'
		  AND NOT EXISTS (
		        SELECT 1 FROM agents a
		        WHERE a.task_id = tasks.id AND a.status <> 'dead' AND a.role = '`+reviewerRole+`')
	`, taskID)
	if err != nil {
		return fmt.Errorf("record pre-review infra: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'observation', $3)
	`, taskID, preReviewGateActor, detail); err != nil {
		return fmt.Errorf("record pre-review infra observation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, 'verdict', $3)
	`, taskID, preReviewGateActor,
		"VERDICT: needs_human (pre-review gate infrastructure failure — the branch was not rejected)"); err != nil {
		return fmt.Errorf("record pre-review infra verdict: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("record pre-review infra: %w", err)
	}
	notifyTaskf(ctx, pool, taskID,
		"🆘 Gate unavailable — %s: the pre-review compilation gate could not run — %v. This is infrastructure/toolchain trouble, NOT a code defect; the branch was not rejected. Parked needs-human. Fix the host toolchain/git state, then requeue.",
		taskTitle(ctx, pool, taskID), cause)
	return nil
}
