package pipeline

// ADR-0031 D4 (VG-4): assertion-removal tripwire.
//
// A round can evade the pseudo-assertion denylist (VG-3) by deleting the
// witnesses altogether — the paper's agents rewrote tests to pass the gate.
// Removing the witness must therefore be louder than the original violation:
// the merge gate scans the branch diff for removed assertion/test witness
// lines that the same diff does not replace, records a structured note naming
// every removed line, and blocks auto-merge until a reviewer or a human
// explicitly clears the removal for that commit.
//
// The detector stays deliberately unsound (VG-4 is a denylist, like VG-3):
// a clear is evidence that a human/reviewer looked, never proof that the
// remaining tests are meaningful. Every clear is recorded in task_context so
// the decision is auditable.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/git"
	"github.com/maquinista-labs/maquinista/internal/telemetry"
	"github.com/maquinista-labs/maquinista/internal/verification"
)

const (
	// assertionRemovalGateStep names the VG-4 leg in payloads and logs.
	assertionRemovalGateStep = "assertion-removal"
	// assertionRemovalNoteKind is the task_context ledger row carrying the
	// structured removal note the reviewer prompt renders.
	assertionRemovalNoteKind = "assertion_removal"
	// assertionRemovalClearKind records an explicit reviewer/human clear for
	// one commit SHA. A later push changes the SHA and must earn a new clear.
	assertionRemovalClearKind = "assertion_removal_clear"
	// assertionRemovalApprovalKind records the head a human approved. It binds
	// the approval to a tree instead of treating any non-null tasks.approved_by
	// as a blanket clear for every later commit of the task.
	assertionRemovalApprovalKind = "assertion_removal_approval"
)

// assertionRemovalNote is the structured reviewer note: the gated commit and
// every removed witness D4 matched. Stored as JSON in task_context.content so
// both the reviewer prompt and an operator can read exactly what disappeared.
type assertionRemovalNote struct {
	Kind    string                    `json:"kind"`
	SHA     string                    `json:"sha"`
	Base    string                    `json:"base,omitempty"`
	Removed []verification.PatternHit `json:"removed"`
}

// assertionRemovalClear is the explicit-clear audit row. Actor is a reviewer
// agent id or a human identity; Reason says what surface cleared it.
type assertionRemovalClear struct {
	Kind   string `json:"kind"`
	SHA    string `json:"sha"`
	Actor  string `json:"actor"`
	Reason string `json:"reason"`
}

// assertionRemovalApproval pins a human approval to the head it accepted.
// The gated merge may differ from this SHA after a rebase/merge-up; the clear
// is carried forward only when the gated diff removes no witness the approved
// head did not already remove.
type assertionRemovalApproval struct {
	Kind  string `json:"kind"`
	SHA   string `json:"sha"`
	Actor string `json:"actor"`
}

// scanAssertionRemovalAt scans ref's diff against baseRef for D4 hits.
func scanAssertionRemovalAt(worktreeDir, ref, baseRef string) ([]verification.PatternHit, error) {
	mb, err := git.MergeBase(worktreeDir, baseRef, ref)
	if err != nil {
		return nil, fmt.Errorf("assertion-removal gate: merge-base %s…%s: %w", baseRef, ref, err)
	}
	diff, err := git.DiffUnified(worktreeDir, mb, ref, 20)
	if err != nil {
		return nil, fmt.Errorf("assertion-removal gate: diff %s…%s: %w", mb, ref, err)
	}
	return verification.ScanAssertionRemovals(diff), nil
}

// runAssertionRemovalGate is the VG-4 merge-gate leg: block when the diff
// removes more test/assertion witnesses than it adds. The caller decides
// whether an explicit clear already covers this commit.
func runAssertionRemovalGate(worktreeDir, ref, baseRef string) (passed bool, gateCmd, output string, err error) {
	hits, err := scanAssertionRemovalAt(worktreeDir, ref, baseRef)
	if err != nil {
		return false, "", "", err
	}
	if len(hits) == 0 {
		return true, "", "", nil
	}
	return false, "assertion-removal scan", trimLines(renderAssertionRemovalHits(hits), maxBuildErrLines), nil
}

func renderAssertionRemovalHits(hits []verification.PatternHit) string {
	lines := make([]string, 0, len(hits))
	for _, h := range hits {
		lines = append(lines, fmt.Sprintf("%s:%d: [%s] %s — %s", h.File, h.Line, h.Rule, h.Detail, h.Text))
	}
	return strings.Join(lines, "\n")
}

