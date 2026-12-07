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
