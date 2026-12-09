package tmux

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
)

func TestIsWindowDead(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("something else"), false},
		{errors.New("session not found"), true},
		{errors.New("can't find window"), true},
		{errors.New("no such window: @5"), true},
	}
	for _, tt := range tests {
		got := IsWindowDead(tt.err)
		if got != tt.want {
			t.Errorf("IsWindowDead(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestHasChromeSeparator(t *testing.T) {
	noSep := "hello\nworld\n"
	if HasChromeSeparator(noSep) {
		t.Error("should not detect separator in plain text")
	}

	withSep := "some output\n" + string(make([]rune, 25)) + "\n"
	// Build a line with 25 ─ characters
	sepLine := ""
	for i := 0; i < 25; i++ {
		sepLine += "─"
	}
	withSep = "some output\n" + sepLine + "\n"
	if !HasChromeSeparator(withSep) {
		t.Error("should detect separator")
	}
}

func TestInsideTmux(t *testing.T) {
	// Just verify it doesn't panic — result depends on environment
	_ = InsideTmux()
}

// tmuxAvailable reports whether the tmux binary can talk to a server.
// The session-existence tests drive real tmux (the defect is tmux's own
// fnmatch target resolution, untestable with a fake), so they skip when
// no server is reachable — CI containers without a tmux server.
func tmuxAvailable(t *testing.T) {
	t.Helper()
	if err := exec.Command("tmux", "list-sessions").Run(); err != nil {
		t.Skipf("tmux server unreachable: %v", err)
	}
}

// probeSessionName mints a unique session name for one test run so probes
// never collide with real deployments or parallel test runs.
func probeSessionName(base string) string {
	return fmt.Sprintf("mqntest-%s-%d", base, os.Getpid())
}

func killProbeSession(t *testing.T, name string) {
	t.Helper()
	_ = exec.Command("tmux", "kill-session", "-t", "="+name).Run()
}

// C1 (plan: tmux-session-fnmatch): existence is exact. With only the
// prefix-superset session alive, SessionExists must be false for the
// prefix and true for the superset; EnsureSession must then create a
// session named exactly as requested.
func TestSessionExistsExactName(t *testing.T) {
	tmuxAvailable(t)

	super := probeSessionName("prefix-e2e")
	prefix := super[:len(super)-4] // proper prefix of super
	killProbeSession(t, super)
	killProbeSession(t, prefix)
	t.Cleanup(func() { killProbeSession(t, super); killProbeSession(t, prefix) })

	if err := exec.Command("tmux", "new-session", "-d", "-s", super, "-n", "_init").Run(); err != nil {
		t.Fatalf("seeding probe session %s: %v", super, err)
	}

	if SessionExists(prefix) {
		t.Errorf("SessionExists(%q) = true on fnmatch hit against %q — existence must be exact", prefix, super)
	}
	if !SessionExists(super) {
		t.Errorf("SessionExists(%q) = false — exact session must be found", super)
	}

	// EnsureSession must not treat the fnmatch hit as existence: it has to
	// create the real, exactly-named session.
	if err := EnsureSession(prefix); err != nil {
		t.Fatalf("EnsureSession(%q): %v", prefix, err)
	}
	if !SessionExists(prefix) {
		t.Errorf("EnsureSession(%q) did not create the exact-named session", prefix)
	}

	// Idempotent: a second call must not duplicate or error.
	if err := EnsureSession(prefix); err != nil {
		t.Fatalf("second EnsureSession(%q): %v", prefix, err)
	}
}

// C2 (plan: tmux-session-fnmatch): with both sessions alive, plain
// `-t <exact-name>` targeting lands in the exact session — the placement
// guarantee the whole fix rides on (tmux prefers the exact match).
func TestSessionExactTargeting(t *testing.T) {
	tmuxAvailable(t)

	super := probeSessionName("target-e2e")
	prefix := super[:len(super)-4]
	killProbeSession(t, super)
	killProbeSession(t, prefix)
	t.Cleanup(func() { killProbeSession(t, super); killProbeSession(t, prefix) })

	for _, s := range []string{super, prefix} {
		if err := exec.Command("tmux", "new-session", "-d", "-s", s, "-n", "_init").Run(); err != nil {
			t.Fatalf("seeding probe session %s: %v", s, err)
		}
	}

	if !SessionExists(prefix) || !SessionExists(super) {
		t.Fatalf("precondition failed: exact sessions not both visible")
	}

	wid, err := NewWindow(prefix, "mqn-probe-window", "/tmp", "", nil)
	if err != nil {
		t.Fatalf("NewWindow in %q: %v", prefix, err)
	}
	t.Cleanup(func() { _ = KillWindow(prefix, wid) })

	got, err := DisplayMessage(wid, "#{session_name}")
	if err != nil {
		t.Fatalf("DisplayMessage(%s): %v", wid, err)
	}
	if got != prefix {
		t.Errorf("window created via -t %q landed in session %q — fnmatch stole the target", prefix, got)
	}

	// And a prefix-sibling that does not exist must not satisfy existence.
	if SessionExists(probeSessionName("target-e")) {
		t.Errorf("SessionExists matched a session that was never created")
	}
}

// C3 (plan: tmux-session-fnmatch): KillSession must not glob. Killing a
// name that only prefix-matches a live session is a no-op, and the live
// session survives; an exact kill removes exactly its session.
func TestKillSessionExactOnly(t *testing.T) {
	tmuxAvailable(t)

	super := probeSessionName("kill-e2e")
	prefix := super[:len(super)-4]
	killProbeSession(t, super)
	killProbeSession(t, prefix)
	t.Cleanup(func() { killProbeSession(t, super); killProbeSession(t, prefix) })

	if err := exec.Command("tmux", "new-session", "-d", "-s", super, "-n", "_init").Run(); err != nil {
		t.Fatalf("seeding probe session %s: %v", super, err)
	}

	// Prefix-only kill: must be a harmless no-op, super survives.
	if err := KillSession(prefix); err != nil {
		t.Fatalf("KillSession(%q) (prefix-only): %v", prefix, err)
	}
	if !SessionExists(super) {
		t.Fatalf("KillSession(%q) globbed onto %q and killed it", prefix, super)
	}

	// Exact kill: removes exactly its own session.
	if err := KillSession(super); err != nil {
		t.Fatalf("KillSession(%q) (exact): %v", super, err)
	}
	if SessionExists(super) {
		t.Errorf("KillSession(%q) left the session alive", super)
	}
}
