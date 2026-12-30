// Merger agent (MAQ-15): the ready_to_merge conflict leg.
//
// A rebase conflict used to park the task needs-human unconditionally
// (parkMergeConflict) — even when the conflict was purely mechanical
// (both sides touched the same file additively). Under
// PIPELINE_MERGE_AGENT=1 the conflict instead arms a merger-agent episode:
//
//  1. ProcessMergeGH (merge.go) bumps the queue entry's attempts (the same
//     budget the CI cap uses), parks a merge_conflict marker row
//     (task_context) carrying attempt/base/branch/files, and releases the
//     entry back to 'pending' — in ONE tx, so no processor can claim a
//     released entry whose marker is not visible yet. Task stays
//     ready_to_merge.
//  2. mergerPass (this file, dispatch loop) spawns a fresh pipeline-merger
//     agent in the task worktree and enqueues the episode prompt (dedup
//     id `merger:<task>:<entry>:<attempt>`; a crash between spawn and
//     enqueue heals on the next tick).
//  3. The merger rebases, resolves conflicts PRESERVING both sides'
//     semantics, proves the resolution (go build + go test), and ends its
//     reply with exactly `VERDICT: merged` or `VERDICT: needs_human`.
//  4. mergerVerdictPass parses the verdict:
//     merged      → the entry re-enters the normal merge path unchanged
//                   (fetch → rebase → lease push → CI gate → squash);
//     needs_human → parkMergeConflict semantics: task → pending_approval,
//                   entry → conflict with the marker's files, notify.
//  5. Caps and backstops: each conflict bump consumes one attempt from the
//     entry's budget; past the cap the conflict parks needs-human exactly
//     as before. A stalled merger is watchdog-parked like reviewers/fixers;
//     a marker no dispatcher ever consumed goes stale-parked so CLI-only
//     deployments cannot wedge silently.
//
// Queue-entry states stay the source of truth: no new merge_queue status —
// the episode lives on a released 'pending' entry, and re-approving a
// parked task runs the merger path exactly once per fresh entry.

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
	"github.com/maquinista-labs/maquinista/internal/proofcontract"
)

// MergerSoulTemplate and mergerRole are declared in dispatch.go (shared with
// the comment-command resolve verb and dispatch's reviewer/fixer roles).

// VerdictMerged extends the frozen verdict vocabulary for the merger
// contract (reviewers keep approve/request_changes/needs_human).
const VerdictMerged = "merged"

// task_context kinds used by the merger episode.
const (
	// mergeConflictKind marks an armed episode: JSON
	// {"attempt":N,"base":...,"branch":...,"files":[...]} — the spawn
	// trigger AND the prompt/park payload.
	mergeConflictKind = "merge_conflict"
	// mergeVerdictKind consumes a marker: content `entry <id> attempt <n>`
	// — written when the episode's verdict is applied (merged, needs_human,
	// watchdog or stale park), so no episode ever spawns twice.
	mergeVerdictKind = "merge_verdict"
)

// mergerStaleAfter bounds an armed-but-never-consumed marker: past this age
// with no live merger, the dispatch pass parks needs-human instead of
// letting the entry bounce between claim and release forever (covers
// deployments that process merges via CLI without a dispatch loop).
const mergerStaleAfter = 2 * time.Hour

// mergeConflictMarker is the JSON payload of a merge_conflict row. The
// episode identity is (EntryID, Attempt) — attempts reset on a freshly
// enqueued entry (re-approve path), so the entry id must disambiguate
// episodes.
type mergeConflictMarker struct {
	EntryID int64    `json:"entry"`
	Attempt int      `json:"attempt"`
	Base    string   `json:"base"`
	Branch  string   `json:"branch"`
	Files   []string `json:"files"`
}

// episodeLabel is the consumed-marker content: the merge_verdict row that
// stops an episode from ever arming/spawning twice.
func (m mergeConflictMarker) episodeLabel() string {
	return fmt.Sprintf("entry %d attempt %d", m.EntryID, m.Attempt)
}

// mergeVerdictRe is the merger's line-anchored verdict vocabulary.
// mergeVerdictRe is the merger's line-anchored verdict vocabulary.
// MAQ-304: markdown-bold wrappers (**VERDICT: merged**) are tolerated —
// live-found when a guest merger's verdict sat unconsumed because the
// model emphasized the line.
var mergeVerdictRe = regexp.MustCompile(`(?m)^[ \t]*\*{0,2}[ \t]*VERDICT:[ \t]*(merged|needs_human)[ \t]*\*{0,2}[ \t]*$`)

