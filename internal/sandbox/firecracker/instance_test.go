package firecracker

import "testing"

// TestDeadInstanceNotAlive pins the seam contract: a deadInstance (what
// Attach returns when the VM is unreachable) must report Alive()==false so
// reconcile-style callers respawn instead of assuming the agent is live.
func TestDeadInstanceNotAlive(t *testing.T) {
	inst := deadInstance("dead-test")
	if inst.Alive() {
		t.Fatal("deadInstance reported Alive() == true")
	}
}
