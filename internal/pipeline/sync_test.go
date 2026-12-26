package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func seedMappedTask(t *testing.T, pool *pgxpool.Pool, taskID, status, issueID, pend, last string, attempts int, nextInSecs float64) {
	t.Helper()
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ($1, $2, $3)`, taskID, "task "+taskID, status)
	execOK(t, pool, `
		INSERT INTO ticket_issue_map
		       (issue_id, issue_key, team_id, task_id, pending_state, last_synced_state, attempts, next_attempt_at)
		VALUES ($1, $2, 'team-maq', $3, NULLIF($4, ''), NULLIF($5, ''), $6, NOW() + make_interval(secs => $7))`,
		issueID, "MAQ-"+issueID, taskID, pend, last, attempts, nextInSecs)
}

func mapRow(t *testing.T, pool *pgxpool.Pool, issueID string) (pend, last *string, attempts int, next time.Time, synced *time.Time) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT pending_state, last_synced_state, attempts, next_attempt_at, synced_at
		FROM ticket_issue_map WHERE issue_id = $1`, issueID,
	).Scan(&pend, &last, &attempts, &next, &synced)
	if err != nil {
		t.Fatalf("map row %s: %v", issueID, err)
	}
	return
}

func TestSync_DerivedState(t *testing.T) {
	cases := map[string]Column{
		"ready":            ColInProgress,
		"claimed":          ColInProgress,
		"review":           ColInReview,
		"pending_approval": ColNeedsHuman,
		"failed":           ColNeedsHuman,
		"done":             ColDone,
	}
	for status, want := range cases {
		got, ok := DerivedState(status, false)
		if !ok || got != want {
			t.Errorf("DerivedState(%q, false) = (%v, %v), want (%v, true)", status, got, ok, want)
		}
	}
	// MAQ-326 finding B: ready_to_merge promises a mergeable PR. Without a
	// recorded pr_url the honest mirror is In Review (approval banked,
	// artifact pending); with one it is Ready to Merge.
	if got, ok := DerivedState("ready_to_merge", false); !ok || got != ColInReview {
		t.Errorf("DerivedState(ready_to_merge, false) = (%v, %v), want (In Review, true)", got, ok)
	}
	if got, ok := DerivedState("ready_to_merge", true); !ok || got != ColReadyToMerge {
		t.Errorf("DerivedState(ready_to_merge, true) = (%v, %v), want (Ready to Merge, true)", got, ok)
	}
	if got, ok := DerivedState("pending", false); ok {
		t.Errorf("DerivedState(pending) = (%v, true), want unmapped (ok=false)", got)
	}
}

// TestSync_InfraFailedParksBacklog (MAQ-466): an infrastructure stop is not
// a human gate and must not be left In Progress. The card goes to Backlog so
// the promoter/bridge can re-run it without a hand repair.
func TestSync_InfraFailedParksBacklog(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{cols: fullCols()}
	seedMappedTask(t, pool, "tsk-infra", "failed", "uuid-infra", "", ColInProgress.String(), 0, -5)
	execOK(t, pool, `UPDATE tasks SET metadata = '{"stop_reason":"infra","infra_cause":"egress_loss"}' WHERE id = 'tsk-infra'`)

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 1 {
		t.Fatalf("pushed=%d err=%v, want 1/nil", n, err)
	}
	if len(fake.updates) != 1 || fake.updates[0].issueID != "uuid-infra" || fake.updates[0].columnID != "s-b" {
		t.Fatalf("updates = %+v, want one push of uuid-infra to Backlog (s-b)", fake.updates)
	}
	pend, last, _, _, _ := mapRow(t, pool, "uuid-infra")
	if pend == nil || *pend != ColBacklog.String() || last == nil || *last != ColBacklog.String() {
		t.Fatalf("pend=%v last=%v, want both %q", pend, last, ColBacklog.String())
	}
}

