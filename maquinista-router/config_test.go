package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clearRouterEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"ROUTER_LISTEN", "MAQUINISTA_ROUTER_ADDR",
		"ROUTER_UPSTREAM_URL", "ROUTER_UPSTREAM_TOKEN",
		"ROUTER_AUTH_MODE", "ROUTER_SESSION_SECRET",
		"ROUTER_IDENTITY_SECRET",
		"ROUTER_COOKIE_SECURE", "ROUTER_TRUSTED_PROXIES",
		"ROUTER_RATE_LIMIT_PER_MIN", "ROUTER_LOGIN_RATE_LIMIT_PER_MIN",
		"ROUTER_MUTATION_RATE_LIMIT_PER_MIN",
		"ROUTER_OPERATORS", "ROUTER_OPERATORS_FILE",
		"ROUTER_OPERATOR_USERNAME", "ROUTER_OPERATOR_SALT",
		"ROUTER_OPERATOR_PASSWORD_HASH", "ROUTER_OPERATOR_ITER",
		"ROUTER_OPERATOR_PASSWORD",
		"ROUTER_ENGINE_WATCH_URL", "ROUTER_ENGINE_WATCH_INTERVAL",
		"ROUTER_ENGINE_WATCH_FAILURES", "ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN",
		"ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID", "ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadConfigRequiresUpstream(t *testing.T) {
	clearRouterEnv(t)
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ROUTER_UPSTREAM_URL is required") {
		t.Fatalf("error = %v; want missing upstream", err)
	}
}

func TestLoadConfigRejectsInvalidUpstream(t *testing.T) {
	for _, raw := range []string{
		"not a url",
		"https://",
		"ftp://gateway.example",
	} {
		t.Run(raw, func(t *testing.T) {
			clearRouterEnv(t)
			t.Setenv("ROUTER_UPSTREAM_URL", raw)
			if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ROUTER_UPSTREAM_URL") {
				t.Fatalf("error = %v; want invalid upstream", err)
			}
		})
	}
}

func TestLoadConfigRateLimitBudgets(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example")
	t.Setenv("ROUTER_AUTH_MODE", "none")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.APILimitPerMinute != defaultAPILimitPerMin || cfg.MutationLimitPerMinute != defaultMutationLimitPerMin {
		t.Fatalf("defaults = read %d mutation %d; want %d/%d",
			cfg.APILimitPerMinute, cfg.MutationLimitPerMinute, defaultAPILimitPerMin, defaultMutationLimitPerMin)
	}

	t.Setenv("ROUTER_RATE_LIMIT_PER_MIN", "900")
	t.Setenv("ROUTER_MUTATION_RATE_LIMIT_PER_MIN", "45")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig overrides: %v", err)
	}
	if cfg.APILimitPerMinute != 900 || cfg.MutationLimitPerMinute != 45 {
		t.Fatalf("overrides = read %d mutation %d; want 900/45",
			cfg.APILimitPerMinute, cfg.MutationLimitPerMinute)
	}
}

func TestLoadConfigPasswordRequiresOperators(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example")
	t.Setenv("ROUTER_AUTH_MODE", "password")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "requires ROUTER_OPERATORS") {
		t.Fatalf("error = %v; want operators requirement", err)
	}
}

func TestLoadConfigPasswordSessionSecret(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example")
	t.Setenv("ROUTER_AUTH_MODE", "password")
	t.Setenv("ROUTER_OPERATOR_USERNAME", "operator")
	t.Setenv("ROUTER_OPERATOR_PASSWORD", "pw")

	// Unset secret still boots, but with a random per-process key (documented
	// for single-replica use only).
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.SessionSecret == "" {
		t.Fatal("random session secret was not generated")
	}
	if len(cfg.Operators) != 1 || cfg.Operators["operator"].Password != "pw" {
		t.Fatalf("operators = %#v", cfg.Operators)
	}

	// A configured secret is used verbatim so sessions survive restarts.
	t.Setenv("ROUTER_SESSION_SECRET", "shared-secret")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with secret: %v", err)
	}
	if cfg.SessionSecret != "shared-secret" {
		t.Fatalf("SessionSecret = %q; want shared-secret", cfg.SessionSecret)
	}
}