// ParseMergeVerdict extracts the merger verdict line (same contract shape
// as ParseVerdict, merger vocabulary).
func ParseMergeVerdict(text string) (string, bool) {
	m := mergeVerdictRe.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// ---- conflict arm (called from ProcessMergeGH) ---------------------------

// armMergeConflictAgent is the MergeAgent conflict arm: consume one attempt
// from the entry's budget; below the cap, park the episode marker and
// release the entry for the merger path; at the cap, fall back to today's
// needs-human park. Everything the dispatch loop needs travels in the
// marker; the queue entry stays the source of truth (no new states).
func armMergeConflictAgent(ctx context.Context, pool *pgxpool.Pool, cfg MergeConfig, fan parkFanout, entry *db.MergeQueueEntry, base string, conflictErr *git.ConflictError) error {
	taskID := entry.TaskID
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMergeAttempts
	}
	attempts, err := db.BumpMergeAttempts(pool, entry.ID)
	if err != nil {
		return fmt.Errorf("pipeline: bumping attempts %d: %w", entry.ID, err)
	}
	if attempts >= maxAttempts {
		log.Printf("pipeline: merge %s conflict: merger budget exhausted (%d/%d) — parking needs-human", taskID, attempts, maxAttempts)
		return parkMergeConflict(ctx, pool, fan, taskID, entry, conflictErr)
	}

	marker := mergeConflictMarker{
		EntryID: entry.ID,
		Attempt: attempts,
		Base:    base,
		Branch:  entry.Branch,
		Files:   conflictErr.Files,
	}
	payload, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("pipeline: encoding merge conflict marker %s: %w", taskID, err)
	}

	// ONE tx: marker + release. A processor claiming the released entry
	// must already see the marker (its in-flight guard reads it), so there
	// is no window where an episode exists without its payload.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, "merger", mergeConflictKind, string(payload)); err != nil {
		return fmt.Errorf("pipeline: writing merge conflict marker %s: %w", taskID, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE merge_queue SET status = 'pending', started_at = NULL
		WHERE id = $1 AND status = 'merging'
	`, entry.ID); err != nil {
		return fmt.Errorf("pipeline: releasing %d for merger episode: %w", entry.ID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	notifyTaskf(ctx, pool, taskID, "🔀 Merge conflicts — %s: rebase conflicts on branch %s — a merge agent is resolving them (attempt %d/%d). Conflicting files:\n%s",
		taskTitle(ctx, pool, taskID), entry.Branch, attempts, maxAttempts,
		strings.Join(conflictErr.Files, "\n"))
	log.Printf("pipeline: merge %s conflict: armed merger episode attempt %d/%d (%v)", taskID, attempts, maxAttempts, conflictErr)
	return nil
}

// mergerEpisodePending reports whether a merger episode is in flight for
// the task: a live merger agent, or an armed marker no verdict has consumed
// yet. ProcessMergeGH checks this BEFORE touching the worktree — a rebase
// against a worktree the merger is mid-resolution in would corrupt the
// episode.
func mergerEpisodePending(ctx context.Context, pool *pgxpool.Pool, taskID string) (bool, error) {
	live, err := liveMergerForTask(ctx, pool, taskID)
	if err != nil {
		return false, err
	}
	if live {
		return true, nil
	}
	// A fresh lock means a merger leg still owns the worktree even when its
	// agents row was retired by an earlier cleanup. Never let the merge
	// processor rebase/push underneath it (MAQ-438).
	locked, err := mergerLockActive(ctx, pool, taskID, MergerLockStaleAfter())
	if err != nil {
		return false, err
	}
	if locked {
		return true, nil
	}
	return hasUnconsumedMergeConflict(ctx, pool, taskID)
}

func liveMergerForTask(ctx context.Context, pool *pgxpool.Pool, taskID string) (bool, error) {
	var live bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM agents
			WHERE task_id = $1 AND status <> 'dead' AND role = '`+mergerRole+`'
		)`, taskID).Scan(&live)
	return live, err
}

// hasUnconsumedMergeConflict: a merge_conflict marker exists AND its newest
// instance has no matching merge_verdict row. (The lateral join emits one
// row per marker; markerless tasks scan as ErrNoRows → nothing pending.)
func hasUnconsumedMergeConflict(ctx context.Context, pool *pgxpool.Pool, taskID string) (bool, error) {
	var consumed bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context v
			WHERE v.task_id = t.id
			  AND v.kind = '`+mergeVerdictKind+`'
			  AND v.content = 'entry ' || (m.content::jsonb->>'entry')
			              || ' attempt ' || (m.content::jsonb->>'attempt')
		)
		FROM (SELECT id FROM tasks WHERE id = $1) t
		JOIN LATERAL (
			SELECT content FROM task_context
			WHERE task_id = t.id AND kind = '`+mergeConflictKind+`'
			ORDER BY created_at DESC LIMIT 1
		) m ON TRUE
	`, taskID).Scan(&consumed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // no marker — nothing pending
	}
	if err != nil {
		return false, err
	}
	return !consumed, nil
}

// latestMergeConflict returns the task's newest marker and whether any
// marker exists at all.
func latestMergeConflict(ctx context.Context, pool *pgxpool.Pool, taskID string) (mergeConflictMarker, bool, error) {
	var raw string
	err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = '`+mergeConflictKind+`'
		ORDER BY created_at DESC LIMIT 1
	`, taskID).Scan(&raw)
	if err == pgx.ErrNoRows {
		return mergeConflictMarker{}, false, nil
	}
	if err != nil {
		return mergeConflictMarker{}, false, err
	}
	var marker mergeConflictMarker
	if err := json.Unmarshal([]byte(raw), &marker); err != nil {
		return mergeConflictMarker{}, false, fmt.Errorf("parsing merge conflict marker %s: %w", taskID, err)
	}
	return marker, true, nil
}