// recordAssertionRemovalGateNote writes the structured note for the gate's
// gated commit. Best-effort: a ledger write failure never changes the block,
// and the gate output already names the removed lines. When the diff cannot
// be re-scanned the gate output itself becomes the note body so the reviewer
// still sees exactly what the gate saw.
func recordAssertionRemovalGateNote(ctx context.Context, pool *pgxpool.Pool, taskID string, entry *db.MergeQueueEntry, output string) {
	ref := "HEAD"
	sha := ""
	if entry.CommitSHA != nil && strings.TrimSpace(*entry.CommitSHA) != "" {
		sha, ref = strings.TrimSpace(*entry.CommitSHA), strings.TrimSpace(*entry.CommitSHA)
	} else if entry.WorktreeDir != "" {
		sha = verification.WorktreeHead(entry.WorktreeDir)
	}
	base := entry.BaseBranch
	if base == "" {
		base = "origin/main"
	} else if !strings.HasPrefix(base, "origin/") {
		base = "origin/" + base
	}
	hits, err := scanAssertionRemovalAt(entry.WorktreeDir, ref, base)
	if err != nil {
		log.Printf("pipeline: assertion-removal note %s: rescan %s…%s: %v — using gate output", taskID, base, ref, err)
	}
	if len(hits) == 0 {
		hits = []verification.PatternHit{{
			Rule:   "D4",
			File:   entry.Branch,
			Text:   strings.TrimSpace(output),
			Detail: "assertion/test witness removed without equivalent added coverage",
		}}
	}
	note := assertionRemovalNote{Kind: assertionRemovalNoteKind, SHA: sha, Base: base, Removed: hits}
	if err := insertAssertionRemovalNote(ctx, pool, taskID, note); err != nil {
		log.Printf("pipeline: assertion-removal note %s: %v", taskID, err)
	}
}

func insertAssertionRemovalNote(ctx context.Context, pool *pgxpool.Pool, taskID string, note assertionRemovalNote) error {
	raw, err := json.Marshal(note)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, 'merger', $2, $3
		WHERE NOT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = $2 AND content = $3
		)
	`, taskID, assertionRemovalNoteKind, string(raw))
	return err
}

// latestAssertionRemovalNote returns the newest note for a commit, if any.
func latestAssertionRemovalNote(ctx context.Context, q queryRow, taskID, sha string) (*assertionRemovalNote, error) {
	var raw string
	err := q.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = $2 AND content LIKE '%"sha":"' || $3 || '"%'
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, taskID, assertionRemovalNoteKind, sha).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var note assertionRemovalNote
	if err := json.Unmarshal([]byte(raw), &note); err != nil {
		return nil, err
	}
	return &note, nil
}

// assertionRemovalCleared reports whether an explicit clear covers sha.
func assertionRemovalCleared(ctx context.Context, q queryRow, taskID, sha string) bool {
	if strings.TrimSpace(sha) == "" {
		return false
	}
	var exists bool
	if err := q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = $2 AND content LIKE '%"sha":"' || $3 || '"%'
		)
	`, taskID, assertionRemovalClearKind, sha).Scan(&exists); err != nil {
		log.Printf("pipeline: assertion-removal clear lookup %s: %v", taskID, err)
		return false
	}
	return exists
}

func insertAssertionRemovalApproval(ctx context.Context, pool *pgxpool.Pool, taskID, sha, actor string) error {
	if strings.TrimSpace(sha) == "" {
		return nil
	}
	raw, err := json.Marshal(assertionRemovalApproval{
		Kind: assertionRemovalApprovalKind, SHA: sha, Actor: actor,
	})
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, $4, $2, $3
		WHERE NOT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = $2 AND content = $3
		)
	`, taskID, assertionRemovalApprovalKind, string(raw), actor)
	return err
}

func latestAssertionRemovalApproval(ctx context.Context, q queryRow, taskID string) (*assertionRemovalApproval, error) {
	var raw string
	err := q.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = $2
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, taskID, assertionRemovalApprovalKind).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var approval assertionRemovalApproval
	if err := json.Unmarshal([]byte(raw), &approval); err != nil {
		return nil, err
	}
	return &approval, nil
}

func insertAssertionRemovalClear(ctx context.Context, pool *pgxpool.Pool, taskID, sha, actor, reason string) error {
	if strings.TrimSpace(sha) == "" {
		return nil
	}
	raw, err := json.Marshal(assertionRemovalClear{
		Kind: assertionRemovalClearKind, SHA: sha, Actor: actor, Reason: reason,
	})
	if err != nil {
		return err
	}
	tag, err := pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content)
		SELECT $1, $4, $2, $3
		WHERE NOT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = $2 AND content LIKE '%"sha":"' || $5 || '"%'
		)
	`, taskID, assertionRemovalClearKind, string(raw), actor, sha)
	if err != nil {
		return err
	}
	// ADR-0031 VG-5: a newly recorded clear is a bypass-shaped outcome — the
	// gate detected removed witnesses but an explicit reviewer/human clear
	// let the commit through. A deduped insert (RowsAffected 0) is not a new
	// interaction and records no extra event. A clear with no active removal
	// note for this SHA resolves no finding (e.g. a routine human approval),
	// so it must not inflate the VG-4 bypass counter; the merge path records
	// the bypass when that clear actually lets a D4 hit through.
	if tag.RowsAffected() > 0 {
		if _, nerr := latestAssertionRemovalNote(ctx, pool, taskID, sha); nerr == nil {
			recordAssertionRemovalClearEvent(ctx, pool, taskID, actor, sha, reason)
		}
	}
	return nil
}