func TestLoadConfigOperatorJSONShapes(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example")
	t.Setenv("ROUTER_AUTH_MODE", "none")

	t.Run("array", func(t *testing.T) {
		t.Setenv("ROUTER_OPERATORS", `[
			{"username":"a","password":"pa","iter":1000},
			{"username":"b","salt":"salt-b","hash":"ab","iter":2}
		]`)
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if len(cfg.Operators) != 2 || cfg.Operators["a"].Iter != 1000 || cfg.Operators["b"].Salt != "salt-b" {
			t.Fatalf("operators = %#v", cfg.Operators)
		}
	})

	t.Run("single object", func(t *testing.T) {
		t.Setenv("ROUTER_OPERATORS", `{"username":"solo","password":"p"}`)
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if len(cfg.Operators) != 1 || cfg.Operators["solo"].Iter != defaultPBKDF2Iter {
			t.Fatalf("operators = %#v", cfg.Operators)
		}
	})

	t.Run("file", func(t *testing.T) {
		t.Setenv("ROUTER_OPERATORS", "")
		path := filepath.Join(t.TempDir(), "operators.json")
		if err := os.WriteFile(path, []byte(`[{"username":"file-op","password":"p"}]`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ROUTER_OPERATORS_FILE", path)
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if _, ok := cfg.Operators["file-op"]; !ok {
			t.Fatalf("file operators = %#v", cfg.Operators)
		}
	})

	t.Run("invalid json", func(t *testing.T) {
		t.Setenv("ROUTER_OPERATORS", `[{"username":`)
		if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ROUTER_OPERATORS JSON") {
			t.Fatalf("error = %v; want JSON error", err)
		}
	})
}

func TestLoadConfigTrustedProxies(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example")
	t.Setenv("ROUTER_AUTH_MODE", "none")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.TrustedProxies) != 0 {
		t.Fatalf("default TrustedProxies = %v; want none", cfg.TrustedProxies)
	}

	t.Setenv("ROUTER_TRUSTED_PROXIES", "10.0.0.0/8, 192.168.1.5")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig trusted: %v", err)
	}
	if len(cfg.TrustedProxies) != 2 {
		t.Fatalf("TrustedProxies = %v; want two entries", cfg.TrustedProxies)
	}
	if !ipInNets([]byte{10, 1, 2, 3}, cfg.TrustedProxies) {
		t.Fatal("10.1.2.3 not inside trusted CIDR")
	}
	if !ipInNets([]byte{192, 168, 1, 5}, cfg.TrustedProxies) {
		t.Fatal("bare trusted IP not accepted")
	}

	t.Setenv("ROUTER_TRUSTED_PROXIES", "not-a-cidr")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ROUTER_TRUSTED_PROXIES") {
		t.Fatalf("error = %v; want trusted proxy error", err)
	}
}

func TestSessionExpiry(t *testing.T) {
	m := NewSessionManager("secret", time.Hour)
	now := time.Unix(1_700_000_000, 0)
	m.now = func() time.Time { return now }

	token, err := m.Mint("operator")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(59 * time.Minute)
	if _, ok := m.Verify(token); !ok {
		t.Fatal("session expired before its TTL")
	}
	now = now.Add(2 * time.Minute)
	if _, ok := m.Verify(token); ok {
		t.Fatal("session accepted after its TTL")
	}
}

func TestLoadConfigIdentityRequiresOperatorsFallback(t *testing.T) {
	clearRouterEnv(t)
	t.Setenv("ROUTER_UPSTREAM_URL", "https://gateway.example")
	t.Setenv("ROUTER_AUTH_MODE", "identity")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "requires ROUTER_OPERATORS") {
		t.Fatalf("error = %v; want operators fallback requirement", err)
	}

	t.Setenv("ROUTER_OPERATOR_USERNAME", "operator")
	t.Setenv("ROUTER_OPERATOR_PASSWORD", "pw")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "ROUTER_IDENTITY_SECRET") {
		t.Fatalf("error = %v; want identity secret requirement", err)
	}

	t.Setenv("ROUTER_IDENTITY_SECRET", "shared-identity-secret")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig identity: %v", err)
	}
	if cfg.AuthMode != "identity" || len(cfg.Operators) != 1 {
		t.Fatalf("identity config = mode=%q operators=%v", cfg.AuthMode, cfg.Operators)
	}
	if cfg.IdentitySecret != "shared-identity-secret" {
		t.Fatalf("IdentitySecret = %q; want shared-identity-secret", cfg.IdentitySecret)
	}
}