// ---- dispatch-loop passes -------------------------------------------------

// mergerPass runs the merger spawn + prompt-heal arms (dispatch loop).
// Kept as the compact test seam; production passes the pane-kill seam through
// mergerPassWith so a stale lock can retire the old leg's window.
func mergerPass(ctx context.Context, pool *pgxpool.Pool, spawn ReviewSpawner, fan parkFanout) error {
	return mergerPassWith(ctx, pool, spawn, fan, "", nil)
}

func mergerPassWith(ctx context.Context, pool *pgxpool.Pool, spawn ReviewSpawner, fan parkFanout, sessionName string, killWindow func(session, windowID string) error) error {
	if err := mergerStaleLockSweepPass(ctx, pool, sessionName, killWindow, MergerLockStaleAfter()); err != nil {
		return err
	}
	if err := mergerSpawnPass(ctx, pool, spawn, fan); err != nil {
		return err
	}
	return mergerPromptPass(ctx, pool)
}

// mergerCandidatesSQL: pipeline tasks in ready_to_merge whose newest marker
// is unconsumed, with no live merger. The lateral carries the marker (the
// spawn payload) and its age (stale-park bound).
const mergerCandidatesSQL = `
SELECT t.id, t.worktree_path, m.content,
       EXTRACT(EPOCH FROM NOW() - m.created_at)
FROM tasks t
JOIN LATERAL (
    SELECT content, created_at FROM task_context
    WHERE task_id = t.id AND kind = '` + mergeConflictKind + `'
    ORDER BY created_at DESC LIMIT 1
) m ON TRUE
WHERE t.status = 'ready_to_merge'
  AND t.worktree_path IS NOT NULL AND t.worktree_path <> ''
  AND NOT EXISTS (
        SELECT 1 FROM agents a
        WHERE a.task_id = t.id AND a.status <> 'dead' AND a.role = '` + mergerRole + `')
  AND NOT EXISTS (
        SELECT 1 FROM task_context v
        WHERE v.task_id = t.id
          AND v.kind = '` + mergeVerdictKind + `'
          AND v.content = 'entry ' || (m.content::jsonb->>'entry')
                      || ' attempt ' || (m.content::jsonb->>'attempt'))`

