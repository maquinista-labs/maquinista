package main

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// TestPBKDF2MatchesOperatorCredentials pins a hash produced by the existing
// bot/Node scheme: pbkdf2-sha256(password, salt-as-UTF8-hex, iter, 32).
func TestPBKDF2MatchesOperatorCredentials(t *testing.T) {
	op := Operator{
		Username: "operator",
		Salt:     "00112233445566778899aabbccddeeff",
		Hash:     "6ea622091975f5c97d1446837865a1eb0222779ba2976056779a6712596b77d4",
		Iter:     1000,
	}
	if !verifyPassword(op, "hunter42") {
		t.Fatal("operator_credentials-compatible hash rejected")
	}
	if verifyPassword(op, "wrong") {
		t.Fatal("wrong password accepted")
	}
}

func TestHashPasswordRoundTrip(t *testing.T) {
	salt, hash, err := HashPassword("correct horse battery staple", 1000)
	if err != nil {
		t.Fatal(err)
	}
	op := Operator{Username: "operator", Salt: salt, Hash: hash, Iter: 1000}
	if !verifyPassword(op, "correct horse battery staple") {
		t.Fatal("HashPassword output did not verify")
	}
	if verifyPassword(op, "Correct horse battery staple") {
		t.Fatal("case-different password accepted")
	}
}

func TestRevokedNonceLessSessionReplayRejected(t *testing.T) {
	m := NewSessionManager("secret", time.Hour)
	raw, err := json.Marshal(sessionPayload{
		Username: "operator",
		Expires:  m.now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	token := sessionTokenPrefix + "." +
		base64.RawURLEncoding.EncodeToString(raw) + "." +
		base64.RawURLEncoding.EncodeToString(m.sign(raw))
	if _, ok := m.Verify(token); !ok {
		t.Fatal("nonce-less session did not verify")
	}
	if !m.Revoke(token) {
		t.Fatal("Revoke rejected a signed nonce-less token")
	}
	if _, ok := m.Verify(token); ok {
		t.Fatal("revoked nonce-less session verified")
	}
}

func TestRevokedSessionReplayRejected(t *testing.T) {
	m := NewSessionManager("secret", time.Hour)
	token, err := m.Mint("operator")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Verify(token); !ok {
		t.Fatal("fresh session did not verify")
	}
	if !m.Revoke(token) {
		t.Fatal("Revoke rejected a signed token")
	}
	if _, ok := m.Verify(token); ok {
		t.Fatal("revoked session verified")
	}
}
