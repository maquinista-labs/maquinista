package pipeline

// Work-plane outbox drainer (MAQ-320). applyVerdict enqueues an open_pr
// intent in the SAME tx that lands a task in 'ready_to_merge'; this loop
// claims those intents and executes the owed side effect — open (or adopt)
// the PR — at-least-once and idempotently. A daemon crash mid-execution is
// self-healing: stale claims are reclaimable, and the drainer is
// adopt-first, so a retry never opens a second PR.
//
// Mirror of the relay loop (internal/relay): LISTEN task_outbox_new with a
// poll-interval fallback, batch claim, bounded concurrency.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
)

// OutboxKindOpenPr is the pipeline's own kind: the PR a task landing in
// 'ready_to_merge' owes.
const OutboxKindOpenPr = "open_pr"

// OutboxKindGuestOpenPr is the MAQ-303 guest completion channel's kind: a
// VM implementor asked the host (pr_create envelope, port 5005) to open its
// PR. Same side effect as open_pr, different stale-guard — the requesting
// agent still HOLDS the claim, so unlike the pipeline kind the task is not
// expected in 'ready_to_merge', and the record leg must NOT flip status
// (a claimed task surfacing as 'review' would let the dispatch pass mint a
// reviewer against a working implementor; the done envelope completes).
const OutboxKindGuestOpenPr = "guest_open_pr"

// OutboxConfig carries the drainer knobs. Zero values fall back to the
// defaults in DefaultOutboxConfig.
type OutboxConfig struct {
	// MaxAttempts caps how many times one intent may fail before the task
	// is parked pending_approval with the failure reason recorded in
	// task_context (the escape — no infinite retry loop).
	MaxAttempts int
	// PollInterval is the WaitForNotification timeout; a notification is
	// the fast path, the poll the fallback (and the post-restart catch-up).
	PollInterval time.Duration
	// StaleClaim is how long a 'running' claim may sit before another
	// drainer may reclaim it (daemon-restart self-heal). The window is
	// enforced by the claim SQL in db.ClaimOutboxIntents (10 minutes);
	// the field documents the contract.
	StaleClaim time.Duration
	// MaxConcurrent bounds how many intents run at once per drain round.
	MaxConcurrent int
}

// DefaultOutboxConfig is the frozen default set.
func DefaultOutboxConfig() OutboxConfig {
	return OutboxConfig{
		MaxAttempts:   5,
		PollInterval:  10 * time.Second,
		StaleClaim:    10 * time.Minute,
		MaxConcurrent: 4,
	}
}

// withDefaults fills zero knobs from DefaultOutboxConfig.
func (c OutboxConfig) withDefaults() OutboxConfig {
	d := DefaultOutboxConfig()
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = d.MaxAttempts
	}
	if c.PollInterval <= 0 {
		c.PollInterval = d.PollInterval
	}
	if c.StaleClaim <= 0 {
		c.StaleClaim = d.StaleClaim
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = d.MaxConcurrent
	}
	return c
}

// RunOutboxDrain starts the outbox drainer loop. It subscribes to NOTIFY
// task_outbox_new and, on each wake (or a PollInterval poll fallback),
// claims a batch of intents and executes them with bounded concurrency.
// The loop exits when ctx is cancelled.
func RunOutboxDrain(ctx context.Context, pool *pgxpool.Pool, g GhRunner, cfg OutboxConfig) error {
	cfg = cfg.withDefaults()

	sem := make(chan struct{}, cfg.MaxConcurrent)
	var wg sync.WaitGroup

	drainBatch := func(ctx context.Context) {
		intents, err := db.ClaimOutboxIntents(ctx, pool, cfg.MaxConcurrent)
		if err != nil {
			log.Printf("outbox drain: claim: %v", err)
			return
		}
		for _, intent := range intents {
			wg.Add(1)
			go func(it db.OutboxIntent) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if err := runIntent(ctx, pool, g, cfg, it); err != nil {
					log.Printf("outbox drain: intent %d (task %s, %s): %v",
						it.ID, it.TaskID, it.Kind, err)
				}
			}(intent)
		}
		wg.Wait()
	}

	return db.NotifyLoop{
		ConnConfig: pool.Config().ConnConfig,
		Channels:   []string{"task_outbox_new"},
		Poll:       cfg.PollInterval,
		Drain:      drainBatch,
	}.Run(ctx)
}