func mergerSpawnPass(ctx context.Context, pool *pgxpool.Pool, spawn ReviewSpawner, fan parkFanout) error {
	// Direct callers (tests, future CLI passes) get the stale-lock cleanup
	// too; mergerPassWith does the pane-killing variant first.
	if err := mergerStaleLockSweepPass(ctx, pool, "", nil, MergerLockStaleAfter()); err != nil {
		return err
	}
	rows, err := pool.Query(ctx, mergerCandidatesSQL)
	if err != nil {
		return err
	}
	type cand struct {
		taskID, worktree string
		marker           mergeConflictMarker
		ageSecs          float64
	}
	var cands []cand
	for rows.Next() {
		var c cand
		var raw string
		if err := rows.Scan(&c.taskID, &c.worktree, &raw, &c.ageSecs); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(raw), &c.marker); err != nil {
			rows.Close()
			return fmt.Errorf("parsing merge conflict marker %s: %w", c.taskID, err)
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, c := range cands {
		// Stale episode: armed but never consumed and no merger ever lived
		// long enough to be watchdogged — park needs-human instead of
		// bouncing the entry between claim and release forever.
		if time.Duration(c.ageSecs*float64(time.Second)) > mergerStaleAfter {
			note := fmt.Sprintf("merger episode attempt %d armed but never dispatched for %s — parking needs-human", c.marker.Attempt, mergerStaleAfter)
			applied, err := parkMergerConflict(ctx, pool, "", c.taskID, c.marker, note)
			if err != nil {
				log.Printf("pipeline: merger stale park %s: %v", c.taskID, err)
				continue
			}
			if applied {
				log.Printf("pipeline: merger: stale episode on %s → needs_human", c.taskID)
				// MAQ-37: the stale bound renders ~2h, not Go's 2h0m0s.
				notifyTaskf(ctx, pool, c.taskID, "🆘 Merge agent silent — %s: a merge-conflict fix session was armed but never started (~%s) — parked for you. Resolve by hand or re-approve.",
					taskTitle(ctx, pool, c.taskID), DurHuman(mergerStaleAfter))
				fan.notify(ctx, pool, c.taskID, "A merge-conflict fix session was armed but never started — parked until a human decides.")
			}
			continue
		}

		agentID, err := mintAgentID(ctx, pool, mergerRole, c.taskID)
		if err != nil {
			log.Printf("pipeline: merger: mint %s: %v", c.taskID, err)
			continue
		}
		// MAQ-438: one merger leg per task. The stale sweep above normally
		// clears the way; this acquisition still guards against a second
		// dispatch process racing us between sweep and spawn.
		prevAgent, acquired, err := acquireMergerLock(ctx, pool, c.taskID, agentID, MergerLockStaleAfter())
		if err != nil {
			log.Printf("pipeline: merger: acquire lock %s: %v", c.taskID, err)
			continue
		}
		if !acquired {
			log.Printf("pipeline: merger: task %s locked by live merger %s — waiting", c.taskID, prevAgent)
			continue
		}
		if prevAgent != "" && prevAgent != agentID {
			// Stale takeover: retire the old row before the new spawn so the
			// unique-live index does not bounce it. The pane-kill seam if any
			// is handled by mergerStaleLockSweepPass; this is the DB guard for
			// a lock that went stale between the sweep and this acquisition.
			releaseOldMergerRow(ctx, pool, prevAgent)
		}
		runnerType, model, err := resolveTemplateExecFor(ctx, pool, MergerSoulTemplate)
		if err != nil {
			log.Printf("pipeline: merger: resolve exec for %s: %v", c.taskID, err)
		}
		err = spawn.SpawnReviewer(ctx, ReviewSpawnParams{
			AgentID:        agentID,
			TaskID:         c.taskID,
			WorktreePath:   c.worktree,
			Role:           mergerRole,
			SoulTemplateID: MergerSoulTemplate,
			RunnerType:     runnerType,
			Model:          model,
		})
		if err != nil {
			releaseMergerLock(ctx, pool, c.taskID, agentID)
			if handleUniqueLiveBlocker(ctx, pool, c.taskID, err, DefaultImplementorIdleAfter, "merger") {
				continue
			}
			// Spawn infra failed (no tmux, bad worktree…): retry next tick;
			// the watchdog/stale bounds keep this from hiding forever.
			log.Printf("pipeline: merger: spawn %s for %s: %v", agentID, c.taskID, err)
			continue
		}
		if err := enqueueMergerPrompt(ctx, pool, agentID, c.taskID, c.marker); err != nil {
			// Prompt miss heals on the next tick (mergerPromptPass).
			log.Printf("pipeline: merger: enqueue prompt %s: %v", c.taskID, err)
		}
		log.Printf("pipeline: merger: spawned merger %s for task %s (attempt %d, worktree %s)",
			agentID, c.taskID, c.marker.Attempt, c.worktree)
	}
	return nil
}

// mergerPromptHealSQL: a live merger whose episode's prompt row is missing
// (crash between spawn and enqueue) — healed exactly once by the dedup'd
// external_msg_id.
const mergerPromptHealSQL = `
SELECT a.id, t.id, m.content
FROM tasks t
JOIN agents a ON a.task_id = t.id AND a.status <> 'dead' AND a.role = '` + mergerRole + `'
JOIN LATERAL (
    SELECT content FROM task_context
    WHERE task_id = t.id AND kind = '` + mergeConflictKind + `'
    ORDER BY created_at DESC LIMIT 1
) m ON TRUE
WHERE t.status = 'ready_to_merge'
  AND NOT EXISTS (
        SELECT 1 FROM agent_inbox i
        WHERE i.agent_id = a.id
          AND i.origin_channel = 'task'
          AND i.external_msg_id = 'merger:' || t.id || ':' || (m.content::jsonb->>'entry')
                      || ':' || (m.content::jsonb->>'attempt'))`

func mergerPromptPass(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, mergerPromptHealSQL)
	if err != nil {
		return err
	}
	type gap struct {
		agentID, taskID string
		marker          mergeConflictMarker
	}
	var gaps []gap
	for rows.Next() {
		var g gap
		var raw string
		if err := rows.Scan(&g.agentID, &g.taskID, &raw); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(raw), &g.marker); err != nil {
			rows.Close()
			return fmt.Errorf("parsing merge conflict marker %s: %w", g.taskID, err)
		}
		gaps = append(gaps, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, g := range gaps {
		log.Printf("pipeline: merger: healing missing prompt %s attempt %d", g.taskID, g.marker.Attempt)
		if err := enqueueMergerPrompt(ctx, pool, g.agentID, g.taskID, g.marker); err != nil {
			log.Printf("pipeline: merger: heal prompt %s: %v", g.taskID, err)
		}
	}
	return nil
}

// mergerPromptBody is the episode briefing. The merger soul carries the
// full method + verdict contract; this carries the specifics: branch, base,
// conflicting files, attempt.
func mergePromptBody(marker mergeConflictMarker, taskID string) string {
	return fmt.Sprintf(
		"Rebase-conflict episode (attempt %d) for task %s. Your cwd is the task worktree on branch %s. "+
			"Run `git fetch origin && git rebase origin/%s`, then resolve every conflicted file PRESERVING BOTH SIDES' "+
			"semantics — never drop a feature or change from either side to make a conflict disappear. "+
			"After resolving, `git add` the files and `git rebase --continue`. "+
			"Then PUBLISH the resolution: `git push --force-with-lease origin %s`. This step is NOT optional — "+
			"the merge queue reads the PUSHED branch; a resolution that was never pushed does not exist for it, "+
			"and answering VERDICT: merged without a successful push is a contract violation (the episode re-arms and burns attempts). "+
			"Prove the resolution with the named protocol: inside a sandbox VM use `PROOF: go-test packages=<touched packages>` — the rootfs bakes the Go toolchain "+
			"(MAQ-492), so run build/vet/test in-guest; only an image predating MAQ-492 falls back to `PROOF: host-gate branch=%s sha=<pushed-resolution-commit>`, where the queue's quality gate verifies the pushed tree. "+
			"A docs/config-only resolution may use `PROOF: docs-check checks=<enumerated checks>`. "+
			"If the proof fails, fix only what the resolution broke. "+
			"A semantic conflict you cannot resolve mechanically (both sides changed the same logic incompatibly) is a stop: "+
			"run `git rebase --abort`, leave the worktree clean, and end with VERDICT: needs_human. "+
			"Write the merge proposal as your final reply: what you resolved, the proofs you ran, and the pushed branch. "+
			"The host posts that reply on the PR — do NOT post a PR comment yourself. "+
			"End your reply with exactly one line: VERDICT: merged | VERDICT: needs_human.\n\n"+
			"%s\n\nConflicting files:\n%s",
		marker.Attempt, taskID, marker.Branch, marker.Base, marker.Branch, marker.Branch, proofcontract.ContractText, strings.Join(marker.Files, "\n"))
}

func enqueueMergerPrompt(ctx context.Context, pool *pgxpool.Pool, agentID, taskID string, marker mergeConflictMarker) error {
	content, err := json.Marshal(map[string]any{
		"type":    "merge",
		"task_id": taskID,
		"attempt": marker.Attempt,
		"prompt":  mergePromptBody(marker, taskID),
	})
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, _, err = mailbox.EnqueueInbox(ctx, tx, mailbox.InboxMessage{
		AgentID:       agentID,
		FromKind:      "system",
		FromID:        "pipeline",
		OriginChannel: "task",
		ExternalMsgID: fmt.Sprintf("merger:%s:%d:%d", taskID, marker.EntryID, marker.Attempt),
		Content:       content,
	})
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- verdict pass ---------------------------------------------------------

// liveMergersSQL drives the merger verdict pass: live merger agents on
// tasks still in ready_to_merge, with their episode marker.
const liveMergersSQL = `
SELECT a.id, a.tmux_session, a.instance_ref, t.id, t.title, COALESCE(a.runner_type, ''), m.content
FROM agents a
JOIN tasks t ON t.id = a.task_id
JOIN LATERAL (
    SELECT content FROM task_context
    WHERE task_id = t.id AND kind = '` + mergeConflictKind + `'
    ORDER BY created_at DESC LIMIT 1
) m ON TRUE
WHERE a.role = '` + mergerRole + `'
  AND a.status <> 'dead'
  AND t.status = 'ready_to_merge'`

type liveMerger struct {
	agentID, session, window, taskID, title string
	runnerType                              string
	marker                                  mergeConflictMarker
}

func mergerVerdictPass(ctx context.Context, pool *pgxpool.Pool, sessionName string, killWindow func(session, windowID string) error, fan parkFanout, g GhRunner) error {
	mergers, err := scanLiveMergers(ctx, pool, liveMergersSQL, nil)
	if err != nil {
		return err
	}
	for _, m := range mergers {
		verdict, verdictText, found, malformed := latestMergeVerdict(ctx, pool, m.agentID)
		if malformed {
			log.Printf("pipeline: merger: %s emitted a malformed VERDICT line (contract violation) — waiting for a well-formed one", m.agentID)
		}
		if !found {
			continue
		}
		switch verdict {
		case VerdictMerged:
			// MAQ-494: a sandbox merger's verdict carries the named proof
			// protocol (host-gate/go-test/docs-check). An improvised proof is
			// gate-red: the episode parks needs-human instead of handing an
			// untrustworthy resolution to the merge queue.
			if m.runnerType == "vm" {
				if _, perr := proofcontract.Validate(verdictText, mergerRole); perr != nil {
					note := fmt.Sprintf("merger: proof contract gate red — %v", perr)
					applied, err := parkMergerConflict(ctx, pool, m.agentID, m.taskID, m.marker, note)
					if err != nil {
						log.Printf("pipeline: merger: proof-contract park %s: %v", m.taskID, err)
						continue
					}
					if applied {
						label := m.title
						if label == "" {
							label = TaskTitle(ctx, pool, m.taskID)
						}
						notifyTaskf(ctx, pool, m.taskID, "🆘 Proof contract — %s: the merge agent resolved the conflict but its proof did not match a named protocol. Conflicting files:\n%s\nParked for you — the resolution needs a named probe or a human.\nViolation: %v",
							label, strings.Join(m.marker.Files, "\n"), perr)
						fan.notify(ctx, pool, m.taskID, fmt.Sprintf("The merge agent's resolution proof did not match a named protocol: %v", perr))
						log.Printf("pipeline: merger: proof contract rejected %s (%s): %v — parked", m.taskID, m.agentID, perr)
					}
					killReviewerPane(sessionName, m.session, m.window, killWindow)
					continue
				}
			}
			// The host owns the PR comment: the guest has no GitHub credential.
			// Post BEFORE consuming the episode, matching the reviewer verdict
			// path — a crash between the two heals on the next tick, while the
			// other order would lose the comment as the agent retires.
			PostMergeProposalComment(ctx, pool, g, m.taskID, m.agentID, verdictText)
			applied, err := applyMergerMerged(ctx, pool, m.agentID, m.taskID, m.marker)
			if err != nil {
				log.Printf("pipeline: merger: apply merged verdict %s: %v", m.taskID, err)
				continue
			}
			if applied {
				label := m.title
				if label == "" {
					label = TaskTitle(ctx, pool, m.taskID)
				}
				notifyTaskf(ctx, pool, m.taskID, "🔀 Conflicts resolved — %s: the merge agent resolved the conflict (attempt %d) — back in the merge queue. No action needed.",
					label, m.marker.Attempt)
				log.Printf("pipeline: merger: verdict merged on %s (%s) — merge path resumes", m.taskID, m.agentID)
			}
		case VerdictNeedsHuman:
			note := "merger: semantic conflict or failing proofs after resolution — needs human"
			applied, err := parkMergerConflict(ctx, pool, m.agentID, m.taskID, m.marker, note)
			if err != nil {
				log.Printf("pipeline: merger: park %s: %v", m.taskID, err)
				continue
			}
			if applied {
				label := m.title
				if label == "" {
					label = TaskTitle(ctx, pool, m.taskID)
				}
				notifyTaskf(ctx, pool, m.taskID, "🆘 Merge conflicts — %s: the merge agent could not resolve the conflicts on branch %s. Conflicting files:\n%s\nParked for you — resolve by hand or re-approve.",
					label, m.marker.Branch, strings.Join(m.marker.Files, "\n"))
				fan.notify(ctx, pool, m.taskID, fmt.Sprintf("The merge agent could not resolve the rebase conflict on branch %s.", m.marker.Branch))
				log.Printf("pipeline: merger: verdict needs_human on %s (%s) — parked", m.taskID, m.agentID)
			}
		}
		killReviewerPane(sessionName, m.session, m.window, killWindow)
	}
	return nil
}

// resolveMergersSQL drives the human-triggered resolve-session verdict pass.
// A resolve session is a live merger on a parked task whose latest 'merge'
// marker starts with "resolve ". It is NOT an armed conflict episode (no
// merge_conflict JSON, task is pending_approval), so the conflict verdict
// pass would never see it.
const resolveMergersSQL = `
SELECT a.id, a.tmux_session, a.instance_ref, t.id, t.title, m.content
FROM agents a
JOIN tasks t ON t.id = a.task_id
JOIN LATERAL (
    SELECT content FROM task_context
    WHERE task_id = t.id AND kind = 'merge' AND content LIKE 'resolve %'
    ORDER BY created_at DESC LIMIT 1
) m ON TRUE
WHERE a.role = '` + mergerRole + `'
  AND a.status <> 'dead'
  AND t.status = 'pending_approval'`

type liveResolveSession struct {
	agentID, session, window, taskID, title, marker string
}

// frozenResolveSessionsSQL is the resolve arm of the freeze watchdog: a live
// resolve session (a merger on a pending_approval task whose newest 'merge'
// marker starts with "resolve ") that has been silent on both liveness
// channels past the freeze bounds. The task is already at the human gate, so
// the arm retires the leg and releases its lock instead of parking again.
const frozenResolveSessionsSQL = `
SELECT a.id, a.tmux_session, a.instance_ref, t.id, t.title
FROM agents a
JOIN tasks t ON t.id = a.task_id
JOIN LATERAL (
    SELECT content FROM task_context
    WHERE task_id = t.id AND kind = 'merge' AND content LIKE 'resolve %'
    ORDER BY created_at DESC LIMIT 1
) m ON TRUE
WHERE a.role = '` + mergerRole + `'
  AND a.status <> 'dead'
  AND t.status = 'pending_approval'` + FreezeFilterSQL

// mergerResolveVerdictPass consumes a resolve session once its outbox carries
// the merger verdict. The host posts the proposal (the guest has no GitHub
// credential), retires the leg and releases its task lock. A merged verdict
// leaves the task parked pending_approval — the resolve verb's contract is
// to prepare the branch, not to approve or merge it; the operator still runs
// the normal approve path afterwards.
func mergerResolveVerdictPass(ctx context.Context, pool *pgxpool.Pool, sessionName string, killWindow func(session, windowID string) error, fan parkFanout, g GhRunner) error {
	rows, err := pool.Query(ctx, resolveMergersSQL)
	if err != nil {
		return err
	}
	var sessions []liveResolveSession
	for rows.Next() {
		var s liveResolveSession
		if err := rows.Scan(&s.agentID, &s.session, &s.window, &s.taskID, &s.title, &s.marker); err != nil {
			rows.Close()
			return err
		}
		sessions = append(sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, s := range sessions {
		verdict, proof, found, malformed := latestMergeVerdict(ctx, pool, s.agentID)
		if malformed {
			log.Printf("pipeline: merger: resolve session %s emitted a malformed VERDICT line — waiting for a well-formed one", s.agentID)
		}
		if !found {
			continue
		}
		label := s.title
		if label == "" {
			label = TaskTitle(ctx, pool, s.taskID)
		}
		switch verdict {
		case VerdictMerged:
			PostMergeProposalComment(ctx, pool, g, s.taskID, s.agentID, proof)
			retireMerger(ctx, pool, s.agentID)
			notifyTaskf(ctx, pool, s.taskID, "🔧 Resolve session finished — %s: the session resolved the branch and returned its merge proposal for the host to post on the PR. The task stays parked; approve when you are ready to re-run the merge gate.", label)
			log.Printf("pipeline: merger: resolve verdict merged on %s (%s) — session retired, task still parked", s.taskID, s.agentID)
		case VerdictNeedsHuman:
			retireMerger(ctx, pool, s.agentID)
			notifyTaskf(ctx, pool, s.taskID, "🆘 Resolve session needs you — %s: the session could not finish the resolution mechanically; the task is still parked for you.", label)
			fan.notify(ctx, pool, s.taskID, "The resolve session could not finish the resolution mechanically — the task remains parked for a human.")
			log.Printf("pipeline: merger: resolve verdict needs_human on %s (%s) — session retired, task still parked", s.taskID, s.agentID)
		}
		killReviewerPane(sessionName, s.session, s.window, killWindow)
	}
	return nil
}

func scanLiveMergers(ctx context.Context, pool *pgxpool.Pool, sql string, args []any) ([]liveMerger, error) {
	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var mergers []liveMerger
	for rows.Next() {
		var m liveMerger
		var raw string
		if err := rows.Scan(&m.agentID, &m.session, &m.window, &m.taskID, &m.title, &m.runnerType, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &m.marker); err != nil {
			return nil, fmt.Errorf("parsing merge conflict marker %s: %w", m.taskID, err)
		}
		mergers = append(mergers, m)
	}
	return mergers, rows.Err()
}

// latestMergeVerdict scans the merger's newest assistant outbox rows,
// newest first; the first well-formed verdict wins. It also returns that
// row's full text — the merge proposal the host posts on the PR.
func latestMergeVerdict(ctx context.Context, pool *pgxpool.Pool, agentID string) (verdict, text string, found, malformed bool) {
	rows, err := pool.Query(ctx, `
		SELECT content->>'text' FROM agent_outbox
		WHERE agent_id = $1 AND content ? 'text'
		ORDER BY created_at DESC LIMIT 10
	`, agentID)
	if err != nil {
		return "", "", false, false
	}
	defer rows.Close()
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return "", "", false, false
		}
		if v, ok := ParseMergeVerdict(body); ok {
			return v, body, true, malformed
		}
		if HasMalformedVerdictLine(body) {
			malformed = true
		}
	}
	return "", "", false, malformed
}

// applyMergerMerged consumes the episode (verdict row + retire) after a
// merged verdict. The queue entry is already 'pending' (the conflict arm
// released it) — the next merge pass re-runs the normal path: fetch →
// rebase (clean now) → lease push → CI gate → squash. No merge code runs
// here; the queue entry stays the source of truth.
func applyMergerMerged(ctx context.Context, pool *pgxpool.Pool, agentID, taskID string, marker mergeConflictMarker) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	// Guard on the task still being ready_to_merge: a late verdict on an
	// episode that raced to a park is recorded as a no-op.
	var status string
	if err := tx.QueryRow(ctx, `SELECT status FROM tasks WHERE id = $1 FOR UPDATE`, taskID).Scan(&status); err != nil {
		return false, err
	}
	if status != "ready_to_merge" {
		tx.Rollback(ctx)
		retireMerger(ctx, pool, agentID)
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, agentID, mergeVerdictKind, marker.episodeLabel()); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE agents SET status='dead', last_seen=NOW() WHERE id=$1 AND status <> 'dead'`, agentID)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM merger_locks WHERE task_id=$1 AND (agent_id=$2 OR $2 = '')`, taskID, agentID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// parkMergerConflict is the merger episode's needs-human landing (verdict,
// watchdog and stale-park all land here): one tx that parks the task
// (guarded ready_to_merge), consumes the marker, conflicts the released
// pending entry with the marker's files, and retires the agent. The
// guarded entry UPDATE never touches a 'merging' entry a processor holds —
// processors guard on task status, which this tx flips atomically with the
// entry, so a merge can never complete behind a needs-human verdict.
func parkMergerConflict(ctx context.Context, pool *pgxpool.Pool, agentID, taskID string, marker mergeConflictMarker, note string) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE tasks SET status = 'pending_approval'
		WHERE id = $1 AND status = 'ready_to_merge'
	`, taskID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		tx.Rollback(ctx)
		if agentID != "" {
			retireMerger(ctx, pool, agentID)
		}
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		VALUES ($1, $2, $3, $4)
	`, taskID, agentID, mergeVerdictKind, marker.episodeLabel()); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE merge_queue
		SET    status = 'conflict', conflict_files = $2, completed_at = NOW()
		WHERE  task_id = $1 AND status = 'pending'
	`, taskID, marker.Files); err != nil {
		return false, err
	}
	if agentID != "" {
		if _, err := tx.Exec(ctx, `UPDATE agents SET status='dead', last_seen=NOW() WHERE id=$1 AND status <> 'dead'`, agentID); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM merger_locks WHERE task_id=$1 AND (agent_id=$2 OR $2 = '')`, taskID, agentID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	db.AddObservation(pool, taskID, "merger", note)
	return true, nil
}

