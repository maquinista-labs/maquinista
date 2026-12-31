package sidecar

// MAQ-288 regression tests: driverFor must resolve the PTY driver per
// agent from the agents row's instance-handle shape, not from the
// fleet-global sandbox backend. agentspawn mints tmux-native panes
// directly regardless of the configured backend, so a firecracker global
// backend plus a "@N" tmux handle is a supported mixed-fleet state — the
// exact incident that died every message in the inbox with
// `firecracker: bad instance id "@216"`.

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// stubInstance records the keys driven into it and can be told to fail
// with a given send error.
type stubInstance struct {
	id      string
	keys    []string
	sendErr error
}

func (i *stubInstance) ID() string                       { return i.id }
func (i *stubInstance) SendKeys(text string) error       { i.keys = append(i.keys, text); return nil }
func (i *stubInstance) CapturePane(bool) (string, error) { return "", nil }
func (i *stubInstance) Kill() error                      { return nil }
func (i *stubInstance) Alive() bool                      { return true }
func (i *stubInstance) SendKeysWithDelay(text string, _ int) error {
	i.keys = append(i.keys, text)
	return i.sendErr
}

// stubProvider records Attach targets. backend is switchable so tests can
// model a firecracker fleet with tmux-native members (and vice versa).
type stubProvider struct {
	backend  string
	attached []string
	inst     *stubInstance
}

func (p *stubProvider) Backend() string { return p.backend }
func (p *stubProvider) EnsureSession(string) error {
	return nil
}
func (p *stubProvider) Spawn(_, id, _, _ string, _ map[string]string) (sandbox.Instance, error) {
	return p.inst, nil
}
func (p *stubProvider) Attach(_, id string) (sandbox.Instance, error) {
	p.attached = append(p.attached, id)
	return p.inst, nil
}

// newDispatchManager builds a bare Manager around the two provider seams
// and the test pool: prov models the fleet-global backend, tmuxProv the
// dedicated tmux drive path (MAQ-288: tmux handles must never ride the
// fleet provider — a firecracker Attach rejects "@N" ids).
func newDispatchManager(pool *pgxpool.Pool, prov, tmuxProv sandbox.Provider) *Manager {
	return &Manager{
		pool:     pool,
		session:  "maquinista",
		prov:     prov,
		tmuxProv: tmuxProv,
		running:  make(map[string]*managedSidecar),
	}
}

