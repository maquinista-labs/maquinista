package egress

// This is the ONLY file in the package allowed to import pgx: everything
// above it goes through the Store interface so policy tests need no database.

import (
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore implements Store against sandbox_egress_rules / sandbox_egress_audit
// (internal/db/migrations/043_sandbox_egress.sql).
type PGStore struct {
	db *pgxpool.Pool
}

// NewPGStore returns a pgx-backed Store.
func NewPGStore(db *pgxpool.Pool) *PGStore { return &PGStore{db: db} }

// RulesForAgent returns the agent's allowlist rows. A missing agent simply
// has no rules (empty slice, nil error).
func (s *PGStore) RulesForAgent(ctx context.Context, agentID string) ([]Rule, error) {
	rows, err := s.db.Query(ctx, `
		SELECT agent_id, host, scheme, COALESCE(credential_ref, '')
		FROM sandbox_egress_rules
		WHERE agent_id = $1`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Rule
	for rows.Next() {
		var r Rule
		if err := rows.Scan(&r.AgentID, &r.Host, &r.Scheme, &r.CredentialRef); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// InsertAudit appends one sandbox_egress_audit row.
func (s *PGStore) InsertAudit(ctx context.Context, e AuditEntry) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO sandbox_egress_audit (agent_id, host, method, path, allowed, reason, status, bytes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		e.AgentID, e.Host, e.Method, e.Path, e.Allowed, e.Reason, e.Status, e.Bytes)
	return err
}

var _ Store = (*PGStore)(nil)
