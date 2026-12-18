// Package artifact implements ADR-0012 S-1a: agent-published self-contained
// HTML bundles, the viewer-first store, and the (disabled-by-default) hosted
// URL stub. The dashboard renders a bundle through the gateway's sandboxed
// /artifacts/{id}/html endpoint; hosting is a separate seam and never a
// prerequisite for the viewer.
package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Contract is the stable publish shape pinned by the S-1a falsifier. Additive
// fields may appear later; callers keying on this string get the v1 layout.
const Contract = "artifact/v1"

// MaxBundleBytes bounds one self-contained bundle. The falsifier is about a
// single HTML app, not a multi-megabyte site; this also keeps one publish
// inside the gateway's inline viewer path comfortably.
const MaxBundleBytes = 8 << 20

// EnvArtifactHosting toggles the hosting seam. Disabled by default: the
// viewer capability exists without hosting, exactly as ADR-0012 requires.
const EnvArtifactHosting = "MAQUINISTA_ARTIFACT_HOSTING"

// EnvArtifactPublicBase is the public prefix for hosted stubs. Empty uses the
// gateway-local /hosted/<hosted_slug> path (useful for the falsifier); a
// deployment behind Cloudflare sets e.g. https://artifacts.example.com.
const EnvArtifactPublicBase = "MAQUINISTA_ARTIFACT_PUBLIC_BASE"

// EnvArtifactDir is where publish mirrors the bundle + URL stub for a hosting
// adapter to pick up. Empty disables the mirror (the DB row is still durable).
const EnvArtifactDir = "MAQUINISTA_ARTIFACT_DIR"

// Artifact is the v1 wire shape (artifact/v1), shared by the CLI and gateway.
type Artifact struct {
	ID             string    `json:"id"`
	AgentID        string    `json:"agent_id"`
	Slug           string    `json:"slug"`
	HostedSlug     string    `json:"hosted_slug"`
	Title          string    `json:"title"`
	SHA256         string    `json:"sha256"`
	Bytes          int       `json:"bytes"`
	URLStub        string    `json:"url_stub"`
	HostingEnabled bool      `json:"hosting_enabled"`
	Contract       string    `json:"contract"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// PublishRequest carries the bundle plus the resolved seam configuration.
// Keeping it explicit (instead of reading env inside Publish) makes the
// contract testable and prevents the daemon's ambient env from changing it.
type PublishRequest struct {
	AgentID        string
	Title          string
	Slug           string
	HTML           string
	HostingEnabled bool
	PublicBaseURL  string
	Dir            string
}

// Publish writes (or replaces) an artifact and its shareable URL stub.
//
// The agent must exist at publish time — a stale $AGENT_ID is a contract
// error, not a silently orphaned row. The (agent_id, slug) pair is the update
// key, so iterating on one app keeps its artifact id and hosted URL stable.
func Publish(ctx context.Context, pool *pgxpool.Pool, req PublishRequest) (*Artifact, error) {
	agentID := strings.TrimSpace(req.AgentID)
	if agentID == "" {
		return nil, errors.New("artifact: agent id is required (set --agent or $AGENT_ID)")
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id = $1)`, agentID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("artifact: lookup agent: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("artifact: unknown agent %q", agentID)
	}

	html := req.HTML
	if strings.TrimSpace(html) == "" {
		return nil, errors.New("artifact: bundle is empty")
	}
	if len(html) > MaxBundleBytes {
		return nil, fmt.Errorf("artifact: bundle is %d bytes; limit is %d", len(html), MaxBundleBytes)
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "Untitled artifact"
	}
	slug := strings.TrimSpace(req.Slug)
	if slug == "" {
		slug = Slugify(title)
	}
	if err := ValidateSlug(slug); err != nil {
		return nil, err
	}

	sum := sha256.Sum256([]byte(html))
	hostedSlug := HostedSlug(agentID, slug)
	urlStub := URLStub(req.PublicBaseURL, hostedSlug)

	var a Artifact
	err := pool.QueryRow(ctx, `
		INSERT INTO artifacts
			(agent_id, slug, hosted_slug, title, bundle, sha256, bytes,
			 url_stub, hosting_enabled, contract)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (agent_id, slug) DO UPDATE SET
			hosted_slug     = EXCLUDED.hosted_slug,
			title           = EXCLUDED.title,
			bundle          = EXCLUDED.bundle,
			sha256          = EXCLUDED.sha256,
			bytes           = EXCLUDED.bytes,
			url_stub        = EXCLUDED.url_stub,
			hosting_enabled = EXCLUDED.hosting_enabled,
			contract        = EXCLUDED.contract,
			updated_at      = NOW()
		RETURNING id::text, agent_id, slug, hosted_slug, title, sha256, bytes,
		          url_stub, hosting_enabled, contract, created_at, updated_at
	`, agentID, slug, hostedSlug, title, html, hex.EncodeToString(sum[:]), len(html),
		urlStub, req.HostingEnabled, Contract).Scan(
		&a.ID, &a.AgentID, &a.Slug, &a.HostedSlug, &a.Title, &a.SHA256,
		&a.Bytes, &a.URLStub, &a.HostingEnabled, &a.Contract, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("artifact: insert: %w", err)
	}

	if strings.TrimSpace(req.Dir) != "" {
		if err := writeMirror(req.Dir, a.HostedSlug, html, a.URLStub); err != nil {
			return nil, err
		}
	}
	return &a, nil
}