func TestSync_PushesDueRow(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{cols: fullCols()}
	seedMappedTask(t, pool, "tsk-push", "review", "uuid-push", ColInReview.String(), "", 0, -5)

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if n != 1 {
		t.Fatalf("pushed %d rows, want 1", n)
	}
	if len(fake.updates) != 1 || fake.updates[0].issueID != "uuid-push" || fake.updates[0].columnID != "s-ir" {
		t.Fatalf("updates = %+v, want one push of uuid-push to s-ir", fake.updates)
	}
	pend, last, attempts, _, synced := mapRow(t, pool, "uuid-push")
	if last == nil || *last != ColInReview.String() {
		t.Errorf("last_synced_state = %v, want %q", last, ColInReview.String())
	}
	if attempts != 0 {
		t.Errorf("attempts = %d, want 0 after success", attempts)
	}
	if synced == nil {
		t.Error("synced_at not stamped")
	}
	if pend == nil || *pend != ColInReview.String() {
		t.Errorf("pending_state = %v, want unchanged %q", pend, ColInReview.String())
	}
}

func TestSync_DerivedOverwriteRule(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{cols: fullCols()}

	// (a) Explicit unsynced pending wins over the derived value.
	seedMappedTask(t, pool, "tsk-explicit", "review", "uuid-explicit", ColChangesRequested.String(), ColInReview.String(), 0, -5)
	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 1 {
		t.Fatalf("(a) pushed=%d err=%v, want 1/nil", n, err)
	}
	if len(fake.updates) != 1 || fake.updates[0].columnID != "s-cr" {
		t.Errorf("(a) updates = %+v, want the explicit Changes Requested push", fake.updates)
	}
	pend, last, _, _, _ := mapRow(t, pool, "uuid-explicit")
	if pend == nil || *pend != ColChangesRequested.String() || last == nil || *last != ColChangesRequested.String() {
		t.Errorf("(a) pend=%v last=%v, want both Changes Requested", pend, last)
	}

	// (b) Already-synced pending is replaced by the newer derived value.
	// Note: row (a) also re-derives here by design (AC 16): its explicit
	// push is now synced (pend==last) and its task is still 'review', so
	// 'In Review' takes over. Assert the full push set, order-agnostic.
	seedMappedTask(t, pool, "tsk-derived", "done", "uuid-derived", ColInReview.String(), ColInReview.String(), 0, -5)
	mark := len(fake.updates) // (a)'s pushes stay recorded; slice them off
	n, err = ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 2 {
		t.Fatalf("(b) pushed=%d err=%v, want 2/nil", n, err)
	}
	bUpdates := fake.updates[mark:]
	got := map[string]bool{}
	for _, u := range bUpdates {
		got[u.columnID] = true
	}
	if len(bUpdates) != 2 || !got["s-d"] || !got["s-ir"] {
		t.Errorf("(b) updates = %+v, want {s-d (uuid-derived), s-ir (uuid-explicit re-derived)}", bUpdates)
	}
	pend, last, _, _, _ = mapRow(t, pool, "uuid-derived")
	if pend == nil || *pend != ColDone.String() || last == nil || *last != ColDone.String() {
		t.Errorf("(b) pend=%v last=%v, want both Done", pend, last)
	}
}

