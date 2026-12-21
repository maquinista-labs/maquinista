// Package gateway implements ADR-0015 v1: the external-client HTTP
// gateway. It is transport + authn/authz + audit ONLY (ADR-0013
// decision 8) — every endpoint is a thin wrapper over the existing
// conveyor (agent_inbox / agent_outbox / internal/a2a). No business
// logic lives here.
//
// Surface (v1, poll-first):
//
//	POST /inbox                      scope inbox:write
//	GET  /conversations/{id}         scope events:read
//	GET  /conversations/{id}/events  scope events:read
//	POST /a2a/ask                    scope ask:run
//	POST /decision                   scope decisions:write
//	POST /webhooks                   scope webhooks:manage   (registration only —
//	GET  /webhooks                   scope webhooks:manage    the signed push fires
//	DELETE /webhooks/{id}            scope webhooks:manage    at P4, ADR-0015 §webhooks)
//	GET  /healthz                    unauthenticated
//
// Auth is a per-client Bearer token (mqn_…, stored SHA-256-hashed in
// gateway_clients); errors are HTTP status codes ({"error": …}).
// Every request is audited into gateway_audit with the REQUEST's ids —
// never payload values (ADR-0011 secrets doctrine).
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TokenPrefix is the scheme prefix of every gateway token. Clients
// send it in Authorization: Bearer <prefix><secret>.
const TokenPrefix = "mqn_"

// Scopes (ADR-0015 Option B). Exported so the CLI and tests share the
// exact strings the middleware enforces.
const (
	ScopeInboxWrite     = "inbox:write"
	ScopeEventsRead     = "events:read"
	ScopeAskRun         = "ask:run"
	ScopeWebhooksManage = "webhooks:manage"

	// ScopeDecisionsWrite gates the human decision surface (MAQ-433):
	// approve/reject/resume/cancel on a parked task, routed through the same
	// pipeline transition arms as the Telegram card and CLI.
	ScopeDecisionsWrite = "decisions:write"

	// Dashboard scopes (ADR-0019 / ADR-0020, MAQ-87). The router holds
	// dashboard:read + dashboard:act and is the only intended holder of
	// these UI-facing scopes.
	ScopeDashboardRead = "dashboard:read"
	ScopeDashboardAct  = "dashboard:act"

	// Task quick-action scopes (MAQ-445). Dedicated to the task card surface
	// so an external client can be granted read/act on tasks without holding
	// the whole dashboard scope. The router may hold either family.
	ScopeTasksRead = "tasks:read"
	ScopeTasksAct  = "tasks:act"
)

// AllScopes is the full set; `gateway token add --all` expands to this.
var AllScopes = []string{
	ScopeInboxWrite, ScopeEventsRead, ScopeAskRun, ScopeWebhooksManage,
	ScopeDecisionsWrite, ScopeDashboardRead, ScopeDashboardAct,
	ScopeTasksRead, ScopeTasksAct,
}

// ErrUnknownToken is returned by Authenticate when the bearer token
// does not match any live (unrevoked) client.
var ErrUnknownToken = errors.New("gateway: unknown token")

// Client is a resolved gateway client (auth middleware output).
type Client struct {
	ID   uuid.UUID
	Name string
}

// GenerateToken mints a fresh mqn_ token: 24 random bytes, hex-encoded
// (48 chars) after the prefix. The caller shows it once; only the hash
// is persisted.
func GenerateToken() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("gateway: generate token: %w", err)
	}
	return TokenPrefix + hex.EncodeToString(raw), nil
}

// HashToken is the storage form of a token: SHA-256 hex. Lookup is by
// hash equality (tokens carry ≥192 bits of entropy, so a DB leak of
// hashes does not yield usable tokens).
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ValidToken reports whether s is shaped like a mqn_ token.
func ValidToken(s string) bool {
	if len(s) != len(TokenPrefix)+48 {
		return false
	}
	if s[:len(TokenPrefix)] != TokenPrefix {
		return false
	}
	_, err := hex.DecodeString(s[len(TokenPrefix):])
	return err == nil
}

// CreateClient registers a client with the given scopes and a freshly
// minted token. Returns the plaintext token — show once, never store.
// Nil/empty scopes insert as '{}' (the middleware then denies
// everything — a client without scopes can authenticate but not act).
func CreateClient(ctx context.Context, pool *pgxpool.Pool, name string, scopes []string) (token string, id uuid.UUID, err error) {
	token, err = GenerateToken()
	if err != nil {
		return "", uuid.Nil, err
	}
	if len(scopes) == 0 {
		scopes = []string{}
	}
	err = pool.QueryRow(ctx, `
		INSERT INTO gateway_clients (name, token_hash, scopes)
		VALUES ($1, $2, $3::text[])
		RETURNING id
	`, name, HashToken(token), scopes).Scan(&id)
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("gateway: create client: %w", err)
	}
	return token, id, nil
}

// ClientRow is the list shape for the CLI (never the token itself).
type ClientRow struct {
	ID         uuid.UUID
	Name       string
	Scopes     []string
	CreatedAt  time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
}

// ListClients returns all clients, revoked included (marked).
func ListClients(ctx context.Context, pool *pgxpool.Pool) ([]ClientRow, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, name, scopes, created_at, revoked_at, last_used_at
		FROM gateway_clients
		ORDER BY created_at
	`)
	if err != nil {
		return nil, fmt.Errorf("gateway: list clients: %w", err)
	}
	defer rows.Close()
	var out []ClientRow
	for rows.Next() {
		var r ClientRow
		if err := rows.Scan(&r.ID, &r.Name, &r.Scopes, &r.CreatedAt, &r.RevokedAt, &r.LastUsedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RevokeClient marks the client revoked. Returns false when the name
// is unknown or already revoked.
func RevokeClient(ctx context.Context, pool *pgxpool.Pool, name string) (bool, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE gateway_clients SET revoked_at = NOW()
		WHERE name = $1 AND revoked_at IS NULL
	`, name)
	if err != nil {
		return false, fmt.Errorf("gateway: revoke client: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// Authenticate resolves a Bearer token to a live client. Unknown or
// revoked tokens collapse to ErrUnknownToken (no oracle about which).
func Authenticate(ctx context.Context, pool *pgxpool.Pool, bearer string) (*Client, error) {
	if !ValidToken(bearer) {
		return nil, ErrUnknownToken
	}
	c := &Client{}
	var id uuid.UUID
	var name string
	err := pool.QueryRow(ctx, `
		SELECT id, name FROM gateway_clients
		WHERE token_hash = $1 AND revoked_at IS NULL
	`, HashToken(bearer)).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnknownToken
	}
	if err != nil {
		return nil, fmt.Errorf("gateway: auth lookup: %w", err)
	}
	c.ID = id
	c.Name = name
	// Best-effort liveness stamp; a failure here must not fail the
	// request (the audit row is the authoritative trace).
	_, _ = pool.Exec(ctx, `UPDATE gateway_clients SET last_used_at = NOW() WHERE id = $1`, id)
	return c, nil
}
