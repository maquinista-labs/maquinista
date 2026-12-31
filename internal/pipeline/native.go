// Native ticket provider (ADR-0034 D1/D2): the board is owned by the engine's
// own Postgres tables and exposed through the same TicketProvider seam as any
// external tracker. This file speaks only the canonical Column vocabulary and
// the storage helpers in internal/db; it must not acquire provider-specific
// transport, credentials or symbols.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
)

// ErrNativeStateConflict is the typed rejection of a native board write whose
// source lane does not allow the transition. Promotion is deliberately guarded
// (Backlog -> Todo only); callers keep their own idempotency and audit policy.
var ErrNativeStateConflict = errors.New("pipeline: native board state conflict")

// nativeColumnStates is the canonical Column -> native state-id mapping. The
// canonical names are the state ids in the native board, so a sync push is a
// plain state write rather than an opaque workflow-id lookup.
var nativeColumnStates = map[Column]string{
	ColInProgress:       ColInProgress.String(),
	ColInReview:         ColInReview.String(),
	ColChangesRequested: ColChangesRequested.String(),
	ColNeedsHuman:       ColNeedsHuman.String(),
	ColReadyToMerge:     ColReadyToMerge.String(),
	ColDone:             ColDone.String(),
	ColBacklog:          ColBacklog.String(),
}

// NativeProvider implements TicketProvider over the native board tables
// (TB-01). The teamID passed to the read methods is the native project id
// (ADR-0034 D5); writes resolve the project from the issue row itself because
// issue ids are globally unique.
type NativeProvider struct {
	pool *pgxpool.Pool
}

// NewNativeProvider builds the provider over an existing Postgres pool.
func NewNativeProvider(pool *pgxpool.Pool) *NativeProvider {
	return &NativeProvider{pool: pool}
}

// newNativeProvider is the package-local spelling used by the provider
// factory switch, matching the external provider's constructor convention.
func newNativeProvider(pool *pgxpool.Pool) *NativeProvider {
	return NewNativeProvider(pool)
}

// nativeIssueColumns is the exact Issue slice the seam needs. Labels are read
// as a text array and normalised to nil when empty (the seam's nil/empty
// distinction is part of its contract).
const nativeIssueColumns = `
    id, key, title, description, COALESCE(url, ''), priority,
    created_at, updated_at, labels`

func scanNativeIssue(row pgx.Row) (Issue, error) {
	var (
		id          string
		key         string
		title       string
		description string
		url         string
		priority    int16
		createdAt   time.Time
		updatedAt   time.Time
		labels      []string
	)
	if err := row.Scan(&id, &key, &title, &description, &url, &priority,
		&createdAt, &updatedAt, &labels); err != nil {
		return Issue{}, err
	}
	if len(labels) == 0 {
		labels = nil
	}
	return Issue{
		ID:          id,
		Key:         key,
		Title:       title,
		Description: description,
		URL:         url,
		Priority:    int(priority),
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
		Labels:      labels,
	}, nil
}

// IntakeIssues implements TicketProvider: Todo cards carrying either machine
// queue label, oldest first (ADR-0034 D1). Archived cards are not intake.
func (p *NativeProvider) IntakeIssues(ctx context.Context, teamID string) ([]Issue, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT `+nativeIssueColumns+`
		FROM   issues
		WHERE  project_id = $1
		       AND state = 'Todo'
		       AND archived_at IS NULL
		       AND (labels @> ARRAY['pipeline']::text[]
		            OR labels @> ARRAY['heal']::text[])
		ORDER BY created_at ASC, id ASC
	`, teamID)
	if err != nil {
		return nil, fmt.Errorf("pipeline: native intake issues: %w", err)
	}
	defer rows.Close()
	return collectNativeIssues(rows)
}

// BacklogIssues implements TicketProvider: Backlog cards carrying the
// `pipeline` label. Priority/readiness/repeat filtering stays with the
// promoter; the oldest-first tiebreak mirrors its ordering.
func (p *NativeProvider) BacklogIssues(ctx context.Context, teamID string) ([]Issue, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT `+nativeIssueColumns+`
		FROM   issues
		WHERE  project_id = $1
		       AND state = 'Backlog'
		       AND archived_at IS NULL
		       AND labels @> ARRAY['pipeline']::text[]
		ORDER BY priority ASC, created_at ASC, id ASC
	`, teamID)
	if err != nil {
		return nil, fmt.Errorf("pipeline: native backlog issues: %w", err)
	}
	defer rows.Close()
	return collectNativeIssues(rows)
}