// TestSync_ReadyToMergeNeedsPR (MAQ-326 finding B): the board only promises
// Ready to Merge when the PR exists. A ready_to_merge task whose pr_url is
// not yet stamped derives In Review — no push when the card already sits
// there from the review stint; the moment pr_url lands, the derived column
// advances and the push fires.
func TestSync_ReadyToMergeNeedsPR(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cols := fullCols()
	cols[ColReadyToMerge] = "s-rtm"
	fake := &fakeTickets{cols: cols}

	// Approved, PR not materialised yet (the drainer is between legs): the
	// card stays In Review — honestly, since no PR exists anywhere.
	seedMappedTask(t, pool, "tsk-rtm", "ready_to_merge", "uuid-rtm", "", ColInReview.String(), 0, -5)
	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 0 {
		t.Fatalf("pushed=%d err=%v, want 0/nil (card must not promise a PR that does not exist)", n, err)
	}
	if len(fake.updates) != 0 {
		t.Fatalf("pr-less ready_to_merge was pushed as Ready to Merge: %+v", fake.updates)
	}

	// The drainer stamps pr_url → the next tick advances the card.
	execOK(t, pool, `UPDATE tasks SET pr_url = 'https://github.com/o/r/pull/1', pr_state = 'open'
		WHERE id = 'tsk-rtm'`)
	n, err = ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 1 {
		t.Fatalf("pushed=%d err=%v, want 1/nil after pr_url landed", n, err)
	}
	if len(fake.updates) != 1 || fake.updates[0].issueID != "uuid-rtm" || fake.updates[0].columnID != "s-rtm" {
		t.Fatalf("updates = %+v, want one push of uuid-rtm to s-rtm", fake.updates)
	}
	pend, last, _, _, _ := mapRow(t, pool, "uuid-rtm")
	if pend == nil || *pend != ColReadyToMerge.String() || last == nil || *last != ColReadyToMerge.String() {
		t.Fatalf("pend=%v last=%v, want both Ready to Merge", pend, last)
	}
}

