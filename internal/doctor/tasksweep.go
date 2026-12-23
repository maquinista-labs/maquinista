// State-vs-artifact sweep (MAQ-321): tasks whose STATE promises an
// artifact that does not exist, and which no pipeline leg can therefore
// ever advance. Two classes:
//
//   - NOPR — `ready_to_merge` with pr_url NULL. The merge enqueue pass
//     (RunMergeEnqueuePass) requires pr_url AND worktree_path, so it
//     passes such tasks over with zero log every tick: the board keeps
//     counting "Ready to Merge" while merge_queue has no row. The
//     08/12 G-2 evidence: MAQ-319 sat in exactly this shape for ~1h and
//     was found only by manual psql.
//
//   - stalled-without-artifact — pipeline task in `review` /
//     `pending_approval` with pr_url NULL and no live agents row. A state
//     that expects a PR nothing is producing: the dispatch pass spawns
//     reviewers only for `review` tasks WITH a worktree, `pending_approval`
//     is watched by no leg at all, and pr_url never materializes on its
//     own. Non-pipeline tasks parked in review via MarkReview are the
//     DESIGNED PR-less exception ("awaiting human review outside a PR")
//     and are excluded by the ticket-mapping filter — carding them was the
//     false-positive shape behind the 07/12 doctor storm, and this sweep
//     does not get to re-import it.
//
// Cards reuse the ADR-0017 plumbing: one open card per (kind, task id)
// — the partial unique index IS the dedup — a Pipeline-topic announce on
// open, board filing via the same Filer as the session sweep (retrying
// next sweep on failure), and auto-resolve when the premise heals
// (pr_url lands, the task leaves the state, a live agent picks it up) or
// the task row is deleted. Resolve stamps: doctor:healed (premise moved)
// and doctor:task-gone (row deleted).
//
// Deliberately card/notify ONLY: the doctor cannot invent a PR URL. The
// machine-side repair lives in the outbox drainer — since MAQ-367 an
// `open_pr` whose branch fails the delivery gate re-dispatches the task
// `ready_to_merge → ready` (pipeline.redispatchUndelivered), and the
// backfill mints the intent for pre-MAQ-320 ghosts. This sweep stays the
// loud fallback for states no drainer leg can reach, and auto-resolves
// when that repair moves the task.
//
// Backend-independent: tasks and their PR artifacts are host-side state
// (set-pr, the merge enqueue pass and the review dispatch all run on the
// host), so the tmux-only gate that disables the SESSION sweep under
// firecracker (MAQ-284) has no premise here. SweepOnce runs this sweep
// before that gate.

package doctor

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// Task-card kinds. operator_cards.kind is the producer discriminator; one
// kind per class keeps dedup, filing and resolution predicates honest per
// class (a task cannot carry both at once — the states are exclusive —
// and moving between them resolves one card and may open the other).
const (
	// KindReadyNoPR — ready_to_merge without pr_url ("NOPR" class).
	KindReadyNoPR = "doctor_ready_no_pr"
	// KindStalledNoArtifact — pipeline review/pending_approval without
	// pr_url and without a live agent ("stalled without artifact" class).
	KindStalledNoArtifact = "doctor_stalled_no_artifact"
)

// DefaultReadyNoPRGrace is the NOPR bound (X in the task spec, default
// 10 min): shorter than the merge tick cadence would card tasks the very
// pass that owns them was about to see; ten minutes of ready_to_merge
// without a PR is already several dispatch ticks of guaranteed silence.
const DefaultReadyNoPRGrace = 10 * time.Minute

// DefaultStallGrace is the stalled-without-artifact bound (Y, default
// 15 min): deliberately wider than the freeze watchdog's spawn bound
// (MAQUINISTA_WATCHDOG_SPAWN, 10m default) and the review-stall watchdog
// that parks review → pending_approval — the sweep must not race the legs
// that are still legitimately working the task. Past it, no leg can
// produce the artifact anymore.
const DefaultStallGrace = 15 * time.Minute