// setHandle rewrites the agent's canonical instance_ref. The backend is
// inferred from the handle shape for these fixtures (tmux pane "@N" vs VM
// leg id); production writers get it from the provider seam.
func setHandle(t *testing.T, pool *pgxpool.Pool, agentID, handle string) {
	t.Helper()
	ref := sandbox.FormatInstanceRef("tmux", handle)
	if !sandbox.IsTmuxHandle(handle) {
		ref = sandbox.FormatInstanceRef("firecracker", handle)
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE agents SET instance_ref=$2 WHERE id=$1`, agentID, ref); err != nil {
		t.Fatalf("set handle: %v", err)
	}
}

// agentStatus reads the agents row's status (the tmux vanish-guard target).
func agentStatus(t *testing.T, pool *pgxpool.Pool, agentID string) string {
	t.Helper()
	var status string
	if err := pool.QueryRow(context.Background(),
		`SELECT status FROM agents WHERE id=$1`, agentID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	return status
}

// TestDriverFor_TmuxHandleUnderFirecrackerBackend is the incident
// regression: a "@N" handle under a firecracker global backend must go
// through the tmux send-keys path, never the VM attach.
func TestDriverFor_TmuxHandleUnderFirecrackerBackend(t *testing.T) {
	pool := setupManager(t, "mixed-agent")
	setHandle(t, pool, "mixed-agent", "@216")

	inst := &stubInstance{id: "@216"}
	prov := &stubProvider{backend: "firecracker", inst: inst}
	tmuxProv := &stubProvider{backend: "tmux", inst: inst}
	m := newDispatchManager(pool, prov, tmuxProv)

	err := m.driverFor("mixed-agent").Drive(context.Background(), "hello pane")
	if err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if len(prov.attached) != 0 {
		t.Errorf("fleet provider attached %v, want nothing — a firecracker " +
			"Attach rejects \"@N\" ids (bad instance id)", prov.attached)
	}
	if len(tmuxProv.attached) != 1 || tmuxProv.attached[0] != "@216" {
		t.Errorf("tmux provider attached to %v, want [\"@216\"]", tmuxProv.attached)
	}
	if len(inst.keys) != 1 || inst.keys[0] != "hello pane" {
		t.Errorf("keys = %v, want the inbox text", inst.keys)
	}
}

// TestDriverFor_VMHandleUnderFirecrackerBackend: a VM-shaped handle under
// a firecracker global backend keeps the VM attach path (P4 contract).
func TestDriverFor_VMHandleUnderFirecrackerBackend(t *testing.T) {
	pool := setupManager(t, "vm-agent")
	setHandle(t, pool, "vm-agent", "vm-agent")

	inst := &stubInstance{id: "vm-agent"}
	prov := &stubProvider{backend: "firecracker", inst: inst}
	m := newDispatchManager(pool, prov, &stubProvider{backend: "tmux"})

	if err := m.driverFor("vm-agent").Drive(context.Background(), "hello vm"); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if len(prov.attached) != 1 || prov.attached[0] != "vm-agent" {
		t.Errorf("provider attached to %v, want [\"vm-agent\"]", prov.attached)
	}
	if len(inst.keys) != 1 || inst.keys[0] != "hello vm" {
		t.Errorf("keys = %v, want the inbox text", inst.keys)
	}
}

// TestDriverFor_TmuxHandleUnderTmuxBackend: the pure-tmux fleet keeps the
// historical path.
func TestDriverFor_TmuxHandleUnderTmuxBackend(t *testing.T) {
	pool := setupManager(t, "tmux-agent")
	setHandle(t, pool, "tmux-agent", "@42")

	inst := &stubInstance{id: "@42"}
	prov := &stubProvider{backend: "tmux", inst: inst}
	tmuxProv := &stubProvider{backend: "tmux", inst: inst}
	m := newDispatchManager(pool, prov, tmuxProv)

	if err := m.driverFor("tmux-agent").Drive(context.Background(), "hello"); err != nil {
		t.Fatalf("Drive: %v", err)
	}
	if len(inst.keys) != 1 {
		t.Fatalf("keys = %v, want one drive", inst.keys)
	}
	if len(tmuxProv.attached) != 1 || tmuxProv.attached[0] != "@42" {
		t.Errorf("tmux provider attached to %v, want [\"@42\"]", tmuxProv.attached)
	}
	if len(prov.attached) != 0 {
		t.Errorf("fleet provider attached %v, want nothing (tmux drives ride the tmux seam)", prov.attached)
	}
}

// TestDriverFor_TmuxVanishMarksStopped pins the tmux driver's
// vanished-window contract after the refactor: a missing-window send
// error on a "@N" handle still marks the agent stopped.
func TestDriverFor_TmuxVanishMarksStopped(t *testing.T) {
	pool := setupManager(t, "vanish-agent")
	setHandle(t, pool, "vanish-agent", "@7")

	inst := &stubInstance{id: "@7", sendErr: errors.New("can't find window: @7")}
	prov := &stubProvider{backend: "firecracker", inst: inst} // mixed fleet
	tmuxProv := &stubProvider{backend: "tmux", inst: inst}
	m := newDispatchManager(pool, prov, tmuxProv)

	if err := m.driverFor("vanish-agent").Drive(context.Background(), "x"); err == nil {
		t.Fatal("Drive must surface the vanish error")
	}
	if got := agentStatus(t, pool, "vanish-agent"); got != "stopped" {
		t.Errorf("status = %q, want stopped", got)
	}
}

// TestDriverFor_VMSendErrorKeepsRunning: the same send error on a VM
// handle must NOT trip the tmux vanish-guard — VM agents are not parked
// on a failed drive (the row fails with retry instead).
func TestDriverFor_VMSendErrorKeepsRunning(t *testing.T) {
	pool := setupManager(t, "vm-dead")
	setHandle(t, pool, "vm-dead", "vm-dead")

	inst := &stubInstance{id: "vm-dead", sendErr: errors.New("can't find window: vm-dead")}
	prov := &stubProvider{backend: "firecracker", inst: inst}
	m := newDispatchManager(pool, prov, &stubProvider{backend: "tmux"})

	if err := m.driverFor("vm-dead").Drive(context.Background(), "x"); err == nil {
		t.Fatal("Drive must surface the send error")
	}
	if got := agentStatus(t, pool, "vm-dead"); got != "running" {
		t.Errorf("status = %q, want running (vm drives never mark stopped)", got)
	}
}

// TestDriverFor_EmptyHandleFails: an agent row with no instance handle
// fails the drive loudly instead of attaching to nothing.
func TestDriverFor_EmptyHandleFails(t *testing.T) {
	pool := setupManager(t, "bare-agent")
	setHandle(t, pool, "bare-agent", "")

	prov := &stubProvider{backend: "firecracker", inst: &stubInstance{}}
	m := newDispatchManager(pool, prov, &stubProvider{backend: "tmux"})

	err := m.driverFor("bare-agent").Drive(context.Background(), "x")
	if err == nil {
		t.Fatal("Drive must fail on an empty instance handle")
	}
}