// runIntent executes one claimed intent. The stale-guard runs FIRST: a task
// that is gone, no longer ready_to_merge, or already carries a PR URL has
// nothing left to owe — the intent is completed (terminal) without side
// effects. Otherwise the PR is opened adopt-first on the task's branch,
// then recorded with SetPRUrl's exact guarded, state-aware semantics
// (replicated inline here because internal/tools/tasks imports this
// package — D3). Since MAQ-326 the parity is FULL — guarded UPDATE,
// exactly-once notify, and the status semantics (a task already in
// 'ready_to_merge' keeps it; see recordPRURL).
func runIntent(ctx context.Context, pool *pgxpool.Pool, g GhRunner, cfg OutboxConfig, intent db.OutboxIntent) error {
	switch intent.Kind {
	case OutboxKindOpenPr:
		return runOpenPRIntent(ctx, pool, g, cfg, intent)
	case OutboxKindGuestOpenPr:
		return runGuestOpenPRIntent(ctx, pool, g, cfg, intent)
	default:
		log.Printf("outbox drain: unknown kind %q on intent %d — completing", intent.Kind, intent.ID)
		return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
	}
}

// runGuestOpenPRIntent executes a guest_open_pr intent (MAQ-303): open (or
// adopt) the claiming guest agent's PR, record it guarded WITHOUT a status
// flip, notify, complete. Stale-guard: a task gone (deleted) or one that
// already records a PR owes nothing.
func runGuestOpenPRIntent(ctx context.Context, pool *pgxpool.Pool, g GhRunner, cfg OutboxConfig, intent db.OutboxIntent) error {
	// ── Stale-guard ────────────────────────────────────────────────
	var prURL, worktree, title string
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(pr_url, ''), COALESCE(worktree_path, ''), title
		FROM tasks WHERE id = $1`, intent.TaskID).
		Scan(&prURL, &worktree, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		// Task gone (deleted) — the obligation died with it.
		return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
	}
	if err != nil {
		return fmt.Errorf("stale-guard: %w", err)
	}
	if prURL != "" {
		// Already recorded (a previous attempt got the PR but died before
		// completing, or the done envelope carried the url first) — nothing
		// owed. Status is deliberately NOT part of this guard: the guest
		// may legitimately still hold the claim in any state.
		return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
	}

	// ── Execute: envelope options → resolve branch → adopt-first → create
	opts := db.ParseGuestPROptions(intent.Payload)
	if opts.Title != "" {
		title = opts.Title
	}
	// MAQ-318: the key rides along here too — a guest PR must be
	// key-matchable like any other, and a PR a guest (or a role) already
	// opened under the task's key is adopted instead of duplicated.
	key := taskIssueKey(ctx, pool, intent.TaskID)
	prURL, err = openPRForTask(ctx, g, intent.TaskID, worktree, title, key, opts.Body)
	if err != nil {
		return failIntent(ctx, pool, g, cfg, intent, err)
	}

	// ── Record the PR (guarded, no status flip — db.RecordGuestPRURL) ──
	fired, err := db.RecordGuestPRURL(ctx, pool, intent.TaskID, prURL)
	if err != nil {
		return failIntent(ctx, pool, g, cfg, intent, err)
	}
	if fired {
		NotifyTaskf(ctx, pool, intent.TaskID,
			"📤 PR opened — %s: guest agent opened it (vsock completion channel) — task completes when its done envelope lands.\n🔗 PR: %s",
			TaskTitle(ctx, pool, intent.TaskID), prURL)
	}
	return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
}

// runOpenPRIntent is the pipeline's own open_pr leg (MAQ-320), extracted
// verbatim under the kind switch — ready_to_merge tasks, review-flipping
// record, the works.
func runOpenPRIntent(ctx context.Context, pool *pgxpool.Pool, g GhRunner, cfg OutboxConfig, intent db.OutboxIntent) error {

	// ── Stale-guard ────────────────────────────────────────────────
	var status, prURL, worktree, title string
	err := pool.QueryRow(ctx, `
		SELECT status, COALESCE(pr_url, ''), COALESCE(worktree_path, ''), title
		FROM tasks WHERE id = $1`, intent.TaskID).
		Scan(&status, &prURL, &worktree, &title)
	if errors.Is(err, pgx.ErrNoRows) {
		// Task gone (deleted) — the obligation died with it.
		return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
	}
	if err != nil {
		return fmt.Errorf("stale-guard: %w", err)
	}
	if status != "ready_to_merge" || prURL != "" {
		// Already moved on, or a PR is already recorded (a previous
		// attempt got the PR but died before completing) — nothing owed.
		return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
	}

	// ── Execute: resolve branch → adopt-first → create ─────────────
	// MAQ-318: the ticket key rides along — adoption matches by key too, so
	// a PR a role opened from its own branch name is still the task's PR.
	key := taskIssueKey(ctx, pool, intent.TaskID)
	prURL, err = openPRForTask(ctx, g, intent.TaskID, worktree, title, key, "")
	if err != nil {
		// MAQ-367: an approved task whose branch carries NO delivered
		// artifact is not a mergeable round — the approval was a verdict on
		// work that never left the agent's tree (a first-token stall or a
		// lost guest filesystem is not a verdict). Retrying `gh pr create`
		// can never produce the artifact, so re-dispatch instead of burning
		// the intent's attempts and parking needs-human.
		if errors.Is(err, git.ErrNothingDelivered) {
			return redispatchUndelivered(ctx, pool, intent, err)
		}
		return failIntent(ctx, pool, g, cfg, intent, err)
	}

	// ── Record the PR (inline SetPRUrl replica — state-aware, see
	// recordPRURL — D3) ────────────────────────────────────────────
	if err := recordPRURL(ctx, pool, intent.TaskID, prURL); err != nil {
		return failIntent(ctx, pool, g, cfg, intent, err)
	}
	return db.CompleteOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
}

// openPRForTask resolves the task's branch and opens (or adopts) its PR.
// Adoption is two-step (MAQ-318): head-branch equality first — exact,
// deterministic — then the ticket key in title/body, so a PR a role opened
// from its own branch name (the healer's `maq293-orphan-sweep` against task
// branch `maq293`) is adopted instead of duplicated. Only when neither
// matches is a PR created. An empty worktree_path or a failed branch
// resolution is an execution failure — it flows through the attempts path,
// not the stale-guard.
// body overrides the standard PR body when non-empty (the MAQ-303 guest
// envelope may carry its own; empty falls back to the standard body).
func openPRForTask(ctx context.Context, g GhRunner, taskID, worktree, title, key, body string) (string, error) {
	return openOrAdoptPRForTask(ctx, g, taskID, worktree, title, key, body, true)
}

// adoptPRForTask is the heal-only sibling of openPRForTask (MAQ-485): it
// resolves the task branch and adopts an existing PR by head or ticket key,
// but NEVER creates one. A missing PR is a loud failure so the dispatch
// sweep can bound and park instead of minting a PR from a poisoned row whose
// branch may not be the intended artifact.
func adoptPRForTask(ctx context.Context, g GhRunner, taskID, worktree, title, key string) (string, error) {
	return openOrAdoptPRForTask(ctx, g, taskID, worktree, title, key, "", false)
}

func openOrAdoptPRForTask(ctx context.Context, g GhRunner, taskID, worktree, title, key, body string, create bool) (string, error) {
	if worktree == "" {
		return "", fmt.Errorf("task %s has no worktree_path", taskID)
	}
	branch, err := git.CurrentBranch(worktree)
	if err != nil {
		return "", fmt.Errorf("resolve branch for task %s: %w", taskID, err)
	}
	// MAQ-350: the same delivery gate set-pr applies at its verb boundary.
	// A PR for an empty/branchless artifact would buy a reviewer round on a
	// zero diff (or, for the guest kind, complete a task whose work never
	// left the VM), so the refusal happens BEFORE adopt/create: the intent
	// fails through the attempts path and the task never advances.
	if _, derr := git.CheckDelivery(worktree, branch, "origin/main"); derr != nil {
		return "", fmt.Errorf("delivery check for %s: %w", taskID, derr)
	}
	// Adopt-first: a retry must never open a second PR (D1 idempotency —
	// the branch is the deterministic key, there is no maq/<taskID>
	// branch convention).
	if url, err := g.PRExistsForHead(ctx, branch); err != nil {
		return "", fmt.Errorf("adopt PR for %s: %w", taskID, err)
	} else if url != "" {
		return requireValidPRURL(url)
	}
	// Key match (MAQ-318): the PR exists but lives on a foreign head. A gh
	// failure here is NOT fatal — the key leg is a widening net, and failing
	// the intent because the net tore would block the create fallback on a
	// task whose branch legitimately has no PR.
	if key != "" {
		if url, err := g.PROpenForKey(ctx, key); err != nil {
			log.Printf("outbox drain: key adopt for %s (%s): %v (falling through to create)", taskID, key, err)
		} else if url != "" {
			return requireValidPRURL(url)
		}
	}
	if !create {
		return "", fmt.Errorf("no open PR for task %s branch %s", taskID, branch)
	}
	// MAQ-363: the pipeline owns PR shape. The title is normalized to the
	// repo's sentence-case + [MAQ-n] convention, and the body is rendered
	// from the repo template (exactly `## What?` / `## Why?`, citing the
	// key) instead of the old improvised one-liner. A guest-supplied body is
	// kept when it already satisfies the contract; otherwise it is repaired.
	template := loadPRTemplate(worktree)
	res := LintPRHygiene(template, key, title, body, title)
	createTitle := res.Title
	if res.Unfixable != "" {
		if key != "" {
			return "", fmt.Errorf("create PR for %s: PR hygiene lint: %s", taskID, res.Unfixable)
		}
		// Keyless non-ticket task: still create a well-shaped body; there is
		// simply no MAQ-NN to cite.
		body = BuildPRBody(template, "", title, title)
	} else {
		body = res.Body
	}
	url, err := g.PRCreate(ctx, branch, createTitle, body)
	if err != nil {
		return "", fmt.Errorf("create PR for %s: %w", taskID, err)
	}
	if url == "" {
		return "", fmt.Errorf("create PR for %s: empty PR url", taskID)
	}
	return requireValidPRURL(url)
}

