package db

// Native board storage helpers (TB-01 / MAQ-505, ADR-0034 D1).
//
// The SQL in 080_native_board.sql owns the constraints, the append-only event
// triggers and the per-project key sequence. This file owns the two operations
// that must be atomic and auditable in Go: key allocation and the write helpers
// that stamp the transaction-local actor before touching an issue. Callers pass
// a pgx.Tx so the insert and event row commit or roll back together; key minting
// goes through a non-transactional sequence, so a failed insert burns the number
// instead of reusing it (TB-01).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Issue is one native board card. ID is TEXT so imported source ids survive;
// Key is immutable once allocated.
type Issue struct {
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	Key         string     `json:"key"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	State       string     `json:"state"`
	Priority    int16      `json:"priority"`
	Labels      []string   `json:"labels"`
	URL         string     `json:"url,omitempty"`
	CreatedBy   string     `json:"created_by,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ArchivedAt  *time.Time `json:"archived_at,omitempty"`
}

// CreateIssueParams is the input to CreateIssue. Empty ID/State/CreatedBy get
// safe defaults; Labels nil is stored as an empty array.
type CreateIssueParams struct {
	ID          string
	ProjectID   string
	Title       string
	Description string
	State       string
	Priority    int16
	Labels      []string
	URL         string
	CreatedBy   string
}

// IssuePatch is a partial update. Nil fields are left unchanged.
type IssuePatch struct {
	Title       *string
	Description *string
	State       *string
	Priority    *int16
	Labels      *[]string
	URL         *string
}

const issueColumns = `
    id, project_id, key, title, description, state, priority, labels,
    COALESCE(url, ''), COALESCE(created_by, ''), created_at, updated_at,
    archived_at`

func scanIssue(row pgx.Row) (Issue, error) {
	var issue Issue
	err := row.Scan(
		&issue.ID, &issue.ProjectID, &issue.Key, &issue.Title,
		&issue.Description, &issue.State, &issue.Priority, &issue.Labels,
		&issue.URL, &issue.CreatedBy, &issue.CreatedAt, &issue.UpdatedAt,
		&issue.ArchivedAt,
	)
	return issue, err
}

// AllocateIssueKey atomically takes the next number for projectID and returns
// its human key plus sequence. allocate_issue_number row-locks projects, so
// concurrent callers serialize and receive distinct sequential numbers. The
// actual number comes from a non-transactional per-project sequence: rolling
// the consuming insert back still burns the number, so a key is never reused
// (TB-01).
func AllocateIssueKey(ctx context.Context, tx pgx.Tx, projectID string) (key string, seq int64, err error) {
	if tx == nil {
		return "", 0, errors.New("db: AllocateIssueKey requires a transaction")
	}
	if projectID == "" {
		return "", 0, errors.New("db: AllocateIssueKey requires a project id")
	}

	var prefix string
	err = tx.QueryRow(ctx, `
		SELECT project_key, issue_number
		FROM allocate_issue_number($1)
	`, projectID).Scan(&prefix, &seq)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", 0, fmt.Errorf("db: project %q not found", projectID)
		}
		return "", 0, fmt.Errorf("db: allocate issue key for %q: %w", projectID, err)
	}
	return fmt.Sprintf("%s-%d", prefix, seq), seq, nil
}

// CreateIssue allocates a key and inserts the card in the caller's
// transaction. The AFTER INSERT trigger records the created event.
func CreateIssue(ctx context.Context, tx pgx.Tx, p CreateIssueParams) (Issue, error) {
	if tx == nil {
		return Issue{}, errors.New("db: CreateIssue requires a transaction")
	}
	if p.ProjectID == "" {
		return Issue{}, errors.New("db: CreateIssue requires a project id")
	}
	if p.Title == "" {
		return Issue{}, errors.New("db: CreateIssue requires a title")
	}

	key, _, err := AllocateIssueKey(ctx, tx, p.ProjectID)
	if err != nil {
		return Issue{}, err
	}
	id := p.ID
	if id == "" {
		id = uuid.NewString()
	}
	state := p.State
	if state == "" {
		state = "Backlog"
	}
	labels := p.Labels
	if labels == nil {
		labels = []string{}
	}

	issue, err := scanIssue(tx.QueryRow(ctx, `
		INSERT INTO issues
		    (id, project_id, key, title, description, state, priority, labels, url, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''), NULLIF($10, ''))
		RETURNING `+issueColumns,
		id, p.ProjectID, key, p.Title, p.Description, state, p.Priority,
		labels, p.URL, p.CreatedBy,
	))
	if err != nil {
		return Issue{}, fmt.Errorf("db: create issue %q: %w", key, err)
	}
	return issue, nil
}