const (
	// resolvedTaskGone is the task-arm stamp for a card whose subject row was
	// deleted (doctor:task-gone; doctor:healed is shared with the session sweep
	// — same meaning: the premise stopped holding).
	resolvedTaskGone = "doctor:task-gone"
)

// EffectiveReadyNoPRGrace applies the NOPR-grace default.
func (c Config) EffectiveReadyNoPRGrace() time.Duration {
	if c.ReadyNoPRGrace > 0 {
		return c.ReadyNoPRGrace
	}
	return DefaultReadyNoPRGrace
}

// EffectiveStallGrace applies the stall-grace default.
func (c Config) EffectiveStallGrace() time.Duration {
	if c.StallGrace > 0 {
		return c.StallGrace
	}
	return DefaultStallGrace
}

// StalledTask is one task whose state promises an artifact that is not
// there — the sweep's input and the card's snapshot.
type StalledTask struct {
	ID          string
	Title       string
	Status      string
	StatusSince time.Time
	Worktree    string // '' when NULL — a missing worktree is itself diagnosis for the stalled class
	// Cause is the newest classified freeze observation for this task
	// (task_context.cause), or '' when no freeze has been recorded. It is
	// what makes the card name the stall class (MAQ-343): first_token_stall
	// means the leg never started, true_freeze means it streamed then hung.
	Cause string
	// Verdict is the newest real VERDICT line for this task (MAQ-361), or ''
	// when no VERDICT ever landed — the parked card diagnosis must state
	// which verdict parked it, or that there was no verdict.
	Verdict string
}

// taskCardClass is what the sweep concluded the state-vs-artifact mismatch
// means. Derived from the task's own status: the two classes are the two
// detection arms.
type taskCardClass int

const (
	// classNoPR: ready_to_merge, no pr_url — the merge pass skips silently.
	classNoPR taskCardClass = iota
	// classStalled: pipeline review/pending_approval, no pr_url, no live
	// agent — stalled without artifact.
	classStalled
)

// label is the human tag (the task spec names the first "NOPR").
func (c taskCardClass) label() string {
	if c == classNoPR {
		return "NOPR"
	}
	return "stalled without artifact"
}

// taskCardKinds partitions the two task-card kinds (filing + resolution
// loop over both).
var taskCardKinds = []string{KindReadyNoPR, KindStalledNoArtifact}

// taskKind maps a detected task to its card kind.
func taskKind(t StalledTask) string {
	if t.Status == "ready_to_merge" {
		return KindReadyNoPR
	}
	return KindStalledNoArtifact
}

// taskClass maps a detected task to its card class.
func taskClass(t StalledTask) taskCardClass {
	if t.Status == "ready_to_merge" {
		return classNoPR
	}
	return classStalled
}