// requireValidPRURL refuses the poisoned-PR shape at the open/adopt seam
// (MAQ-485). A zero number is a broken gh response or adoption, never a real
// PR; recording it would poison every later dispatch tick.
func requireValidPRURL(url string) (string, error) {
	if _, err := prFromPullURL(url); err != nil {
		return "", fmt.Errorf("invalid PR url: %w", err)
	}
	return url, nil
}

// recordPRURL applies the PR URL to the task with the exact guarded,
// state-aware semantics of tasks.SetPRUrl's ready_to_merge arm (replicated
// inline — internal/tools/tasks imports this package, so importing it back
// would be a cycle): the guarded UPDATE only fires when something actually
// changes, the task KEEPS 'ready_to_merge' (the approval is banked — the
// merge enqueue pass picks the task up as soon as the URL stamps in, no
// reviewer round re-derives it), and the notify wording follows SetPRUrl's.
//
// The `status = 'ready_to_merge'` guard is load-bearing for the MAQ-367
// re-dispatch: runIntent's stale-guard normally proves the status before
// calling this, but a drainer that claimed the intent just before
// redispatchUndelivered flipped the task to 'ready' must not resurrect it
// as 'review' behind a fresh implementor's back. A raced write is a no-op,
// and the intent still completes (nothing owed).
func recordPRURL(ctx context.Context, pool *pgxpool.Pool, taskID, url string) error {
	var landedTitle string
	err := pool.QueryRow(ctx, `
		UPDATE tasks
		SET pr_url = $2, pr_state = 'open'
		WHERE id = $1
		  AND status = 'ready_to_merge'
		  AND (pr_url IS DISTINCT FROM $2
		       OR COALESCE(pr_state, '') IS DISTINCT FROM 'open')
		RETURNING title`, taskID, url).Scan(&landedTitle)
	if errors.Is(err, pgx.ErrNoRows) {
		// Guard found nothing to change: either the task already records the
		// URL (idempotent re-set — no-op, like SetPRUrl), it raced out of
		// ready_to_merge (redispatchUndelivered won), or it is gone.
		var exists bool
		if e := pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM tasks WHERE id = $1)`, taskID).Scan(&exists); e != nil {
			return fmt.Errorf("check task %s: %w", taskID, e)
		}
		if !exists {
			return fmt.Errorf("no task %q", taskID)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("record PR url for %s: %w", taskID, err)
	}
	NotifyTaskf(ctx, pool, taskID, "🔗 PR linked — %s: ready_to_merge kept (no review downgrade).\n🔗 PR: %s",
		TaskTitle(ctx, pool, taskID), url)
	return nil
}

// readyIntentBackfillPass is the dispatch-loop arm that enforces MAQ-320's
// invariant as a self-healing property (MAQ-326 finding B): every
// 'ready_to_merge' task must carry an open_pr intent row. Tasks that landed
// under a pre-MAQ-320 binary carry NO intent row — invisible to the
// drainer, skipped by the merge enqueue pass (no pr_url), and until now
// only detectable after the fact (the MAQ-318 belt's ⏳ note, the doctor
// sweep's heal card — both reactive). This arm mints the missing intent so
// the standard drain (adopt-first, attempt-capped, park-on-escape)
// discharges the obligation through exactly the machinery every other
// ready_to_merge task uses. Runs BEFORE the ready-no-pr belt so repair
// precedes the alert; the minted intent's created_at becomes the belt's
// stint anchor, so the healed attempt gets its own fresh window.
func readyIntentBackfillPass(ctx context.Context, pool *pgxpool.Pool) error {
	ghosts, err := db.ReadyToMergeWithoutIntent(ctx, pool)
	if err != nil {
		return err
	}
	for _, taskID := range ghosts {
		// One tx per mint: a poisoned ghost cannot block the others, and
		// EnqueueOutboxIntent's ON CONFLICT DO NOTHING makes a raced
		// applyVerdict enqueue (the producer side landing a fresh stint)
		// a no-op here.
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		if err := db.EnqueueOutboxIntent(ctx, tx, taskID, OutboxKindOpenPr); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		log.Printf("pipeline: ready-intent backfill: minted open_pr intent for ghost task %s", taskID)
	}
	return nil
}

// noArtifactLedgerPrefix is the task_context prefix redispatchUndelivered
// stamps. It doubles as the re-dispatch budget ledger: a task that keeps
// getting approved without a delivered artifact is not allowed to loop
// forever, so the cap below parks it needs-human (the same terminal escape
// every other pipeline retry arm has).
const noArtifactLedgerPrefix = "pipeline: no delivered artifact"

// noArtifactRedispatchCap bounds how many times one task may be sent back
// to implementation after an approve whose branch carried nothing. The
// first re-dispatch is the self-heal; repeated approvals of an empty tree
// are a reviewer/implementor defect and need a human.
const noArtifactRedispatchCap = 3

// redispatchUndelivered heals a ready_to_merge task whose open_pr intent
// failed the MAQ-350 delivery gate: the approval is banked, but the branch
// carries zero commits/files past origin/main, so no PR can ever be opened
// from it. Instead of failing the intent until the attempt cap parks the
// task, the state transition is ready_to_merge → ready — the same re-queue
// the task scheduler already understands — so a fresh implementor redoes
// the work and the normal review/verdict path re-derives the round.
//
// This is the MAQ-367 class fix ("a first-token stall is not a verdict:
// re-dispatch"). Three identical re-dispatches on one task mean the
// empty-artifact condition is not transient; the task then parks
// pending_approval with the delivery fact in its ledger.
func redispatchUndelivered(ctx context.Context, pool *pgxpool.Pool, intent db.OutboxIntent, cause error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("redispatch undelivered: begin: %w", err)
	}
	defer tx.Rollback(ctx)

	// completeNoOwed terminalises the intent inside the same transaction that
	// holds the task lock, then commits. The early-return branches change no
	// task state, but completing through the pool while this tx is open would
	// leave the transaction boundary ambiguous (and the FOR UPDATE lock held
	// while a second connection writes the intent).
	completeNoOwed := func() error {
		if err := db.CompleteOutboxIntent(ctx, tx, intent.ID, intent.TaskID); err != nil {
			return fmt.Errorf("redispatch undelivered: complete intent: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("redispatch undelivered: commit completion: %w", err)
		}
		return nil
	}

	var status, prURL string
	if err := tx.QueryRow(ctx, `
		SELECT status, COALESCE(pr_url, '') FROM tasks WHERE id = $1 FOR UPDATE
	`, intent.TaskID).Scan(&status, &prURL); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return completeNoOwed()
		}
		return fmt.Errorf("redispatch undelivered: load task: %w", err)
	}
	if status != "ready_to_merge" || prURL != "" {
		// Raced out of the stint (a human moved it, or another leg recorded
		// the PR) — nothing owed by this intent.
		return completeNoOwed()
	}

	var prior int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM task_context
		WHERE task_id = $1 AND kind = 'observation'
		  AND content LIKE $2
	`, intent.TaskID, noArtifactLedgerPrefix+"%").Scan(&prior); err != nil {
		return fmt.Errorf("redispatch undelivered: count: %w", err)
	}

	why := fmt.Sprintf("%s: %v — re-dispatching for a fresh implementation", noArtifactLedgerPrefix, cause)
	landed, ledgerKind := "ready", "observation"
	if prior >= noArtifactRedispatchCap {
		landed, ledgerKind = "pending_approval", "verdict"
		tag, err := tx.Exec(ctx, `
			UPDATE tasks SET status = 'pending_approval', claimed_by = NULL, claimed_at = NULL
			WHERE id = $1 AND status = 'ready_to_merge'
		`, intent.TaskID)
		if err != nil {
			return fmt.Errorf("redispatch undelivered: park: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return completeNoOwed()
		}
		why = fmt.Sprintf("VERDICT: request_changes — %s; %d re-dispatches already spent, parking needs-human", noArtifactLedgerPrefix, prior)
	} else {
		tag, err := tx.Exec(ctx, `
			UPDATE tasks
			SET    status = 'ready', claimed_by = NULL, claimed_at = NULL,
			       owner_agent_id = NULL,
			       done_at = NULL, pr_state = NULL
			WHERE  id = $1 AND status = 'ready_to_merge'
		`, intent.TaskID)
		if err != nil {
			return fmt.Errorf("redispatch undelivered: requeue: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return completeNoOwed()
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content)
		VALUES ($1, $2, $3)
	`, intent.TaskID, ledgerKind, why); err != nil {
		return fmt.Errorf("redispatch undelivered: ledger: %w", err)
	}
	if err := completeNoOwed(); err != nil {
		return err
	}

	if landed == "ready" {
		NotifyTaskf(ctx, pool, intent.TaskID,
			"🔁 Redispatch — %s: approval had no delivered artifact (%v) — sent back to implementation for a fresh attempt. No action needed.",
			TaskTitle(ctx, pool, intent.TaskID), cause)
	} else {
		NotifyTaskf(ctx, pool, intent.TaskID,
			"🆘 Needs human — %s: approved work repeatedly carried no delivered artifact (%v) — the machine gave up and is waiting for you.",
			TaskTitle(ctx, pool, intent.TaskID), cause)
	}
	return nil
}

// failIntent is the failure leg: re-park the intent with attempts+1, and
// once the attempt cap is spent, park the task pending_approval with the
// failure reason in task_context and terminalise the intent (the escape —
// a permanently failing gh never loops forever).
func failIntent(ctx context.Context, pool *pgxpool.Pool, _ GhRunner, cfg OutboxConfig, intent db.OutboxIntent, cause error) error {
	attempts, err := db.FailOutboxIntent(ctx, pool, intent.ID, intent.TaskID)
	if err != nil {
		return fmt.Errorf("fail intent %d: %w", intent.ID, err)
	}
	if attempts <= cfg.MaxAttempts {
		return nil // retry on a later drain round
	}

	// Escape: park the task + record the reason + terminalise the intent.
	// ParkEpisodeTx is guarded on the task still being 'ready_to_merge',
	// so a raced transition writes nothing. The intent terminalisation is
	// a guarded UPDATE here (not CompleteOutboxIntent — FailOutboxIntent
	// already moved the row out of 'running').
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin escape tx: %w", err)
	}
	defer tx.Rollback(ctx)
	why := fmt.Sprintf("outbox: open_pr failed after %d attempts: %v", attempts, cause)
	if err := ParkEpisodeTx(ctx, tx, intent.TaskID, "ready_to_merge", why); err != nil {
		return fmt.Errorf("park on escape: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE task_outbox SET status = 'done', done_at = now()
		WHERE id = $1 AND task_id = $2 AND status = 'pending'`,
		intent.ID, intent.TaskID); err != nil {
		return fmt.Errorf("terminalise intent %d: %w", intent.ID, err)
	}
	return tx.Commit(ctx)
}