// closeMergerEpisodeTx is the terminal landing for an egress-stopped merger:
// the task is going failed, so the episode must not leave a pending
// merge_queue row to churn or an unconsumed marker that a later re-approval
// could spawn. Consume the marker, fail the released entry, and drop the dead
// leg's lock in the same tx as the retire.
func closeMergerEpisodeTx(ctx context.Context, tx pgx.Tx, agentID, taskID string, marker mergeConflictMarker, reason string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE merge_queue
		SET    status = 'failed', error_msg = $2, completed_at = NOW()
		WHERE  task_id = $1 AND status = 'pending'
	`, taskID, reason); err != nil {
		return err
	}
	if marker.EntryID != 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_context (task_id, agent_id, kind, content)
			VALUES ($1, $2, $3, $4)
		`, taskID, agentID, mergeVerdictKind, marker.episodeLabel()); err != nil {
			return err
		}
	}
	return releaseMergerLockTx(ctx, tx, taskID, agentID)
}

func retireMerger(ctx context.Context, pool *pgxpool.Pool, agentID string) {
	if _, err := pool.Exec(ctx, `UPDATE agents SET status='dead', last_seen=NOW() WHERE id=$1 AND status <> 'dead'`, agentID); err != nil {
		log.Printf("pipeline: merger: retire %s: %v", agentID, err)
	}
	releaseMergerLockByAgent(ctx, pool, agentID)
}

