// Operator session auth for the router.
//
// The password flow is the dashboard's existing one (PBKDF2-SHA256 over the
// operator_credentials hash/salt/iter), but the router cannot read Postgres.
// Credentials arrive as a mounted secret instead. Sessions are HMAC-signed
// cookies: no DB writes, no session table. Logout records the token hash in a
// process-local revoked set until its expiry so replaying a logged-out cookie
// is rejected. That guarantee depends on the router running one pod at a time
// (deploy/deployment.yaml); a multi-replica deployment would need a shared
// revocation store.
package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

const sessionCookieName = "maquinista_dash_session"
const sessionTokenPrefix = "v1"

// identityHeaderName carries the verified dashboard identity to the gateway.
// It is minted from the router's own signed session cookie, never trusted
// from the browser: ServeHTTP strips any incoming value before auth.
const identityHeaderName = "X-Maquinista-Identity"

// identitySignatureHeaderName carries the HMAC-SHA256 of the identity header,
// keyed by the router/gateway shared identity secret. The gateway refuses to
// audit an unsigned identity claim.
const identitySignatureHeaderName = "X-Maquinista-Identity-Signature"

func signIdentity(secret, identity string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(identity))
	return hexEncode(mac.Sum(nil))
}

func hexEncode(b []byte) string { return hex.EncodeToString(b) }

func hexDecode(s string) ([]byte, error) {
	b, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// pbkdf2SHA256 mirrors golang.org/x/crypto/pbkdf2.Key with SHA-256. Kept
// local so the router module has no external dependencies.
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hashLen := prf.Size()
	numBlocks := (keyLen + hashLen - 1) / hashLen

	var dk []byte
	for block := 1; block <= numBlocks; block++ {
		var idx [4]byte
		binary.BigEndian.PutUint32(idx[:], uint32(block))

		prf.Reset()
		prf.Write(salt)
		prf.Write(idx[:])
		u := prf.Sum(nil)
		t := append([]byte(nil), u...)

		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

// HashPassword generates the (salt, hash) pair stored by the bot's
// /dashboard_user command. Salt is hex text; consistent with the existing
// Node and Go callers, its UTF-8 bytes are the PBKDF2 salt.
func HashPassword(password string, iter int) (string, string, error) {
	if iter <= 0 {
		iter = defaultPBKDF2Iter
	}
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		return "", "", err
	}
	salt := hexEncode(saltBytes)
	key := pbkdf2SHA256([]byte(password), []byte(salt), iter, 32)
	return salt, hexEncode(key), nil
}

func verifyPassword(op Operator, password string) bool {
	if op.Password != "" {
		return subtle.ConstantTimeCompare([]byte(op.Password), []byte(password)) == 1
	}
	expected, err := hexDecode(op.Hash)
	if err != nil || len(expected) == 0 {
		return false
	}
	derived := pbkdf2SHA256([]byte(password), []byte(op.Salt), op.Iter, len(expected))
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

// SessionManager mints and verifies signed cookies. It keeps only a small
// in-memory denylist of logged-out token hashes (until their original expiry);
// no session rows and no database access.
type SessionManager struct {
	key     []byte
	ttl     time.Duration
	now     func() time.Time
	mu      sync.Mutex
	revoked map[string]time.Time
}

func NewSessionManager(secret string, ttl time.Duration) *SessionManager {
	sum := sha256.Sum256([]byte(secret))
	return &SessionManager{
		key:     sum[:],
		ttl:     ttl,
		now:     time.Now,
		revoked: make(map[string]time.Time),
	}
}

type sessionPayload struct {
	Username string `json:"u"`
	Expires  int64  `json:"e"`
	Nonce    string `json:"n"`
}

func (m *SessionManager) Mint(username string) (string, error) {
	nonce, err := randomSessionNonce()
	if err != nil {
		return "", err
	}
	p := sessionPayload{
		Username: username,
		Expires:  m.now().Add(m.ttl).Unix(),
		Nonce:    nonce,
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sig := m.sign(raw)
	return sessionTokenPrefix + "." +
		base64.RawURLEncoding.EncodeToString(raw) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

func (m *SessionManager) Verify(token string) (string, bool) {
	username, _, ok := m.VerifyWithExpiry(token)
	return username, ok
}

// verifyPayload checks the token's signature, shape, and expiry. It does not
// consult the revoked set, so Revoke can still identify a token it is about
// to invalidate.
func (m *SessionManager) verifyPayload(token string) (sessionPayload, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != sessionTokenPrefix {
		return sessionPayload{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return sessionPayload{}, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return sessionPayload{}, false
	}
	if !hmac.Equal(sig, m.sign(raw)) {
		return sessionPayload{}, false
	}
	var p sessionPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return sessionPayload{}, false
	}
	if p.Username == "" || p.Expires <= m.now().Unix() {
		return sessionPayload{}, false
	}
	return p, true
}

// VerifyWithExpiry is Verify plus the session's expiry, so the session
// endpoint can report when the stateless cookie stops being accepted.
func (m *SessionManager) VerifyWithExpiry(token string) (string, time.Time, bool) {
	p, ok := m.verifyPayload(token)
	if !ok {
		return "", time.Time{}, false
	}
	m.mu.Lock()
	_, revoked := m.revoked[revocationKey(token)]
	m.mu.Unlock()
	if revoked {
		return "", time.Time{}, false
	}
	return p.Username, time.Unix(p.Expires, 0), true
}

// Revoke invalidates a signed token until its own expiry. Logout calls this
// before clearing the cookie so a copied cookie cannot keep authenticating.
// The denylist is keyed by the token hash, so tokens minted before the nonce
// claim existed are revoked too.
func (m *SessionManager) Revoke(token string) bool {
	p, ok := m.verifyPayload(token)
	if !ok {
		return false
	}
	expires := time.Unix(p.Expires, 0)
	now := m.now()
	m.mu.Lock()
	if m.revoked == nil {
		m.revoked = make(map[string]time.Time)
	}
	for key, exp := range m.revoked {
		if !exp.After(now) {
			delete(m.revoked, key)
		}
	}
	m.revoked[revocationKey(token)] = expires
	m.mu.Unlock()
	return true
}

// revocationKey identifies a session token without storing the token itself.
func revocationKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hexEncode(sum[:])
}

func (m *SessionManager) sign(raw []byte) []byte {
	h := hmac.New(sha256.New, m.key)
	h.Write(raw)
	return h.Sum(nil)
}

func (m *SessionManager) FromRequest(r *http.Request) (string, bool) {
	username, _, ok := m.FromRequestWithExpiry(r)
	return username, ok
}

func (m *SessionManager) FromRequestWithExpiry(r *http.Request) (string, time.Time, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", time.Time{}, false
	}
	return m.VerifyWithExpiry(c.Value)
}

func (m *SessionManager) SetCookie(w http.ResponseWriter, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   int(m.ttl / time.Second),
	})
}

func clearSessionCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   -1,
	})
}

func randomSessionNonce() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hexEncode(b), nil
}

