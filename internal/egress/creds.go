package egress

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// CredentialSource resolves credential_refs host-side. Implemented by
// EnvCredentialSource below; tests use fakes.
type CredentialSource = interface {
	// Credential returns the ready-to-use Authorization header value for a
	// credential_ref, or an error (=> the request fails closed with
	// reason=no_credential).
	Credential(ctx context.Context, ref string) (string, error)
}

// EnvCredentialSource reads credentials from the ORCHESTRATOR environment via
// MAQUINISTA_EGRESS_CRED_<REF>. The value forms are:
//
//	"bearer:<token>"        -> Authorization: Bearer <token>   (also the fallback)
//	anything without prefix  -> Authorization: Bearer <value>
//	"basic:<user>:<pass>"   -> Authorization: Basic base64(user:pass)
//
// We deliberately do NOT implement an `x-access-token:` form: git's
// x-access-token auth is literally "Authorization: Basic base64(x-access-token:<token>)",
// i.e. "basic:x-access-token:<token>" already covers it — a second form would
// only duplicate a bug surface.
//
// One canonical ref has aliases because the box convention predates it: the
// git relay asks for "github" (MAQUINISTA_EGRESS_CRED_GITHUB), while the
// production .env ships the PAT as MAQUINISTA_EGRESS_CRED_GH. Resolving only
// the canonical key refused every guest push (502 host credential
// unavailable) even though the token was present. Both spellings are the
// same credential — the alias list keeps either environment naming working.
//
// Values are cached for ttl (default 5m) so a hot proxy does not re-stat the
// environment on every request; env vars do not change under a running
// process, but a future file-backed source may rotate, hence the TTL instead
// of caching forever.
type EnvCredentialSource struct {
	// TTL defaults to 5 minutes when zero.
	TTL time.Duration

	now func() time.Time // overridable in tests

	mu    sync.Mutex
	cache map[string]credEntry
}

type credEntry struct {
	value string
	at    time.Time
}

// credentialEnvAliases maps a canonical ref to its accepted environment
// spellings. The canonical MAQUINISTA_EGRESS_CRED_<REF> key is always tried
// first; aliases are fallbacks, never overrides.
var credentialEnvAliases = map[string][]string{
	"github": {"GH"},
	"gh":     {"GITHUB"},
}

// NewEnvCredentialSource returns an env-backed source with the default TTL.
func NewEnvCredentialSource() *EnvCredentialSource {
	return &EnvCredentialSource{now: time.Now, cache: make(map[string]credEntry)}
}

// Credential implements CredentialSource.
func (e *EnvCredentialSource) Credential(_ context.Context, ref string) (string, error) {
	if ref == "" {
		return "", fmt.Errorf("egress: empty credential_ref")
	}
	ttl := e.TTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	now := e.now()

	e.mu.Lock()
	if c, ok := e.cache[ref]; ok && now.Sub(c.at) < ttl {
		v := c.value
		e.mu.Unlock()
		return v, nil
	}
	e.mu.Unlock()

	keys := []string{"MAQUINISTA_EGRESS_CRED_" + strings.ToUpper(ref)}
	for _, alias := range credentialEnvAliases[strings.ToLower(ref)] {
		keys = append(keys, "MAQUINISTA_EGRESS_CRED_"+alias)
	}
	var val string
	found := false
	for _, key := range keys {
		if v, ok := os.LookupEnv(key); ok && v != "" {
			val, found = v, true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("egress: credential %q not present in environment (tried %s)", ref, strings.Join(keys, ", "))
	}
	header, err := authHeaderFromValue(val)
	if err != nil {
		return "", fmt.Errorf("egress: credential %q has invalid value form: %w", ref, err)
	}

	e.mu.Lock()
	if e.cache == nil {
		e.cache = make(map[string]credEntry)
	}
	e.cache[ref] = credEntry{value: header, at: now}
	e.mu.Unlock()
	return header, nil
}

// encodeBasic base64-encodes user:pass for an Authorization: Basic header.
// Values are per RFC 7617 (no %-decoding of user info here; the value comes
// from an env var the operator set, not a URL).
func encodeBasic(user, pass string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
}

// authHeaderFromValue converts a MAQUINISTA_EGRESS_CRED_<REF> value into an
// Authorization header value. The value NEVER leaves this function except
// inside the header string.
func authHeaderFromValue(val string) (string, error) {
	switch {
	case strings.HasPrefix(val, "basic:"):
		rest := strings.TrimPrefix(val, "basic:")
		user, pass, ok := strings.Cut(rest, ":")
		if !ok {
			return "", fmt.Errorf("basic form must be basic:user:pass")
		}
		return "Basic " + encodeBasic(user, pass), nil
	case strings.HasPrefix(val, "bearer:"):
		tok := strings.TrimPrefix(val, "bearer:")
		if tok == "" {
			return "", fmt.Errorf("bearer form must be bearer:<token>")
		}
		return "Bearer " + tok, nil
	default:
		// Unprefixed values are treated as bearer tokens: it is the common
		// case (PATs, API keys) and refusing them would push users toward
		// pasting full header values into env vars.
		return "Bearer " + val, nil
	}
}
