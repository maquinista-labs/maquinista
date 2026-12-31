package pipeline

import (
	"strings"
	"testing"
	"time"
)

func TestTicketsConfig_Disabled(t *testing.T) {
	t.Setenv("MAQUINISTA_TICKETS_API_KEY", "")  // unset
	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "")  // unset
	t.Setenv("MAQUINISTA_TICKETS_PROJECT", "")  // unset
	t.Setenv("MAQUINISTA_PROJECT", "")          // unset
	t.Setenv("MAQUINISTA_TICKETS_POLL", "")     // unset
	t.Setenv("MAQUINISTA_TICKETS_PROVIDER", "") // unset
	if cfg := FromEnv(); cfg.Enabled() {
		t.Error("bridge enabled with no API key and no team")
	}

	t.Setenv("MAQUINISTA_TICKETS_API_KEY", "some-key")
	if cfg := FromEnv(); cfg.Enabled() {
		t.Error("bridge enabled with a key but no team")
	}

	t.Setenv("MAQUINISTA_TICKETS_API_KEY", "")
	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "team-maq")
	if cfg := FromEnv(); cfg.Enabled() {
		t.Error("bridge enabled with a team but no key")
	}
}

func TestTicketsConfig_Enabled(t *testing.T) {
	t.Setenv("MAQUINISTA_TICKETS_PROVIDER", "") // unset → default
	t.Setenv("MAQUINISTA_TICKETS_API_KEY", "some-key")
	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "team-maq")
	t.Setenv("MAQUINISTA_TICKETS_PROJECT", "")
	t.Setenv("MAQUINISTA_PROJECT", "brisa")
	t.Setenv("MAQUINISTA_TICKETS_POLL", "")

	cfg := FromEnv()
	if !cfg.Enabled() {
		t.Fatal("bridge disabled with key + team set")
	}
	if cfg.Provider != "linear" {
		t.Errorf("default provider = %q, want linear", cfg.Provider)
	}
	if cfg.Interval != 60*time.Second {
		t.Errorf("default interval = %s, want 60s", cfg.Interval)
	}
	if cfg.Project != "brisa" {
		t.Errorf("project fallback = %q, want brisa (MAQUINISTA_PROJECT)", cfg.Project)
	}
	if cfg.TeamID != "team-maq" || cfg.APIKey != "some-key" {
		t.Errorf("team/key not picked up: %q/%q", cfg.TeamID, cfg.APIKey)
	}

	t.Setenv("MAQUINISTA_TICKETS_POLL", "5s")
	if cfg := FromEnv(); cfg.Interval != 5*time.Second {
		t.Errorf("override interval = %s, want 5s", cfg.Interval)
	}

	t.Setenv("MAQUINISTA_TICKETS_POLL", "not-a-duration")
	if cfg := FromEnv(); cfg.Interval != 60*time.Second {
		t.Errorf("invalid override interval = %s, want the 60s default", cfg.Interval)
	}

	t.Setenv("MAQUINISTA_TICKETS_PROJECT", "brisa-prod")
	if cfg := FromEnv(); cfg.Project != "brisa-prod" {
		t.Errorf("explicit project = %q, want brisa-prod to win over the fallback", cfg.Project)
	}

	t.Setenv("MAQUINISTA_TICKETS_PROVIDER", "jira")
	if cfg := FromEnv(); cfg.Provider != "jira" {
		t.Errorf("provider = %q, want jira (provider is a config knob, not hardcoded)", cfg.Provider)
	}
}

// TestNativeProviderConfig pins the ADR-0034 D5 contract: native needs a
// project/team id and no external credential, a missing native project is a
// startup error (not a silent no-op), and the factory hands the native
// provider the engine pool while refusing a nil one.
func TestNativeProviderConfig(t *testing.T) {
	t.Setenv("MAQUINISTA_TICKETS_PROVIDER", "native")
	t.Setenv("MAQUINISTA_TICKETS_API_KEY", "") // native must not require a Linear key
	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "maq")
	t.Setenv("MAQUINISTA_TICKETS_PROJECT", "brisa")

	cfg := FromEnv()
	if cfg.ProviderName() != "native" {
		t.Fatalf("provider = %q, want native", cfg.ProviderName())
	}
	if !cfg.Enabled() {
		t.Fatal("native bridge disabled with a project id and no API key")
	}
	if cfg.ExternalCredential() {
		t.Fatal("native reports an external credential; the board is engine-local")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate(native with project): %v", err)
	}

	if _, err := NewProvider("native", "", nil); err == nil {
		t.Fatal("NewProvider(native, nil pool) accepted; want a database-pool error")
	}
	pool := testPool(t)
	p, err := NewProvider("native", "", pool)
	if err != nil {
		t.Fatalf("NewProvider(native, pool): %v", err)
	}
	if _, ok := p.(*NativeProvider); !ok {
		t.Fatalf("NewProvider(native, pool) = %T, want *NativeProvider", p)
	}

	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "")
	cfg = FromEnv()
	if cfg.Enabled() {
		t.Fatal("native bridge enabled with no project/team id")
	}
	err = cfg.Validate()
	if err == nil {
		t.Fatal("Validate(native without project) = nil; want a startup error")
	}
	if !strings.Contains(err.Error(), "MAQUINISTA_TICKETS_TEAM_ID") {
		t.Fatalf("Validate(native without project) = %v; want it to name MAQUINISTA_TICKETS_TEAM_ID", err)
	}
}

// TestBridgeConfig pins the provider-aware enable/validate contract for both
// supported providers and the actionable refusal of an unknown one.
func TestBridgeConfig(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		apiKey     string
		team       string
		wantName   string
		wantEnable bool
		wantCred   bool
		wantErr    string
	}{
		{name: "linear complete", provider: "linear", apiKey: "k", team: "team", wantName: "linear", wantEnable: true, wantCred: true},
		{name: "linear missing key", provider: "linear", team: "team", wantName: "linear"},
		{name: "linear default", provider: "", apiKey: "k", team: "team", wantName: "linear", wantEnable: true, wantCred: true},
		{name: "native complete", provider: "native", team: "maq", wantName: "native", wantEnable: true},
		{name: "native key ignored", provider: "native", apiKey: "not-used", team: "maq", wantName: "native", wantEnable: true},
		{name: "native missing project", provider: "native", wantName: "native", wantErr: "MAQUINISTA_TICKETS_TEAM_ID"},
		{name: "unknown", provider: "jira", apiKey: "k", team: "team", wantName: "jira", wantErr: "supported: native, linear"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := TicketsConfig{Provider: tc.provider, APIKey: tc.apiKey, TeamID: tc.team}
			if got := cfg.ProviderName(); got != tc.wantName {
				t.Errorf("ProviderName() = %q, want %q", got, tc.wantName)
			}
			if got := cfg.Enabled(); got != tc.wantEnable {
				t.Errorf("Enabled() = %v, want %v", got, tc.wantEnable)
			}
			if got := cfg.ExternalCredential(); got != tc.wantCred {
				t.Errorf("ExternalCredential() = %v, want %v", got, tc.wantCred)
			}
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Validate() = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}
