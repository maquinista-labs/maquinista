package tmux

import (
	"errors"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// TestProviderImplementsSeam is a compile-time guard: the tmux backend
// must satisfy both sandbox interfaces. (Also asserted via package vars;
// duplicated here so a regression breaks the test run, not just the build.)
func TestProviderImplementsSeam(t *testing.T) {
	var _ sandbox.Provider = Provider{}
	var _ sandbox.Instance = Instance{}
}

func TestFor(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		backend string
		wantErr bool
	}{
		{name: "empty means default tmux", backend: "", wantErr: false},
		{name: "tmux", backend: "tmux", wantErr: false},
		{name: "unknown backend", backend: "firecracker", wantErr: true},
		{name: "typo backend", backend: "Tmux ", wantErr: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prov, err := For(tc.backend)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("For(%q): want error, got provider %v", tc.backend, prov)
				}
				if !errors.Is(err, sandbox.ErrBackendUnknown) {
					t.Fatalf("For(%q): error %v does not wrap sandbox.ErrBackendUnknown", tc.backend, err)
				}
				if prov != nil {
					t.Fatalf("For(%q): want nil provider on error, got %v", tc.backend, prov)
				}
				return
			}
			if err != nil {
				t.Fatalf("For(%q): unexpected error: %v", tc.backend, err)
			}
			if got := prov.Backend(); got != "tmux" {
				t.Fatalf("For(%q): Backend() = %q, want \"tmux\"", tc.backend, got)
			}
		})
	}
}

// TestAttachNeverProbes pins the P1 contract: Attach returns a handle
// without touching tmux (no exec), because liveness is only observable
// at I/O time. If someone adds a probe here, the sidecar/reconcile
// restart path changes behaviour — stop and reconsider (plan rev 2).
func TestAttachNeverProbes(t *testing.T) {
	t.Parallel()

	inst, err := (Provider{}).Attach("maquinista", "123")
	if err != nil {
		t.Fatalf("Attach: unexpected error: %v", err)
	}
	if inst.ID() != "123" {
		t.Fatalf("Attach: ID() = %q, want \"123\"", inst.ID())
	}
}
