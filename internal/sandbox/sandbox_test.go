package sandbox

import "testing"

// TestIsTmuxHandle pins the handle-shape contract the per-agent drive
// dispatch leans on (MAQ-288): tmux window ids (#{window_id}) are always
// "@N"; firecracker instance ids (the agent id, guarded by the provider's
// vmIDRe) can never carry '@'.
func TestIsTmuxHandle(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"@216", true},
		{"@1", true},
		{"@", false},
		{"", false},
		{"reviewer-fec9ee60-r2", false},
		{"vm.agent-1", false},
		{"@216 ", false}, // no trimming: handles are DB-written verbatim
	}
	for _, c := range cases {
		if got := IsTmuxHandle(c.in); got != c.want {
			t.Errorf("IsTmuxHandle(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestInstanceRefFormatAndSplit pins the canonical agents.instance_ref
// contract (MAQ-521): "<backend>:<id>", empty when there is no live instance,
// and a legacy bare handle reported as unrecognized so callers can fall back
// to the old tmux shape.
func TestInstanceRefFormatAndSplit(t *testing.T) {
	cases := []struct {
		backend, id string
		ref         string
	}{
		{"tmux", "@216", "tmux:@216"},
		{"firecracker", "reviewer-t1-r3", "firecracker:reviewer-t1-r3"},
		{"tmux", "", ""},
		{"", "@216", ""},
		{" tmux ", " @216 ", "tmux:@216"},
	}
	for _, c := range cases {
		if got := FormatInstanceRef(c.backend, c.id); got != c.ref {
			t.Errorf("FormatInstanceRef(%q,%q) = %q, want %q", c.backend, c.id, got, c.ref)
		}
	}

	for _, c := range []struct {
		ref      string
		backend  string
		id       string
		recognized bool
	}{
		{"tmux:@216", "tmux", "@216", true},
		{"firecracker:reviewer-t1-r3", "firecracker", "reviewer-t1-r3", true},
		{"vm-leg-7", "", "vm-leg-7", false},
		{"tmux:", "", "tmux:", false},
		{"", "", "", false},
	} {
		backend, id, ok := SplitInstanceRef(c.ref)
		if backend != c.backend || id != c.id || ok != c.recognized {
			t.Errorf("SplitInstanceRef(%q) = (%q,%q,%v), want (%q,%q,%v)",
				c.ref, backend, id, ok, c.backend, c.id, c.recognized)
		}
	}
}