func collectNativeIssues(rows pgx.Rows) ([]Issue, error) {
	issues := []Issue{}
	for rows.Next() {
		iss, err := scanNativeIssue(rows)
		if err != nil {
			return nil, fmt.Errorf("pipeline: scan native issue: %w", err)
		}
		issues = append(issues, iss)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pipeline: native issue rows: %w", err)
	}
	return issues, nil
}

// PromoteIssue implements TicketProvider: a guarded Backlog -> Todo move with
// an engine-authored event. promoteBacklog owns the audit row, repeat window
// and capacity decision; an already-Todo card is a successful no-op and any
// other source lane is a typed conflict.
func (p *NativeProvider) PromoteIssue(ctx context.Context, issueID, toState string) error {
	if toState != TodoStateName {
		return fmt.Errorf("%w: promotion target %q is not %q", ErrNativeStateConflict, toState, TodoStateName)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pipeline: native promote begin: %w", err)
	}
	defer tx.Rollback(ctx)

	state, err := lockNativeIssue(ctx, tx, issueID)
	if err != nil {
		return err
	}
	switch state {
	case TodoStateName:
		// The caller may have already written its audit row on a retry; the
		// card is where it belongs, so do not write a second event.
		return nil
	case BacklogStateName:
	default:
		return fmt.Errorf("%w: issue %s is in %q, promotion only moves %q -> %q",
			ErrNativeStateConflict, issueID, state, BacklogStateName, TodoStateName)
	}

	if _, err := db.UpdateIssue(ctx, tx, issueID, "engine", db.IssuePatch{State: &toState}); err != nil {
		return fmt.Errorf("pipeline: native promote %s: %w", issueID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("pipeline: native promote commit %s: %w", issueID, err)
	}
	return nil
}

// Columns implements TicketProvider: every native lane is always present, and
// its provider id is the canonical state name. Missing-lane backoff remains
// meaningful for providers whose board can lose a lane; the native board's
// state set is fixed by the schema.
func (p *NativeProvider) Columns(ctx context.Context, teamID string) (map[Column]string, error) {
	out := make(map[Column]string, len(nativeColumnStates))
	for col, state := range nativeColumnStates {
		out[col] = state
	}
	return out, nil
}

// SetIssueColumn implements TicketProvider: a guarded projection write used by
// sync/reconciler/merge. Only the canonical machine lanes (including Backlog
// for the terminal-infra requeue) are writable; board-only Todo/Canceled and
// unknown ids are rejected rather than guessed.
func (p *NativeProvider) SetIssueColumn(ctx context.Context, issueID, columnID string) error {
	col, ok := columnFromName(columnID)
	if !ok {
		return fmt.Errorf("pipeline: native board has no engine-writable column %q", columnID)
	}
	state := col.String()

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pipeline: native column write begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := lockNativeIssue(ctx, tx, issueID); err != nil {
		return err
	}
	if _, err := db.UpdateIssue(ctx, tx, issueID, "engine", db.IssuePatch{State: &state}); err != nil {
		return fmt.Errorf("pipeline: native column write %s: %w", issueID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("pipeline: native column write commit %s: %w", issueID, err)
	}
	return nil
}

// AddIssueLink implements TicketProvider: the PR link is appended as an
// engine-authored comment. The seam has no dedupe key; exactly-once delivery
// belongs to the caller's marker (ticket_issue_map.pr_url_synced), so this
// method deliberately performs a raw append that is safe to retry only when
// the caller has not yet recorded success.
func (p *NativeProvider) AddIssueLink(ctx context.Context, issueID, url string) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pipeline: native link begin: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := lockNativeIssue(ctx, tx, issueID); err != nil {
		return err
	}
	if err := db.AddIssueComment(ctx, tx, "", issueID, "engine", "🔗 PR: "+url, "engine"); err != nil {
		return fmt.Errorf("pipeline: native link %s: %w", issueID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("pipeline: native link commit %s: %w", issueID, err)
	}
	return nil
}

// lockNativeIssue locks the card for a write and distinguishes a deleted card
// (a permanent ErrIssueGone verdict) from a transport/SQL failure.
func lockNativeIssue(ctx context.Context, tx pgx.Tx, issueID string) (string, error) {
	if issueID == "" {
		return "", fmt.Errorf("pipeline: native board write requires an issue id")
	}
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM issues WHERE id = $1 FOR UPDATE`, issueID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrIssueGone
	}
	if err != nil {
		return "", fmt.Errorf("pipeline: native board read issue %s: %w", issueID, err)
	}
	return state, nil
}