// ---- watchdog arm ----------------------------------------------------------

// mergerWatchdogPass handles both merger freeze shapes: a live merger on a
// ready_to_merge task with no outbox activity AND no transcript growth for
// longer than the idle bound, past the spawn grace (same freeze definition
// as reviewers/fixers, MAQ-31). Unlike reviewer/fixer freezes the conflict
// arm still lands needs-human (parkMergerConflict): the money path keeps its
// human gate, and the conflicted queue entry + marker preserve the episode
// for a hand-resolve or re-approve. The resolve arm (pending_approval) is
// already at that gate: it retires the frozen leg, releases the lock and
// leaves the task parked for a manual re-run.
func mergerWatchdogPass(ctx context.Context, pool *pgxpool.Pool, idle, spawn time.Duration, sessionName string, killWindow func(session, windowID string) error, fan parkFanout) error {
	mergers, err := scanLiveMergers(ctx, pool, liveMergersSQL+FreezeFilterSQL, []any{idle.Seconds(), spawn.Seconds()})
	if err != nil {
		return err
	}
	for _, m := range mergers {
		note := fmt.Sprintf("watchdog: merger frozen — %s — needs human", freezeCause(idle, spawn))
		applied, err := parkMergerConflict(ctx, pool, m.agentID, m.taskID, m.marker, note)
		if err != nil {
			return err
		}
		if applied {
			label := m.title
			if label == "" {
				label = TaskTitle(ctx, pool, m.taskID)
			}
			log.Printf("pipeline: merger: watchdog retired stalled merger %s on %s → needs_human", m.agentID, m.taskID)
			notifyTaskf(ctx, pool, m.taskID, "🆘 Merge agent silent — %s: went silent (~%s with no activity) mid-resolution — parked for you. Resolve by hand or re-approve.",
				label, DurHuman(idle))
			fan.notify(ctx, pool, m.taskID, "The merge agent froze mid-conflict-resolution — parked until a human decides.")
			killReviewerPane(sessionName, m.session, m.window, killWindow)
		}
	}
	return mergerResolveWatchdogPass(ctx, pool, idle, spawn, sessionName, killWindow, fan)
}