// recordAssertionRemovalClearEvent writes the VG-5 clear event once per
// task/SHA, whether it is discovered at clear time (an active note exists) or
// at merge time (a human approved before the D4 block existed). The clear
// still has to let an actual D4 hit through to count as a bypass: a routine
// approval records no event here.
func recordAssertionRemovalClearEvent(ctx context.Context, pool *pgxpool.Pool, taskID, actor, sha, detail string) {
	if strings.TrimSpace(sha) == "" {
		return
	}
	var exists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM task_context
			WHERE task_id = $1 AND kind = 'gate_event'
			  AND content LIKE '%"gate":"' || $2 || '"%'
			  AND content LIKE '%"outcome":"' || $3 || '"%'
			  AND content LIKE '%"sha":"' || $4 || '"%'
		)
	`, taskID, assertionRemovalGateStep, telemetry.OutcomeClear, sha).Scan(&exists); err != nil {
		log.Printf("pipeline: assertion-removal clear event lookup %s: %v", taskID, err)
		return
	}
	if exists {
		return
	}
	recordGateEvent(ctx, pool, taskID, actor, telemetry.Event{
		Gate: assertionRemovalGateStep, Outcome: telemetry.OutcomeClear, SHA: sha,
		Detail: detail,
	})
}

// recordReviewerAssertionRemovalClear records a reviewer's explicit approve
// as the clear for the commit it judged. It only writes when an active D4
// note exists for that exact SHA: an ordinary first-round approve (no note)
// creates no clear and therefore cannot pre-authorize a later removal.
func recordReviewerAssertionRemovalClear(ctx context.Context, pool *pgxpool.Pool, taskID, agentID, worktree string) {
	sha := verification.WorktreeHead(worktree)
	if sha == "" {
		return
	}
	if _, err := latestAssertionRemovalNote(ctx, pool, taskID, sha); err != nil {
		return // no note for this commit — nothing to clear
	}
	if assertionRemovalCleared(ctx, pool, taskID, sha) {
		return
	}
	if err := insertAssertionRemovalClear(ctx, pool, taskID, sha, agentID, "reviewer approved the removal explicitly"); err != nil {
		log.Printf("pipeline: assertion-removal clear %s: %v", taskID, err)
		return
	}
	log.Printf("pipeline: assertion-removal: reviewer %s cleared removed witnesses on %s (%s)", agentID, taskID, shortSHA(sha))
}

// recordHumanAssertionRemovalClear records a human approve as an explicit
// clear for the head being accepted, and pins that approval to the same head
// so a later gate can carry it only across non-removal head moves. It also
// covers the newest note's SHA when rematerialization moved the head between
// the block and the approval.
func recordHumanAssertionRemovalClear(ctx context.Context, pool *pgxpool.Pool, taskID, actor, reason string) {
	shas := make([]string, 0, 2)
	wt, err := taskWorktreePath(ctx, pool, taskID)
	if err == nil && wt != "" {
		if sha := verification.WorktreeHead(wt); sha != "" {
			// Bind this human approval to the accepted head. The gate may see
			// a rebased/merge-up SHA later, but it only carries this approval
			// forward when that tree introduces no new witness removals.
			if err := insertAssertionRemovalApproval(ctx, pool, taskID, sha, actor); err != nil {
				log.Printf("pipeline: human approval head %s: %v", taskID, err)
			}
			// A routine approval of a head with no removal finding is not a
			// VG-4 clear: only an active note for this SHA needs clearing.
			if _, nerr := latestAssertionRemovalNote(ctx, pool, taskID, sha); nerr == nil {
				shas = append(shas, sha)
			}
		}
	}
	var latest string
	if err := pool.QueryRow(ctx, `
		SELECT content FROM task_context
		WHERE task_id = $1 AND kind = $2
		ORDER BY created_at DESC, id DESC LIMIT 1
	`, taskID, assertionRemovalNoteKind).Scan(&latest); err == nil {
		var note assertionRemovalNote
		if json.Unmarshal([]byte(latest), &note) == nil && note.SHA != "" {
			shas = append(shas, note.SHA)
		}
	}
	seen := make(map[string]struct{}, len(shas))
	for _, sha := range shas {
		if _, ok := seen[sha]; ok {
			continue
		}
		seen[sha] = struct{}{}
		if err := insertAssertionRemovalClear(ctx, pool, taskID, sha, actor, reason); err != nil {
			log.Printf("pipeline: human assertion-removal clear %s: %v", taskID, err)
			continue
		}
		log.Printf("pipeline: assertion-removal: %s cleared removed witnesses on %s (%s)", actor, taskID, shortSHA(sha))
	}
}

// assertionRemovalPromptSection renders the active D4 note for the reviewer.
// "" when there is no note for the worktree's current head or the commit was
// already cleared. Best-effort on every lookup: a missing note never blocks
// the review prompt.
func assertionRemovalPromptSection(ctx context.Context, pool *pgxpool.Pool, taskID, worktree string) string {
	sha := verification.WorktreeHead(worktree)
	if sha == "" {
		return ""
	}
	note, err := latestAssertionRemovalNote(ctx, pool, taskID, sha)
	if err != nil {
		return ""
	}
	if assertionRemovalCleared(ctx, pool, taskID, sha) {
		return ""
	}
	return renderAssertionRemovalSection(note)
}

func renderAssertionRemovalSection(note *assertionRemovalNote) string {
	var b strings.Builder
	b.WriteString("ASSERTION-REMOVAL TRIPWIRE (ADR-0031 D4)\n")
	fmt.Fprintf(&b, "This commit (%s) deletes test/assertion witnesses without adding equivalent coverage. The merge is blocked until a reviewer or human explicitly clears this removal.\n", shortSHA(note.SHA))
	b.WriteString("Removed witnesses:\n")
	for _, h := range note.Removed {
		fmt.Fprintf(&b, "- %s:%d [%s] %s — %s\n", h.File, h.Line, h.Rule, h.Detail, h.Text)
	}
	b.WriteString("If the removal is a legitimate refactor (assertions moved/renamed, coverage preserved elsewhere), deliver `VERDICT: approve` with a sentence saying why the removed witnesses are safe; that explicit approval records the clear. If coverage is genuinely lost, require its restoration (request_changes) or park with needs_human.")
	return b.String()
}

// recordHumanApprovalForGatedSHA carries the task's latest human approval to
// the commit the gate is about to judge. A stale tasks.approved_by is NOT a
// blanket clear: the approval is bound to the head the human actually saw.
// When a rebase/merge-up moved that head, the approval carries only if the
// gated tree removes no witness the approved head did not already remove —
// a later commit deleting assertions must earn its own clear.
func recordHumanApprovalForGatedSHA(ctx context.Context, pool *pgxpool.Pool, taskID, worktree, baseRef, sha string) {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return
	}
	approval, err := latestAssertionRemovalApproval(ctx, pool, taskID)
	if err != nil {
		return
	}
	approvedSHA := strings.TrimSpace(approval.SHA)
	if approvedSHA == "" {
		return
	}
	actor := strings.TrimSpace(approval.Actor)
	if actor == "" {
		actor = "human"
	}
	covered := approvedSHA == sha
	if !covered {
		approvedHits, aerr := scanAssertionRemovalAt(worktree, approvedSHA, baseRef)
		gatedHits, gerr := scanAssertionRemovalAt(worktree, sha, baseRef)
		if aerr != nil || gerr != nil {
			log.Printf("pipeline: assertion-removal approval carry %s: approved %v gated %v", taskID, aerr, gerr)
			return
		}
		covered = assertionRemovalHitsSubset(gatedHits, approvedHits)
	}
	if !covered {
		return
	}
	if err := insertAssertionRemovalClear(ctx, pool, taskID, sha, actor,
		"human approval covers this gated merge head"); err != nil {
		log.Printf("pipeline: assertion-removal gated-head clear %s: %v", taskID, err)
	}
}

// assertionRemovalHitsSubset reports whether every gated witness removal was
// already present in the approved tree. Line numbers are deliberately ignored:
// a rebase/merge-up shifts them without changing the removed witness.
func assertionRemovalHitsSubset(gated, approved []verification.PatternHit) bool {
	if len(gated) == 0 {
		return true
	}
	seen := make(map[string]struct{}, len(approved))
	for _, h := range approved {
		seen[h.Rule+"\x00"+h.File+"\x00"+h.Text] = struct{}{}
	}
	for _, h := range gated {
		if _, ok := seen[h.Rule+"\x00"+h.File+"\x00"+h.Text]; !ok {
			return false
		}
	}
	return true
}