// Detection. Two arms, one SQL each; each runs as its own single-parameter
// query ($1 = the class's grace).
//
// NOPR arm: every ready_to_merge task without pr_url is inviable — the
// enqueue pass cannot see it — so no extra scope filter (ready_to_merge is
// only reachable through the pipeline verdict transition anyway).
//
// Stalled arm: pipeline tasks ONLY (metadata ticket_issue_id). MarkReview's
// manual PR-less park is the designed exception; see the file comment. The
// live-agent check uses the canonical live set, same as the session sweep.
const (
	// latestFreezeCauseSQL is the newest classified freeze cause on the task
	// (task_context.cause), '' when none was ever recorded. The doctor card
	// renders it so the stall class (never streamed vs silent worker) is
	// explicit without journal archaeology (MAQ-343).
	latestFreezeCauseSQL = `COALESCE((
		SELECT tc.cause FROM task_context tc
		WHERE tc.task_id = t.id AND tc.kind = 'observation' AND tc.cause IS NOT NULL
		ORDER BY tc.created_at DESC LIMIT 1), '')`

	// latestVerdictSQL is the newest verdict-kind row on the task, returned
	// only when it actually carries a VERDICT line. Park/infra/stop notes use
	// the same kind without the marker; looking past one would resurrect an
	// older episode's verdict as the cause of this park.
	latestVerdictSQL = `COALESCE((
		SELECT CASE WHEN tc.content LIKE 'VERDICT:%' THEN tc.content ELSE '' END
		FROM task_context tc
		WHERE tc.task_id = t.id AND tc.kind = 'verdict'
		ORDER BY tc.created_at DESC, tc.id DESC LIMIT 1), '')`

	detectNoPRSQL = `
SELECT t.id, t.title, t.status, t.status_since, COALESCE(t.worktree_path, ''),
       ` + latestFreezeCauseSQL + `, ` + latestVerdictSQL + `
FROM tasks t
WHERE t.status = 'ready_to_merge'
  AND t.pr_url IS NULL
  AND t.status_since < NOW() - $1::interval
ORDER BY t.status_since ASC`

	detectStalledSQL = `
SELECT t.id, t.title, t.status, t.status_since, COALESCE(t.worktree_path, ''),
       ` + latestFreezeCauseSQL + `, ` + latestVerdictSQL + `
FROM tasks t
WHERE t.status IN ('review','pending_approval')
  AND t.pr_url IS NULL
  AND t.metadata->>'ticket_issue_id' IS NOT NULL
  AND t.status_since < NOW() - $1::interval
  AND NOT EXISTS (
        SELECT 1 FROM agents a
        WHERE a.task_id = t.id
          AND a.status IN (` + liveStatusSQL + `))
ORDER BY t.status_since ASC`
)

// stalledCard pairs a freshly claimed card's task with its class — the
// announce path needs both after the file pass may have stamped the link.
type stalledCard struct {
	task  StalledTask
	class taskCardClass
}

// sweepTasks runs one state-vs-artifact pass: claim cards for newly
// detected tasks, file board issues for open task cards that lack one,
// announce fresh opens on the Pipeline topic, and auto-resolve open cards
// whose premise healed or whose task row is gone. Results fold into the
// shared sweep tally.
func sweepTasks(ctx context.Context, pool *pgxpool.Pool, cfg Config, res *Result) error {
	detected, err := detectStalledTasks(ctx, pool, cfg)
	if err != nil {
		return err
	}
	res.TaskDetected = len(detected)

	// Claim: one open card per (kind, task id) — the INSERT is the claim,
	// the second insert of the same pair loses to ON CONFLICT DO NOTHING.
	var opened []stalledCard
	for _, t := range detected {
		created, err := claimTaskCard(ctx, pool, t)
		if err != nil {
			return err
		}
		if created {
			opened = append(opened, stalledCard{task: t, class: taskClass(t)})
			res.TaskOpened++
			log.Printf("doctor: task %q %s without pr_url for %s — operator card opened (%s)",
				t.ID, taskStatePhrase(t), sincePhrase(t.StatusSince), taskClass(t).label())
		}
	}

	// File: every open task card without a board issue — fresh opens and
	// cards whose filing failed on an earlier sweep (retry rides the next
	// sweep). Same best-effort contract as the session sweep's file pass.
	if cfg.Filer != nil {
		if err := filePendingTaskCards(ctx, pool, cfg.Filer, opened, res); err != nil {
			log.Printf("doctor: task file pass: %v", err)
		}
	}

	// Announce fresh opens that ended the sweep without a board link —
	// the alert itself must ship now, exactly like the session sweep.
	filed, err := taskFiledRefs(ctx, pool, opened)
	if err != nil {
		return err
	}
	for _, c := range opened {
		ref := filed[c.task.ID]
		msg := "🚑 operator card" + cardKeyPrefix(ref.key) + taskAnnounce(c.task, c.class)
		if ref.key != "" {
			msg += fmt.Sprintf(" Filed as %s: %s", ref.key, ref.url)
		}
		pipeline.Notify(ctx, pool, msg)
	}

	// Heal: premise gone — pr_url landed, the task left the inviable state,
	// a live agent picked it up, or the row was deleted.
	if err := resolveTaskCards(ctx, pool, cfg, res); err != nil {
		return err
	}
	return nil
}

