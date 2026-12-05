package tmux

import (
	"os/exec"
	"testing"

	basetmux "github.com/maquinista-labs/maquinista/internal/tmux"
)

// TestInstanceAlive covers the reconcile liveness contract: Alive() answers
// true while the window exists and false once it's gone (or for a handle
// whose session doesn't exist at all). Uses a real tmux server; skipped
// when the tmux binary is unavailable.
func TestInstanceAlive(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux binary not available")
	}

	// Nonexistent session: dead handle semantics.
	ghost := Instance{session: "maquinista-alive-ghost", id: "@999"}
	if ghost.Alive() {
		t.Fatal("window in nonexistent session reported Alive() == true")
	}

	p := Provider{}
	sess := "maquinista-alive-test"
	if err := p.EnsureSession(sess); err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	t.Cleanup(func() { basetmux.KillSession(sess) })

	inst, err := p.Spawn(sess, "alivetest", "/tmp", "sleep 30", nil)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if !inst.Alive() {
		t.Fatal("freshly spawned window reported Alive() == false")
	}
	if err := inst.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if inst.Alive() {
		t.Fatal("killed window still reported Alive() == true")
	}
}