// UpdateIssue applies a partial mutation and stamps actor for the event
// trigger. A no-op patch returns the unchanged row without an event.
func UpdateIssue(ctx context.Context, tx pgx.Tx, id, actor string, patch IssuePatch) (Issue, error) {
	if tx == nil {
		return Issue{}, errors.New("db: UpdateIssue requires a transaction")
	}
	if id == "" {
		return Issue{}, errors.New("db: UpdateIssue requires an issue id")
	}
	if err := setBoardActor(ctx, tx, actor); err != nil {
		return Issue{}, err
	}

	issue, err := scanIssue(tx.QueryRow(ctx, `
		UPDATE issues
		SET title       = COALESCE($2, title),
		    description = COALESCE($3, description),
		    state       = COALESCE($4, state),
		    priority    = COALESCE($5, priority),
		    labels      = COALESCE($6, labels),
		    url         = COALESCE($7, url)
		WHERE id = $1
		RETURNING `+issueColumns,
		id, patch.Title, patch.Description, patch.State, patch.Priority,
		patch.Labels, patch.URL,
	))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Issue{}, fmt.Errorf("db: issue %q not found", id)
		}
		return Issue{}, fmt.Errorf("db: update issue %q: %w", id, err)
	}
	return issue, nil
}

// SetIssueArchived archives or restores a card. It is separate from
// IssuePatch because archived_at is nullable and a pointer-to-pointer patch
// would be ambiguous.
func SetIssueArchived(ctx context.Context, tx pgx.Tx, id, actor string, archived bool) (Issue, error) {
	if tx == nil {
		return Issue{}, errors.New("db: SetIssueArchived requires a transaction")
	}
	if id == "" {
		return Issue{}, errors.New("db: SetIssueArchived requires an issue id")
	}
	if err := setBoardActor(ctx, tx, actor); err != nil {
		return Issue{}, err
	}

	issue, err := scanIssue(tx.QueryRow(ctx, `
		UPDATE issues
		SET archived_at = CASE WHEN $2 THEN NOW() ELSE NULL END
		WHERE id = $1
		RETURNING `+issueColumns,
		id, archived,
	))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Issue{}, fmt.Errorf("db: issue %q not found", id)
		}
		return Issue{}, fmt.Errorf("db: archive issue %q: %w", id, err)
	}
	return issue, nil
}

// AddIssueRelation inserts a blocks edge. Duplicate edges are idempotent (no
// second event); self-edges are refused by the table CHECK.
func AddIssueRelation(ctx context.Context, tx pgx.Tx, blockerID, blockedID, actor string) (bool, error) {
	if tx == nil {
		return false, errors.New("db: AddIssueRelation requires a transaction")
	}
	if blockerID == "" || blockedID == "" {
		return false, errors.New("db: AddIssueRelation requires both issue ids")
	}
	if err := setBoardActor(ctx, tx, actor); err != nil {
		return false, err
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO issue_relations (blocker_id, blocked_id, created_by)
		VALUES ($1, $2, NULLIF($3, ''))
		ON CONFLICT (blocker_id, blocked_id) DO NOTHING
	`, blockerID, blockedID, actor)
	if err != nil {
		return false, fmt.Errorf("db: add relation %s -> %s: %w", blockerID, blockedID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// RemoveIssueRelation deletes a blocks edge and records the removal event.
func RemoveIssueRelation(ctx context.Context, tx pgx.Tx, blockerID, blockedID, actor string) (bool, error) {
	if tx == nil {
		return false, errors.New("db: RemoveIssueRelation requires a transaction")
	}
	if blockerID == "" || blockedID == "" {
		return false, errors.New("db: RemoveIssueRelation requires both issue ids")
	}
	if err := setBoardActor(ctx, tx, actor); err != nil {
		return false, err
	}

	tag, err := tx.Exec(ctx, `
		DELETE FROM issue_relations
		WHERE blocker_id = $1 AND blocked_id = $2
	`, blockerID, blockedID)
	if err != nil {
		return false, fmt.Errorf("db: remove relation %s -> %s: %w", blockerID, blockedID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// AddIssueComment appends a comment and its audit event.
func AddIssueComment(ctx context.Context, tx pgx.Tx, id, issueID, author, body, actor string) error {
	if tx == nil {
		return errors.New("db: AddIssueComment requires a transaction")
	}
	if issueID == "" || author == "" {
		return errors.New("db: AddIssueComment requires an issue id and author")
	}
	if id == "" {
		id = uuid.NewString()
	}
	if err := setBoardActor(ctx, tx, actor); err != nil {
		return err
	}

	_, err := tx.Exec(ctx, `
		INSERT INTO issue_comments (id, issue_id, author, body)
		VALUES ($1, $2, $3, $4)
	`, id, issueID, author, body)
	if err != nil {
		return fmt.Errorf("db: add comment %q to issue %q: %w", id, issueID, err)
	}
	return nil
}

// setBoardActor writes the transaction-local actor consumed by the event
// triggers. Empty actor falls back to 'system' in SQL.
func setBoardActor(ctx context.Context, tx pgx.Tx, actor string) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('maquinista.actor', $1, true)`, actor); err != nil {
		return fmt.Errorf("db: set board actor: %w", err)
	}
	return nil
}