// detectStalledTasks reads both arms, each as its own single-parameter
// query so every class keeps its own bound.
func detectStalledTasks(ctx context.Context, pool *pgxpool.Pool, cfg Config) ([]StalledTask, error) {
	var out []StalledTask
	for _, arm := range []struct {
		sql   string
		grace time.Duration
	}{
		{detectNoPRSQL, cfg.EffectiveReadyNoPRGrace()},
		{detectStalledSQL, cfg.EffectiveStallGrace()},
	} {
		rows, err := pool.Query(ctx, arm.sql, arm.grace)
		if err != nil {
			return nil, fmt.Errorf("doctor: task detect: %w", err)
		}
		for rows.Next() {
			var t StalledTask
			if err := rows.Scan(&t.ID, &t.Title, &t.Status, &t.StatusSince, &t.Worktree, &t.Cause, &t.Verdict); err != nil {
				rows.Close()
				return nil, fmt.Errorf("doctor: task scan: %w", err)
			}
			out = append(out, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("doctor: task rows: %w", err)
		}
	}
	return out, nil
}

// claimTaskCard inserts the open task card; the partial unique index makes
// the INSERT the claim (same law as the session sweep's claimCard). The
// card stores the claim-time snapshot: task_id carries the subject (the
// migration-051 column — agent columns are agent-shaped and stay empty),
// detail the rendered body.
func claimTaskCard(ctx context.Context, pool *pgxpool.Pool, t StalledTask) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO operator_cards (kind, dedup_key, task_id, agent_id, detail)
		VALUES ($1, $2, $2, '', $3)
		ON CONFLICT (kind, dedup_key) WHERE status = 'open' DO NOTHING`,
		taskKind(t), t.ID, taskCardBody(t),
	)
	if err != nil {
		return false, fmt.Errorf("doctor: claim task card: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// taskFiledRefs re-reads what the file pass stamped for freshly claimed
// cards, keyed by task id.
func taskFiledRefs(ctx context.Context, pool *pgxpool.Pool, opened []stalledCard) (map[string]filedRef, error) {
	out := map[string]filedRef{}
	for _, c := range opened {
		var key, url *string
		if err := pool.QueryRow(ctx, `
			SELECT issue_key, issue_url FROM operator_cards
			WHERE kind = $1 AND dedup_key = $2 AND status = 'open'`,
			taskKind(c.task), c.task.ID).Scan(&key, &url); err != nil {
			return nil, fmt.Errorf("doctor: re-read task card: %w", err)
		}
		if key != nil {
			out[c.task.ID] = filedRef{key: *key, url: deref(url)}
		}
	}
	return out, nil
}

// filePendingTaskCards files every open task-kind card that lacks a board
// issue. The filing title re-reads the CURRENT task row (the card stores
// the claim-time snapshot; the board headline should not go stale); a task
// whose row vanished mid-sweep is skipped — the resolve pass closes the
// card this same sweep. A card from an EARLIER sweep that only now got
// filed announces the link alone (its open already announced).
func filePendingTaskCards(ctx context.Context, pool *pgxpool.Pool, filer Filer, openedThisSweep []stalledCard, res *Result) error {
	rows, err := pool.Query(ctx, `
		SELECT id, dedup_key, detail
		FROM operator_cards
		WHERE kind = ANY($1) AND status = 'open' AND issue_id IS NULL
		ORDER BY created_at ASC`, taskCardKinds)
	if err != nil {
		return fmt.Errorf("doctor: pending task cards: %w", err)
	}
	type pending struct {
		id     int64
		taskID string
		detail string
	}
	var cards []pending
	for rows.Next() {
		var c pending
		if err := rows.Scan(&c.id, &c.taskID, &c.detail); err != nil {
			rows.Close()
			return fmt.Errorf("doctor: scan pending task cards: %w", err)
		}
		cards = append(cards, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("doctor: rows pending task cards: %w", err)
	}

	thisRun := map[string]bool{}
	for _, c := range openedThisSweep {
		thisRun[c.task.ID] = true
	}

	for _, c := range cards {
		// Current snapshot for the headline; a deleted task is not filed —
		// resolveTaskCards closes the card in this sweep's tail.
		var cur StalledTask
		err := pool.QueryRow(ctx, `
			SELECT id, title, status, status_since, COALESCE(worktree_path, ''),
			       `+latestFreezeCauseSQL+`, `+latestVerdictSQL+`
			FROM tasks t WHERE id = $1`, c.taskID).
			Scan(&cur.ID, &cur.Title, &cur.Status, &cur.StatusSince, &cur.Worktree, &cur.Cause, &cur.Verdict)
		if err != nil {
			log.Printf("doctor: file task card %q: task row unreadable (%v) — leaving the filing to a later sweep", c.taskID, err)
			continue
		}
		issueID, issueKey, issueURL, err := filer.FileCard(ctx, taskCardTitle(cur), c.detail)
		if err != nil {
			log.Printf("doctor: file task card %q: %v (retries next sweep)", c.taskID, err)
			continue
		}
		if _, err := pool.Exec(ctx, `
			UPDATE operator_cards SET issue_id = $2, issue_key = $3, issue_url = $4
			WHERE id = $1`, c.id, issueID, issueKey, issueURL); err != nil {
			return fmt.Errorf("doctor: stamp task card %q: %w", c.taskID, err)
		}
		res.Filed++
		log.Printf("doctor: task card %q filed as %s (%s)", c.taskID, issueKey, issueURL)
		if !thisRun[c.taskID] {
			pipeline.Notifyf(ctx, pool, "📎 Operator card filed — %s: task %q — %s",
				issueKey, cur.Title, issueURL)
		}
	}
	return nil
}

// resolveTaskCards closes open task cards whose premise stopped holding,
// in two arms:
//   - healed (doctor:healed): pr_url landed, the task left the inviable
//     state, or (stalled class) a live agent picked the task back up;
//   - gone (doctor:task-gone): the task row was deleted.
//
// Board closure is best-effort: the row is the system of record.
func resolveTaskCards(ctx context.Context, pool *pgxpool.Pool, cfg Config, res *Result) error {
	// $1 = task-card kinds (text[]), $2 = the resolved_by stamp. The healed
	// predicate branches on the literal kinds — Go constants embedded in the
	// SQL — so each arm keeps its own minimal, unambiguous parameter set.
	for _, arm := range []struct {
		why   string
		sql   string
		tally *int
	}{
		{
			why: resolvedHealed,
			sql: `
				UPDATE operator_cards oc
				SET    status = 'resolved', resolved_by = $2, resolved_at = NOW()
				FROM   tasks t
				WHERE  oc.kind = ANY($1) AND oc.status = 'open'
				  AND  t.id = oc.task_id
				  AND  (
				        (oc.kind = '` + KindReadyNoPR + `' AND (t.pr_url IS NOT NULL OR t.status <> 'ready_to_merge'))
				     OR (oc.kind = '` + KindStalledNoArtifact + `' AND (
				           t.pr_url IS NOT NULL
				        OR t.status NOT IN ('review','pending_approval')
				        OR EXISTS (SELECT 1 FROM agents a
				                   WHERE a.task_id = t.id
				                     AND a.status IN (` + liveStatusSQL + `)))))
				RETURNING oc.id, oc.dedup_key, oc.issue_id`,
			tally: &res.TaskHealed,
		},
		{
			why: resolvedTaskGone,
			sql: `
				UPDATE operator_cards oc
				SET    status = 'resolved', resolved_by = $2, resolved_at = NOW()
				WHERE  oc.kind = ANY($1) AND oc.status = 'open'
				  AND  NOT EXISTS (
				        SELECT 1 FROM tasks t WHERE t.id = oc.task_id)
				RETURNING oc.id, oc.dedup_key, oc.issue_id`,
			tally: &res.TaskGone,
		},
	} {
		rows, err := pool.Query(ctx, arm.sql, taskCardKinds, arm.why)
		if err != nil {
			return fmt.Errorf("doctor: resolve task cards %s: %w", arm.why, err)
		}
		type closed struct {
			id       int64
			dedupKey string
			issueID  *string
		}
		var closedRows []closed
		for rows.Next() {
			var c closed
			if err := rows.Scan(&c.id, &c.dedupKey, &c.issueID); err != nil {
				rows.Close()
				return fmt.Errorf("doctor: scan task resolved: %w", err)
			}
			closedRows = append(closedRows, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("doctor: rows task resolved: %w", err)
		}
		*arm.tally += len(closedRows)
		for _, c := range closedRows {
			log.Printf("doctor: task card %q resolved (%s)", c.dedupKey, arm.why)
			if arm.why == resolvedHealed {
				pipeline.Notifyf(ctx, pool, "✅ Operator card resolved — task %s healed — the doctor card closed itself.", c.dedupKey)
			} else {
				pipeline.Notifyf(ctx, pool, "✅ Operator card resolved — task %s was deleted — the doctor card closed itself.", c.dedupKey)
			}
			if cfg.Filer != nil && c.issueID != nil && *c.issueID != "" {
				if err := cfg.Filer.CloseCard(ctx, *c.issueID); err != nil {
					log.Printf("doctor: close board task card %s: %v (card row already resolved; board copy stays open)", *c.issueID, err)
				} else {
					log.Printf("doctor: board task card %s closed (%s)", *c.issueID, arm.why)
				}
			}
		}
	}
	return nil
}

// ---- rendering --------------------------------------------------------------

// taskStatePhrase renders the state half of the log/sweep sentences.
func taskStatePhrase(t StalledTask) string {
	if t.Status == "ready_to_merge" {
		return "sits ready_to_merge"
	}
	return fmt.Sprintf("sits %s", t.Status)
}

// sincePhrase renders "for 12m3s" from a status_since timestamp.
func sincePhrase(since time.Time) string {
	return time.Since(since).Round(time.Second).String()
}

// stallClassLabel renders the explicit freeze class for the doctor card
// (MAQ-343): an operator must be able to tell a guest that never started
// (first_token_stall) from a silent worker (true_freeze) at a glance.
func stallClassLabel(cause string) string {
	switch cause {
	case pipeline.CauseFirstTokenStall:
		return "first_token_stall (never streamed; infrastructure retry — no lost work)"
	case pipeline.CauseEgressLoss:
		return "egress_loss (guest upstream LLM egress lost; bounded re-drive ladder, then an explicit infrastructure stop — not a review verdict)"
	case pipeline.CauseLLMError:
		return "llm_error (terminal model/provider error before the completion verb; bounded re-drive ladder, then an explicit infrastructure stop — not a review verdict)"
	case pipeline.CauseTrueFreeze:
		return "true_freeze (streamed then went silent; silent-worker retire)"
	case pipeline.CauseSilentSuccess:
		return "silent_success (turn ended without done)"
	case "":
		return "unclassified (no freeze observation on record)"
	default:
		return cause
	}
}

// taskCardTitle renders the board headline. The task title carries the
// [MAQ-n] prefix on pipeline tasks — the board sees the same headline
// humans already know; the task id rides the body.
func taskCardTitle(t StalledTask) string {
	if t.Status == "ready_to_merge" {
		return fmt.Sprintf("Doctor: ready_to_merge task %q has no PR URL (silent merge skip)", t.Title)
	}
	cause := t.Cause
	if cause == "" {
		cause = "unclassified"
	}
	return fmt.Sprintf("Doctor: pipeline task %q is %s with no PR and no live agent (stalled without artifact; last freeze: %s)", t.Title, t.Status, cause)
}

// taskCardBody renders the operator card body (stored on the row, filed to
// the board): diagnosis with the exact skip site, the snapshot, the human
// action, the auto-resolve contract — and the notice that the doctor does
// not repair this class (out of scope per the task spec: the fix leg is
// the merger-phase ticket, P-01).
func taskCardBody(t StalledTask) string {
	worktree := t.Worktree
	if worktree == "" {
		worktree = "(none)"
	}
	var diagnosis, action string
	if taskClass(t) == classNoPR {
		diagnosis = fmt.Sprintf("The task is `ready_to_merge` — a state whose whole premise is a queued merge — but `tasks.pr_url` is NULL. The merge enqueue pass (`internal/pipeline/merge.go` `RunMergeEnqueuePass`) requires `pr_url` AND `worktree_path`, so every pass skips this task with zero log: the board keeps counting it as Ready to Merge while `merge_queue` has no row, and nothing will ever advance it (bug tracker P-02: every silent skip deserves a mirrored doctor card; evidence 08/12 G-2, MAQ-319).")
		action = fmt.Sprintf("re-record the artifact — `maquinista tasks set-pr --id %s --url <pr>` when the PR exists but was never linked — or send the task back through review (a PR-comment objection re-opens the round). The card auto-resolves when `pr_url` lands or the task leaves `ready_to_merge`.", t.ID)
	} else {
		diagnosis = fmt.Sprintf("Pipeline task is `%s` but `tasks.pr_url` is NULL and no live `agents` row works on it: a state that expects a PR artifact with nothing alive producing it. No leg watches the pair — the dispatch pass spawns reviewers only for `review` tasks WITH a worktree, `pending_approval` is watched by no leg at all, and a pr_url never materializes on its own. (Non-pipeline tasks parked in review via MarkReview are the designed PR-less exception and are excluded from this check.) Latest freeze observation: %s.", t.Status, stallClassLabel(t.Cause))
		action = fmt.Sprintf("re-open the round (a PR-comment objection re-dispatches the work) when it should continue, or close the task out if the PR was abandoned. The card auto-resolves when `pr_url` lands, the task leaves `%s`, or a live agent picks it up.", t.Status)
	}

	stallLine := ""
	if taskClass(t) == classStalled {
		verdictLabel := t.Verdict
		if verdictLabel == "" {
			verdictLabel = "no VERDICT landed (the park was not caused by a reviewer verdict)"
		}
		stallLine = fmt.Sprintf("\n- **last freeze class**: %s\n- **parking verdict**: %s", stallClassLabel(t.Cause), verdictLabel)
	}

	return fmt.Sprintf(`**ADR-0017 operator card — filed automatically by the daemon doctor (state-vs-artifact check, MAQ-321).**

%s

- **task**: %s (id %s)
- **state**: %s since %s (in state for %s)
- **worktree**: %s%s

**Action (human):** %s

**Doctor must NOT auto-repair this** — the outbox drainer re-dispatches it when the branch carries no artifact (MAQ-367); this card's whole job is to make the silent skip loud.`,
		diagnosis, t.Title, t.ID, t.Status,
		t.StatusSince.Format(time.RFC3339), sincePhrase(t.StatusSince),
		worktree, stallLine, action)
}

// taskAnnounce renders the Pipeline-topic sentence for a fresh card — the
// part after the "🚑 operator card[ KEY]" prefix.
func taskAnnounce(t StalledTask, class taskCardClass) string {
	if class == classNoPR {
		return fmt.Sprintf(": task %q (%s) sits ready_to_merge with no PR URL (in state for %s) — the merge enqueue pass skips it silently every tick (pr_url required): the board says Ready to Merge, merge_queue has no row. Re-record the artifact (set-pr) or re-open the round; the card auto-resolves when the state heals.",
			t.Title, t.ID, sincePhrase(t.StatusSince))
	}
	return fmt.Sprintf(": pipeline task %q (%s) sits %s with no PR URL and no live agent (in state for %s) — stalled without artifact: nothing is producing the PR and no leg will advance the task (last freeze: %s). Re-open the round or close it out; the card auto-resolves when the state heals.",
		t.Title, t.ID, t.Status, sincePhrase(t.StatusSince), stallClassLabel(t.Cause))
}
