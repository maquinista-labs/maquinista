// Ready-to-merge silence belt (MAQ-318). The merge enqueue pass silently
// skips tasks that sit in `ready_to_merge` with an empty `pr_url` — by
// design (there is nothing to enqueue), but the skip itself is invisible:
// the MAQ-293 incident left a merged-ready task linked to nothing for 6+
// hours with zero logs. The pr-link sync's "synced N pr link(s)" line
// counted OTHER tasks; the unsynced one never appeared anywhere. This belt
// makes the stuck state LOUD: one ⏳ one-liner on the Pipeline topic per
// ready_to_merge stint past the bound — the silence is the bug, not the
// skip.
//
// The anchor is the stint's start — the newest `open_pr` intent's
// created_at (written in the same tx that landed the status, so it IS the
// entry time), falling back to the newest non-marker task_context row, then
// to the task's own created_at (a foreign flip with no context at all still
// alerts, anchored at creation). Exactly-once per stint rides the parkfanout
// marker shape: the claim is an INSERT of the anchor text as a
// 'readynopr' task_context row; a new stint moves the anchor and re-arms.
package pipeline

import (
	"context"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// readyNoPRAlertAfter is how long a task may sit ready_to_merge without a
// recorded PR before the belt speaks. A healthy open_pr drain takes
// seconds; 15 minutes means the PR leg is stuck (failing gh, no intent at
// all, a foreign head the branch match can't see).
const readyNoPRAlertAfter = 15 * time.Minute

// readyNoPRAlertKind is the task_context kind stamping this belt's dedup
// markers (same shape as parkFanoutKind).
const readyNoPRAlertKind = "readynopr"

// readyNoPRSelectSQL picks the stuck tasks: ready_to_merge, no pr_url, past
// the bound, and not yet alerted for THIS stint (the anchor text doubles as
// the marker content — a marker for a previous stint carries a different
// anchor and never blocks the current one).
const readyNoPRSelectSQL = `
WITH stint AS (
	SELECT t.id, t.title,
	       COALESCE(
	         (SELECT MAX(o.created_at)::text FROM task_outbox o
	          WHERE o.task_id = t.id AND o.kind = 'open_pr'),
	         (SELECT MAX(c.created_at)::text FROM task_context c
	          WHERE c.task_id = t.id AND c.kind <> $2),
	         t.created_at::text) AS anchor
	FROM   tasks t
	WHERE  t.status = 'ready_to_merge'
	  AND  COALESCE(t.pr_url, '') = ''
)
SELECT id, title, anchor
FROM   stint
WHERE  NOW() - anchor::timestamptz > make_interval(secs => $1)
  AND  NOT EXISTS (
       SELECT 1 FROM task_context m
       WHERE  m.task_id = stint.id AND m.kind = $2 AND m.content = anchor)`

// claimReadyNoPRAlert claims the right to alert the task's CURRENT stint:
// inserting the anchor as a marker row is the claim (one winner; a re-read
// of the same stint loses, a new stint's fresh anchor wins).
func claimReadyNoPRAlert(ctx context.Context, pool *pgxpool.Pool, taskID, anchor string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, kind, content)
		SELECT $1, $2, $3
		WHERE NOT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = $2 AND content = $3)
	`, taskID, readyNoPRAlertKind, anchor)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// readyNoPRAlertPass is the dispatch-loop arm: find, claim, notify. Notify-
// only by design — recovering is operator work (record the PR with
// `tasks set-pr`, or re-arm the merge leg); the belt exists so the stuck
// state is loud instead of invisible.
func readyNoPRAlertPass(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, readyNoPRSelectSQL,
		readyNoPRAlertAfter.Seconds(), readyNoPRAlertKind)
	if err != nil {
		return err
	}
	type stuck struct{ id, title, anchor string }
	var cands []stuck
	for rows.Next() {
		var s stuck
		if err := rows.Scan(&s.id, &s.title, &s.anchor); err != nil {
			rows.Close()
			return err
		}
		cands = append(cands, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, s := range cands {
		claimed, err := claimReadyNoPRAlert(ctx, pool, s.id, s.anchor)
		if err != nil {
			return err
		}
		if !claimed {
			continue // another pass owns this stint's note
		}
		NotifyTaskf(ctx, pool, s.id,
			"⏳ Ready to merge without PR — %s: no PR recorded for %s — the merge queue skips tasks without a PR link, so this was invisible. If a PR exists on GitHub, record it: `./maquinista tasks set-pr --id %s --url <pr-url>`; otherwise the open-PR leg is stuck (check orchestrator logs).",
			TaskTitle(ctx, pool, s.id), DurHuman(readyNoPRAlertAfter), s.id)
		log.Printf("pipeline: ready-no-pr alert: task %s stuck since %s", s.id, s.anchor)
	}
	return nil
}
