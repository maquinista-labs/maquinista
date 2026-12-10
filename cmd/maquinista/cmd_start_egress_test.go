package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// MAQ-336: the provider-key → egress-cred bridge must map z.ai AND the
// baked default guest provider (openrouter) — the gap starved every VM leg
// after the systemd cutover (403 no_credential at first model call).
//
// Convention: an empty env value counts as absent (both the bridge and
// egress.EnvCredentialSource treat it that way), so tests simulate a
// missing var with "".
func TestBridgeProviderEgressCreds(t *testing.T) {
	const (
		keyZai  = "ZAI_API_KEY"
		keyOra  = "OPENROUTER_API_KEY"
		credZai = "MAQUINISTA_EGRESS_CRED_ZAI"
		credOra = "MAQUINISTA_EGRESS_CRED_OPENROUTER"
	)
	pin := func(t *testing.T, vars map[string]string) {
		t.Helper()
		for _, k := range []string{keyZai, keyOra, credZai, credOra} {
			t.Setenv(k, vars[k]) // "" simulates absent
		}
	}
	get := func(t *testing.T, k string) string {
		t.Helper()
		if v := os.Getenv(k); v != "" {
			return v
		}
		return "<absent>"
	}

	tests := []struct {
		name string
		env  map[string]string
		want map[string]string // egress var → expected value; "<absent>" = must stay unset
	}{
		{
			name: "both provider keys bridge to egress refs (bearer form)",
			env:  map[string]string{keyZai: "zk1", keyOra: "ok1"},
			want: map[string]string{credZai: "bearer:zk1", credOra: "bearer:ok1"},
		},
		{
			name: "explicit egress form wins over the provider key",
			env:  map[string]string{keyZai: "zk1", keyOra: "ok1", credOra: "bearer:operator-set"},
			want: map[string]string{credZai: "bearer:zk1", credOra: "bearer:operator-set"},
		},
		{
			name: "no keys anywhere — nothing set, no crash",
			env:  map[string]string{},
			want: map[string]string{credZai: "<absent>", credOra: "<absent>"},
		},
		{
			name: "partial — only the z.ai key set",
			env:  map[string]string{keyZai: "zk1"},
			want: map[string]string{credZai: "bearer:zk1", credOra: "<absent>"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pin(t, tc.env)
			bridgeProviderEgressCreds()
			for k, want := range tc.want {
				if got := get(t, k); got != want {
					t.Errorf("%s: expected %q, got %q", k, want, got)
				}
			}
		})
	}
}

// The bridge refs must cover every provider in agentspawn's guestModelRules
// (openrouter — the baked default — plus zai). agentspawn REFUSES the spawn
// of a provider missing from its map, and the egress proxy refuses requests
// for a ref missing here; this test keeps the two lists aligned so a new
// provider cannot boot guests this bridge cannot feed. Cross-package on
// purpose: the aligned list is the contract, the location is incidental.
func TestProviderEgressBridgesCoverGuestModelProviders(t *testing.T) {
	// agentspawn guestModelRules keys (internal/agentspawn/agentspawn.go).
	guestModelProviders := []string{"openrouter", "zai"}
	for _, p := range guestModelProviders {
		ref := strings.ToUpper(p)
		if !slices.ContainsFunc(providerEgressBridges, func(b [2]string) bool { return b[1] == ref }) {
			t.Errorf("guest model provider %q has no providerEgressBridges entry (ref %q) — guests on it would starve", p, ref)
		}
	}
}