func TestSync_BackoffOnFailure(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{
		cols:   map[Column]string{ColInReview: "s-ir"},
		updErr: errors.New("provider 502: upstream unavailable"),
	}
	seedMappedTask(t, pool, "tsk-boom", "review", "uuid-boom", ColInReview.String(), "", 0, -5)

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil {
		t.Fatalf("ReconcileOnce: %v (row errors must be bookkept, not returned)", err)
	}
	if n != 0 {
		t.Errorf("pushed=%d, want 0", n)
	}
	if len(fake.updates) != 1 {
		t.Fatalf("the push must still have been attempted: %+v", fake.updates)
	}
	_, last, attempts, next, _ := mapRow(t, pool, "uuid-boom")
	if last != nil {
		t.Errorf("last_synced_state = %v, want unchanged NULL", last)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
	if delay := time.Until(next); delay < 12*time.Second || delay > 18*time.Second {
		t.Errorf("next_attempt_at in %s, want ~15s (15 s base)", delay)
	}

	// Not due yet: the second tick must not re-attempt.
	n, err = ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 0 {
		t.Fatalf("second tick: pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.updates) != 1 {
		t.Errorf("second tick re-attempted a backoff row: %+v", fake.updates)
	}
	if _, _, attempts, _, _ = mapRow(t, pool, "uuid-boom"); attempts != 1 {
		t.Errorf("attempts after skipped tick = %d, want still 1", attempts)
	}
}

func TestSync_SkipsUnmappedStatus(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{cols: map[Column]string{ColInProgress: "s-ip"}}
	seedMappedTask(t, pool, "tsk-skip", "pending", "uuid-skip", "", "", 0, -5)

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 0 {
		t.Fatalf("pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.updates) != 0 {
		t.Errorf("unmapped status was pushed: %+v", fake.updates)
	}
	pend, last, _, _, _ := mapRow(t, pool, "uuid-skip")
	if pend != nil || last != nil {
		t.Errorf("row touched on skip: pend=%v last=%v, want both NULL", pend, last)
	}
}

func TestSync_SkipsNonCanonicalPending(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{cols: fullCols()}
	seedMappedTask(t, pool, "tsk-weird", "review", "uuid-weird", "Code Review", "", 0, -5)

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 0 {
		t.Fatalf("pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.updates) != 0 {
		t.Errorf("non-canonical pending was pushed: %+v", fake.updates)
	}
	pend, last, _, _, _ := mapRow(t, pool, "uuid-weird")
	if pend == nil || *pend != "Code Review" || last != nil {
		t.Errorf("row mutated on non-canonical pending: pend=%v last=%v, want pend kept, last NULL", pend, last)
	}
}

// syncedPR reads ticket_issue_map.pr_url_synced for the issue.
func syncedPR(t *testing.T, pool *pgxpool.Pool, issueID string) *string {
	t.Helper()
	var synced *string
	if err := pool.QueryRow(context.Background(),
		`SELECT pr_url_synced FROM ticket_issue_map WHERE issue_id = $1`, issueID,
	).Scan(&synced); err != nil {
		t.Fatalf("pr_url_synced %s: %v", issueID, err)
	}
	return synced
}

// TestSync_IssueLinkExactlyOnce (MAQ-10): the PR URL is pushed to the issue
// exactly once per URL; later ticks and unchanged URLs never re-write.
func TestSync_IssueLinkExactlyOnce(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{}
	seedMappedTask(t, pool, "tsk-link", "review", "uuid-link", "", "", 0, -5)

	// (a) No PR yet: nothing pushed, nothing booked.
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("(a) pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.links) != 0 {
		t.Fatalf("(a) links = %+v, want none", fake.links)
	}

	// (b) PR opens: exactly one push, bookkeeping stamped.
	const pr1 = "https://github.com/maquinista-labs/maquinista/pull/11"
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-link", pr1)
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 1 {
		t.Fatalf("(b) pushed=%d err=%v, want 1/nil", n, err)
	}
	if len(fake.links) != 1 || fake.links[0].issueID != "uuid-link" || fake.links[0].url != pr1 {
		t.Fatalf("(b) links = %+v, want one push of %s", fake.links, pr1)
	}
	if got := syncedPR(t, pool, "uuid-link"); got == nil || *got != pr1 {
		t.Fatalf("(b) pr_url_synced = %v, want %q", got, pr1)
	}

	// (c) Idempotent across ticks: unchanged URL → no further writes.
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("(c) pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.links) != 1 {
		t.Fatalf("(c) links = %+v, want still exactly 1 (no comment spam)", fake.links)
	}

	// (d) New PR on the task: exactly one more push.
	const pr2 = pr1 + "x"
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-link", pr2)
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 1 {
		t.Fatalf("(d) pushed=%d err=%v, want 1/nil", n, err)
	}
	if len(fake.links) != 2 || fake.links[1].url != pr2 {
		t.Fatalf("(d) links = %+v, want second push of %s", fake.links, pr2)
	}
}

// TestSync_IssueLinkRetriesAfterFailure: a provider failure is logged and the
// row stays unsynced, so the next tick retries — still exactly one successful
// write per URL.
func TestSync_IssueLinkRetriesAfterFailure(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const pr = "https://github.com/maquinista-labs/maquinista/pull/12"
	fake := &fakeTickets{linkErr: errors.New("linear down")}
	seedMappedTask(t, pool, "tsk-linkretry", "review", "uuid-linkretry", "", "", 0, -5)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-linkretry", pr)

	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("failed tick: pushed=%d err=%v, want 0/nil", n, err)
	}
	if got := syncedPR(t, pool, "uuid-linkretry"); got != nil {
		t.Fatalf("pr_url_synced = %v, want NULL after failed push", got)
	}

	fake.linkErr = nil
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 1 {
		t.Fatalf("retry tick: pushed=%d err=%v, want 1/nil", n, err)
	}
	if got := syncedPR(t, pool, "uuid-linkretry"); got == nil || *got != pr {
		t.Fatalf("pr_url_synced = %v, want %q", got, pr)
	}

	// And a third tick stays quiet.
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("post-success tick: pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.links) != 2 { // failed attempt + successful retry
		t.Fatalf("links = %+v, want 2 attempts total", fake.links)
	}
}

// drainedPR reads ticket_issue_map.pr_url_sync_failed for the issue.
func drainedPR(t *testing.T, pool *pgxpool.Pool, issueID string) *string {
	t.Helper()
	var failed *string
	if err := pool.QueryRow(context.Background(),
		`SELECT pr_url_sync_failed FROM ticket_issue_map WHERE issue_id = $1`, issueID,
	).Scan(&failed); err != nil {
		t.Fatalf("pr_url_sync_failed %s: %v", issueID, err)
	}
	return failed
}

// TestSync_IssueLinkDrainsArchivedCard (MAQ-329): an archived card hard-
// rejects commentCreate ("Entity not found: Issue") while issue(id:) still
// resolves it. The probe confirms archived → the row drains for this URL and
// the 10 s tick never re-charges the failure (MAQ-269's ~2-day storm); a
// DIFFERENT pr_url later still gets a fresh attempt.
func TestSync_IssueLinkDrainsArchivedCard(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const pr = "https://github.com/maquinista-labs/maquinista/pull/13"
	fake := &fakeTickets{
		linkErr:  errors.New("pipeline: linear api error: Entity not found: Issue"),
		archived: map[string]bool{"uuid-drain": true},
	}
	seedMappedTask(t, pool, "tsk-drain", "done", "uuid-drain", "", "", 0, -5)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-drain", pr)

	// Tick 1: write fails, the probe verdict is archived, the row drains.
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("tick 1: pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.probes) != 1 || fake.probes[0] != "uuid-drain" {
		t.Fatalf("probes = %v, want exactly one archival probe", fake.probes)
	}
	if got := syncedPR(t, pool, "uuid-drain"); got != nil {
		t.Errorf("pr_url_synced = %v, want NULL (the write never landed)", got)
	}
	if got := drainedPR(t, pool, "uuid-drain"); got == nil || *got != pr {
		t.Fatalf("pr_url_sync_failed = %v, want %q", got, pr)
	}

	// Tick 2: drained — no re-attempt, no re-probe. The storm is gone.
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("tick 2: pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.links) != 1 || len(fake.probes) != 1 {
		t.Errorf("tick 2 re-charged a drained row: links=%d probes=%d, want 1/1", len(fake.links), len(fake.probes))
	}

	// A NEW pr_url on the same task selects fresh — the drain is per-URL.
	const pr2 = pr + "x"
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-drain", pr2)
	fake.linkErr = nil
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 1 {
		t.Fatalf("tick 3: pushed=%d err=%v, want 1/nil (new URL must not inherit the drain)", n, err)
	}
	if got := syncedPR(t, pool, "uuid-drain"); got == nil || *got != pr2 {
		t.Errorf("pr_url_synced = %v, want %q", got, pr2)
	}
}

// TestSync_IssueLinkDrainsGoneCard: a deleted card (probe reports
// ErrIssueGone) is equally unwritable — drained, not retried.
func TestSync_IssueLinkDrainsGoneCard(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const pr = "https://github.com/maquinista-labs/maquinista/pull/14"
	fake := &fakeTickets{
		linkErr:  errors.New("pipeline: linear api error: Entity not found: Issue"),
		probeErr: ErrIssueGone,
	}
	seedMappedTask(t, pool, "tsk-gone", "done", "uuid-gone", "", "", 0, -5)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-gone", pr)

	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("tick 1: pushed=%d err=%v, want 0/nil", n, err)
	}
	if got := drainedPR(t, pool, "uuid-gone"); got == nil || *got != pr {
		t.Fatalf("pr_url_sync_failed = %v, want %q (gone card drains)", got, pr)
	}
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("tick 2: pushed=%d err=%v, want 0/nil", n, err)
	}
	if len(fake.links) != 1 {
		t.Errorf("links = %+v, want no re-attempt after the drain", fake.links)
	}
}

// TestSync_IssueLinkProbeUncertainKeepsRetrying: a probe failure (transport,
// auth) is no verdict — the row stays transient-retryable, and once the
// provider recovers the link lands normally.
func TestSync_IssueLinkProbeUncertainKeepsRetrying(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const pr = "https://github.com/maquinista-labs/maquinista/pull/15"
	fake := &fakeTickets{
		linkErr:  errors.New("pipeline: linear api error: Entity not found: Issue"),
		probeErr: errors.New("linear 502"),
	}
	seedMappedTask(t, pool, "tsk-uncertain", "review", "uuid-uncertain", "", "", 0, -5)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-uncertain", pr)

	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 0 {
		t.Fatalf("tick 1: pushed=%d err=%v, want 0/nil", n, err)
	}
	if got := drainedPR(t, pool, "uuid-uncertain"); got != nil {
		t.Fatalf("pr_url_sync_failed = %v, want NULL (probe failure drains nothing)", got)
	}
	fake.linkErr, fake.probeErr = nil, nil
	if n, err := SyncIssueLinks(ctx, pool, fake); err != nil || n != 1 {
		t.Fatalf("tick 2: pushed=%d err=%v, want 1/nil (still retryable)", n, err)
	}
	if got := syncedPR(t, pool, "uuid-uncertain"); got == nil || *got != pr {
		t.Errorf("pr_url_synced = %v, want %q", got, pr)
	}
}

// TestSync_IssueLinkNoProbeKeepsRetrying pins the fallback for providers
// without the IssueArchivalProbe capability (the pre-MAQ-329 shape): the
// retry-on-next-tick contract survives verbatim, nothing drains.
func TestSync_IssueLinkNoProbeKeepsRetrying(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const pr = "https://github.com/maquinista-labs/maquinista/pull/16"
	bare := &bareTickets{linkErr: errors.New("pipeline: linear api error: Entity not found: Issue")}
	seedMappedTask(t, pool, "tsk-bare", "review", "uuid-bare", "", "", 0, -5)
	execOK(t, pool, `UPDATE tasks SET pr_url = $2 WHERE id = $1`, "tsk-bare", pr)

	if n, err := SyncIssueLinks(ctx, pool, bare); err != nil || n != 0 {
		t.Fatalf("tick 1: pushed=%d err=%v, want 0/nil", n, err)
	}
	if got := drainedPR(t, pool, "uuid-bare"); got != nil {
		t.Fatalf("pr_url_sync_failed = %v, want NULL (no probe capability, no drain)", got)
	}
	bare.linkErr = nil
	if n, err := SyncIssueLinks(ctx, pool, bare); err != nil || n != 1 {
		t.Fatalf("tick 2: pushed=%d err=%v, want 1/nil", n, err)
	}
	if got := syncedPR(t, pool, "uuid-bare"); got == nil || *got != pr {
		t.Errorf("pr_url_synced = %v, want %q", got, pr)
	}
}

// TestDerivedStateFor_InfraFailedIsBacklog (MAQ-466 review): the derived
// board helper is stopReason-aware so sync and the bridge's reclaim check
// agree that a failed infra stop settles in Backlog, not Needs Human.
func TestDerivedStateFor_InfraFailedIsBacklog(t *testing.T) {
	if got, ok := DerivedStateFor("failed", false, "infra"); !ok || got != ColBacklog {
		t.Fatalf("DerivedStateFor(failed, infra) = (%v, %v), want Backlog", got, ok)
	}
	if got, ok := DerivedStateFor("failed", false, ""); !ok || got != ColNeedsHuman {
		t.Fatalf("DerivedStateFor(failed, no stop_reason) = (%v, %v), want Needs Human", got, ok)
	}
}

// TestSync_DoesNotRegressDoneMapping (MAQ-466 review r3): a failed infra task
// whose card already reached Done must not be derived back to Backlog. The
// derivation would first yank the card out of Done, then overwrite
// last_synced_state, defeating the infra recovery's Done guard and letting a
// finished card be re-armed/promoted into duplicate work.
func TestSync_DoesNotRegressDoneMapping(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{cols: fullCols()}
	seedMappedTask(t, pool, "tsk-infra-done", "failed", "uuid-infra-done", "", ColDone.String(), 0, -5)
	execOK(t, pool, `UPDATE tasks SET metadata = '{"stop_reason":"infra","infra_cause":"egress_loss"}' WHERE id = 'tsk-infra-done'`)

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != 0 {
		t.Fatalf("pushed=%d err=%v, want 0/nil (Done is terminal)", n, err)
	}
	if len(fake.updates) != 0 {
		t.Fatalf("finished card was regressed: %+v", fake.updates)
	}
	pend, last, _, _, _ := mapRow(t, pool, "uuid-infra-done")
	if pend != nil {
		t.Errorf("pending_state = %v, want unchanged NULL", pend)
	}
	if last == nil || *last != ColDone.String() {
		t.Errorf("last_synced_state = %v, want unchanged %q", last, ColDone.String())
	}
}

// TestSync_InfraFailedRequeueRepairsPriority pins the MAQ-489 terminal-infra
// requeue: the card keeps the human/live priority, pushed work floors at p2,
// and no requeue is allowed to land at p0 (No priority), where neither the
// promoter nor idle-fill can see it.
func TestSync_InfraFailedRequeueRepairsPriority(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	fake := &fakeTickets{
		cols: fullCols(),
		priorities: map[string]int{
			"uuid-keep": 1, // already p1: preserve, no write
			"uuid-p3pr": 3, // pushed work: floor at p2
			"uuid-p0pr": 0, // no priority + PR: floor at p2
			"uuid-p0":   0, // no priority, no artifact: idle-fill shelf, never p0
			"uuid-p4pr": 4, // pushed work: floor at p2
			"uuid-branch": 3, // no PR, but the leg was in review: branch pushed
		},
	}
	type requeueCase struct {
		issueID string
		prURL   string
		board   int
		from    string
		want    int // -1 = must not be written
	}
	cases := []requeueCase{
		{"uuid-keep", "", 1, "", -1},
		{"uuid-p3pr", "https://github.com/o/r/pull/3", 3, "", 2},
		{"uuid-p0pr", "https://github.com/o/r/pull/4", 0, "", 2},
		{"uuid-p0", "", 0, "", InfraRequeueUntriagedPriority},
		{"uuid-p4pr", "https://github.com/o/r/pull/5", 4, "", 2},
		{"uuid-branch", "", 3, "review", 2},
	}
	for _, c := range cases {
		taskID := "tsk-" + c.issueID
		seedMappedTask(t, pool, taskID, "failed", c.issueID, "", ColInProgress.String(), 0, -5)
		execOK(t, pool, `
			UPDATE tasks
			SET metadata = jsonb_build_object('stop_reason', 'infra', 'board_priority', $2::int, 'infra_from_status', $4::text),
			    pr_url = $3
			WHERE id = $1`, taskID, c.board, c.prURL, c.from)
	}

	n, err := ReconcileOnce(ctx, pool, fake, "team-maq")
	if err != nil || n != len(cases) {
		t.Fatalf("pushed=%d err=%v, want %d/nil", n, err, len(cases))
	}

	got := map[string]int{}
	for _, p := range fake.priorityUpdates {
		got[p.issueID] = p.priority
	}
	for _, c := range cases {
		if c.want < 0 {
			if _, wrote := got[c.issueID]; wrote {
				t.Errorf("%s: priority rewritten to %d, want preserved without a write", c.issueID, got[c.issueID])
			}
			continue
		}
		if got[c.issueID] != c.want {
			t.Errorf("%s: requeue priority = %d, want %d", c.issueID, got[c.issueID], c.want)
		}
		if got[c.issueID] == 0 {
			t.Errorf("%s: requeue wrote p0 (No priority)", c.issueID)
		}
	}

	// Every case still reached Backlog: the priority repair must not replace
	// the state push.
	backlog := 0
	for _, u := range fake.updates {
		if u.columnID == "s-b" {
			backlog++
		}
	}
	if backlog != len(cases) {
		t.Fatalf("Backlog state pushes = %d, want %d", backlog, len(cases))
	}
}