// List returns an agent's artifacts, newest first.
func List(ctx context.Context, pool *pgxpool.Pool, agentID string) ([]Artifact, error) {
	rows, err := pool.Query(ctx, `
		SELECT id::text, agent_id, slug, hosted_slug, title, sha256, bytes,
		       url_stub, hosting_enabled, contract, created_at, updated_at
		FROM artifacts
		WHERE agent_id = $1
		ORDER BY updated_at DESC
	`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Artifact{}
	for rows.Next() {
		var a Artifact
		if err := rows.Scan(&a.ID, &a.AgentID, &a.Slug, &a.HostedSlug, &a.Title,
			&a.SHA256, &a.Bytes, &a.URLStub, &a.HostingEnabled, &a.Contract,
			&a.CreatedAt, &a.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Get resolves one artifact by UUID (the durable viewer key).
func Get(ctx context.Context, pool *pgxpool.Pool, id string) (*Artifact, error) {
	var a Artifact
	err := pool.QueryRow(ctx, `
		SELECT id::text, agent_id, slug, hosted_slug, title, sha256, bytes,
		       url_stub, hosting_enabled, contract, created_at, updated_at
		FROM artifacts WHERE id = $1
	`, id).Scan(&a.ID, &a.AgentID, &a.Slug, &a.HostedSlug, &a.Title,
		&a.SHA256, &a.Bytes, &a.URLStub, &a.HostingEnabled, &a.Contract,
		&a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetByHostedSlug resolves the hosting seam key.
func GetByHostedSlug(ctx context.Context, pool *pgxpool.Pool, hostedSlug string) (*Artifact, error) {
	var a Artifact
	err := pool.QueryRow(ctx, `
		SELECT id::text, agent_id, slug, hosted_slug, title, sha256, bytes,
		       url_stub, hosting_enabled, contract, created_at, updated_at
		FROM artifacts WHERE hosted_slug = $1
	`, hostedSlug).Scan(&a.ID, &a.AgentID, &a.Slug, &a.HostedSlug, &a.Title,
		&a.SHA256, &a.Bytes, &a.URLStub, &a.HostingEnabled, &a.Contract,
		&a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// Bundle returns the inline bundle for the viewer/hosted routes.
func Bundle(ctx context.Context, pool *pgxpool.Pool, id string) (string, error) {
	var b string
	err := pool.QueryRow(ctx, `SELECT bundle FROM artifacts WHERE id = $1`, id).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return b, err
}

// SandboxCSP is the isolation proof. `sandbox allow-scripts` gives the
// document an opaque origin even if an embedding iframe dropped its sandbox
// attribute; default/connect/frame/form 'none' deny every host-origin read or
// write. Inline scripts/styles keep interactive artifacts working.
func SandboxCSP() string {
	return "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; " +
		"style-src 'unsafe-inline'; img-src data: blob:; font-src data:; " +
		"media-src data: blob:; connect-src 'none'; frame-src 'none'; " +
		"object-src 'none'; base-uri 'none'; form-action 'none'"
}

// HostingEnabledFromEnv reads the explicit seam switch. Anything except the
// documented truthy spellings means disabled — the safe default.
func HostingEnabledFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvArtifactHosting))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// Slugify produces the default stable update key from a title/filename.
func Slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	dash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	if out == "" {
		out = "artifact"
	}
	return out
}

var slugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateSlug keeps hosted slugs URL-safe and disambiguates the `--` host
// separator (ADR's `<app>--<workspace>` shape) from slug-internal hyphens.
func ValidateSlug(slug string) error {
	if !slugRe.MatchString(slug) {
		return fmt.Errorf("artifact: invalid slug %q (want lowercase letters, digits and single hyphens)", slug)
	}
	if strings.Contains(slug, "--") {
		return fmt.Errorf("artifact: invalid slug %q (double hyphen is reserved for hosted URLs)", slug)
	}
	return nil
}

// HostedSlug is the URL-safe `<app>--<workspace>` key. Agent ids may contain
// characters that are unsafe in a hostname/segment; the stable artifact id is
// still the viewer key, so lossy sanitisation here is acceptable.
func HostedSlug(agentID, slug string) string {
	safe := Slugify(agentID)
	if safe == "artifact" && strings.TrimSpace(agentID) != "artifact" {
		// Slugify's empty fallback is not meaningful for the workspace half;
		// keep a literal "artifact" agent its natural name and disambiguate
		// punctuation-only/other collapsed ids with a stable short hash.
		sum := sha256.Sum256([]byte(agentID))
		safe = hex.EncodeToString(sum[:4])
	}
	return slug + "--" + safe
}

// URLStub is written at publish time whether hosting is on or off. With the
// seam disabled it is the forecast path the hosting adapter will own; the
// local viewer uses /artifacts/{id}/html and remains available.
func URLStub(publicBase, hostedSlug string) string {
	base := strings.TrimRight(strings.TrimSpace(publicBase), "/")
	if base == "" {
		base = "/hosted"
	}
	return base + "/" + hostedSlug
}

func writeMirror(dir, hostedSlug, html, urlStub string) error {
	dir = strings.TrimSpace(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("artifact: create mirror dir: %w", err)
	}
	htmlPath := filepath.Join(dir, hostedSlug+".html")
	if err := os.WriteFile(htmlPath, []byte(html), 0o644); err != nil {
		return fmt.Errorf("artifact: write bundle mirror: %w", err)
	}
	stubPath := filepath.Join(dir, hostedSlug+".url")
	if err := os.WriteFile(stubPath, []byte(urlStub+"\n"), 0o644); err != nil {
		return fmt.Errorf("artifact: write URL stub: %w", err)
	}
	return nil
}
