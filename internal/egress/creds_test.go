package egress

// Tests for EnvCredentialSource: the env-var value forms, the fail-closed
// behavior on missing credentials, and the TTL cache. A wrong Authorization
// header here surfaces only as an opaque upstream 401 on the real box, so the
// exact header strings are asserted.

import (
	"context"
	"strings"
	"testing"
	"time"
)

const envKey = "MAQUINISTA_EGRESS_CRED_GH"

func TestEnvCredentialSourceForms(t *testing.T) {
	cases := []struct {
		name    string
		envVal  string
		want    string
		wantErr bool
		errHint string
	}{
		{
			name:   "bearer form",
			envVal: "bearer:test-token",
			want:   "Bearer test-token",
		},
		{
			// base64("user:pass") = "dXNlcjpwYXNz" — asserted literally: a
			// wrongly padded or percent-decoded value would fail upstream auth
			// in a way nobody can debug from the guest side.
			name:   "basic form",
			envVal: "basic:user:pass",
			want:   "Basic dXNlcjpwYXNz",
		},
		{
			// Unprefixed values are the common case (PATs, API keys) and must
			// become Bearer tokens, not be sent raw.
			name:   "bare value falls back to bearer",
			envVal: "test-token",
			want:   "Bearer test-token",
		},
		{
			name:    "bearer form with empty token is invalid",
			envVal:  "bearer:",
			wantErr: true,
			errHint: "bearer form must be",
		},
		{
			name:    "basic form without a password separator is invalid",
			envVal:  "basic:onlyuser",
			wantErr: true,
			errHint: "basic form must be",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envKey, tc.envVal)
			src := NewEnvCredentialSource()
			got, err := src.Credential(context.Background(), "gh")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				if !strings.Contains(err.Error(), tc.errHint) {
					t.Fatalf("error %q missing hint %q", err, tc.errHint)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Authorization value = %q, want %q", got, tc.want)
			}
		})
	}
}

// A missing or empty credential_ref must error — fail closed — never resolve
// to an empty Authorization header that would be sent anonymously upstream.
func TestEnvCredentialSourceMissing(t *testing.T) {
	t.Run("ref absent from environment", func(t *testing.T) {
		t.Setenv(envKey, "") // "present but empty" counts as absent
		src := NewEnvCredentialSource()
		_, err := src.Credential(context.Background(), "gh")
		if err == nil {
			t.Fatal("want error for missing credential")
		}
		if !strings.Contains(err.Error(), "not present in environment") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("empty ref", func(t *testing.T) {
		src := NewEnvCredentialSource()
		_, err := src.Credential(context.Background(), "")
		if err == nil || !strings.Contains(err.Error(), "empty credential_ref") {
			t.Fatalf("want empty-ref error, got %v", err)
		}
	})
}

// The box's .env ships the GitHub PAT as MAQUINISTA_EGRESS_CRED_GH while
// the relay's canonical ref is "github". Both must resolve to the same
// Authorization value, and the canonical spelling must still win when both
// are present.
func TestEnvCredentialSourceAliasesGitHubGH(t *testing.T) {
	t.Run("GH resolves canonical github ref", func(t *testing.T) {
		t.Setenv("MAQUINISTA_EGRESS_CRED_GITHUB", "")
		t.Setenv("MAQUINISTA_EGRESS_CRED_GH", "basic:x-access-token:box-pat")
		src := NewEnvCredentialSource()
		got, err := src.Credential(context.Background(), "github")
		if err != nil {
			t.Fatalf("GH alias must resolve the github ref: %v", err)
		}
		// base64("x-access-token:box-pat") = "eC1hY2Nlc3MtdG9rZW46Ym94LXBhdA=="
		if want := "Basic eC1hY2Nlc3MtdG9rZW46Ym94LXBhdA=="; got != want {
			t.Fatalf("Authorization value = %q, want %q", got, want)
		}
	})

	t.Run("canonical github wins over GH", func(t *testing.T) {
		t.Setenv("MAQUINISTA_EGRESS_CRED_GITHUB", "bearer:canonical")
		t.Setenv("MAQUINISTA_EGRESS_CRED_GH", "bearer:alias")
		src := NewEnvCredentialSource()
		got, err := src.Credential(context.Background(), "github")
		if err != nil || got != "Bearer canonical" {
			t.Fatalf("canonical env must win: got %q (%v), want Bearer canonical", got, err)
		}
	})
}

// The cache must serve a previously resolved value while inside the TTL —
// even if the environment changed underneath (env rotation is invisible to a
// running process by design) — and re-read once the TTL elapsed. `now` is
// injectable precisely so this is deterministic instead of sleep-racy.
func TestEnvCredentialSourceCachesUntilTTL(t *testing.T) {
	cur := time.Unix(1700000000, 0)
	src := &EnvCredentialSource{TTL: time.Hour, now: func() time.Time { return cur }}

	t.Setenv(envKey, "bearer:test-token")
	v1, err := src.Credential(context.Background(), "gh")
	if err != nil || v1 != "Bearer test-token" {
		t.Fatalf("first read = %q, %v; want Bearer test-token", v1, err)
	}

	// Rotate the env within the TTL: the cached value must be served.
	t.Setenv(envKey, "bearer:test-token-2")
	v2, err := src.Credential(context.Background(), "gh")
	if err != nil || v2 != "Bearer test-token" {
		t.Fatalf("within TTL the cached value must be served: got %q (%v)", v2, err)
	}

	// Past the TTL the rotated value must be picked up.
	cur = cur.Add(2 * time.Hour)
	v3, err := src.Credential(context.Background(), "gh")
	if err != nil || v3 != "Bearer test-token-2" {
		t.Fatalf("after TTL the fresh env value must be served: got %q (%v)", v3, err)
	}
}

// TTL <= 0 means "use the 5-minute default", NOT "no cache": with a zero TTL
// a rotated env value stays invisible until the default expires. Pin this so
// nobody "fixes" zero-TTL semantics into either a per-request env stat or an
// accidental cache bypass.
func TestEnvCredentialSourceZeroTTLMeansDefaultCache(t *testing.T) {
	cur := time.Unix(1700000000, 0)
	src := &EnvCredentialSource{now: func() time.Time { return cur }} // TTL zero

	t.Setenv(envKey, "bearer:test-token")
	if v, err := src.Credential(context.Background(), "gh"); err != nil || v != "Bearer test-token" {
		t.Fatalf("first read = %q, %v; want Bearer test-token", v, err)
	}
	t.Setenv(envKey, "bearer:test-token-2")
	cur = cur.Add(time.Minute) // still inside the implicit 5m default
	if v, err := src.Credential(context.Background(), "gh"); err != nil || v != "Bearer test-token" {
		t.Fatalf("zero TTL caches with the 5m default: got %q (%v)", v, err)
	}
}
