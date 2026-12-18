// Operator session auth for the router.
//
// The password flow is the dashboard's existing one (PBKDF2-SHA256 over the
// operator_credentials hash/salt/iter), but the router cannot read Postgres.
// Credentials arrive as a mounted secret instead. Sessions are stateless,
// HMAC-signed cookies: no DB writes, no per-replica session table.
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

// SessionManager mints and verifies signed cookies without server state.
type SessionManager struct {
	key []byte
	ttl time.Duration
	now func() time.Time
}

func NewSessionManager(secret string, ttl time.Duration) *SessionManager {
	sum := sha256.Sum256([]byte(secret))
	return &SessionManager{key: sum[:], ttl: ttl, now: time.Now}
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
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != sessionTokenPrefix {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", false
	}
	if !hmac.Equal(sig, m.sign(raw)) {
		return "", false
	}
	var p sessionPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", false
	}
	if p.Username == "" || p.Expires <= m.now().Unix() {
		return "", false
	}
	return p.Username, true
}

func (m *SessionManager) sign(raw []byte) []byte {
	h := hmac.New(sha256.New, m.key)
	h.Write(raw)
	return h.Sum(nil)
}

func (m *SessionManager) FromRequest(r *http.Request) (string, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	return m.Verify(c.Value)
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