// mergerResolveWatchdogPass retires a frozen resolve session. Resolve's
// target is pending_approval (the human gate), so there is no further park:
// release the merger lock and leave the task parked with a notify naming the
// manual retry (re-run resolve) as the recovery path.
func mergerResolveWatchdogPass(ctx context.Context, pool *pgxpool.Pool, idle, spawn time.Duration, sessionName string, killWindow func(session, windowID string) error, fan parkFanout) error {
	rows, err := pool.Query(ctx, frozenResolveSessionsSQL, idle.Seconds(), spawn.Seconds())
	if err != nil {
		return err
	}
	var sessions []liveResolveSession
	for rows.Next() {
		var s liveResolveSession
		if err := rows.Scan(&s.agentID, &s.session, &s.window, &s.taskID, &s.title); err != nil {
			rows.Close()
			return err
		}
		sessions = append(sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, s := range sessions {
		label := s.title
		if label == "" {
			label = TaskTitle(ctx, pool, s.taskID)
		}
		retireMerger(ctx, pool, s.agentID)
		killReviewerPane(sessionName, s.session, s.window, killWindow)
		notifyTaskf(ctx, pool, s.taskID, "🆘 Resolve session silent — %s: went silent (~%s with no activity) mid-resolution. The task stays parked; re-run the resolve command when you are ready.",
			label, DurHuman(idle))
		fan.notify(ctx, pool, s.taskID, fmt.Sprintf("The resolve session on %s froze — the task remains parked; re-run resolve to retry.", label))
		log.Printf("pipeline: merger: watchdog retired stalled resolve session %s on %s — task stays pending_approval", s.agentID, s.taskID)
	}
	return nil
}
