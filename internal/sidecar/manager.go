package sidecar

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	sandboxtmux "github.com/maquinista-labs/maquinista/internal/sandbox/tmux"
)

// noopTailer blocks until ctx is cancelled. Phase 1 uses this because the
// monitor still owns transcript observation; Phase 2 replaces it with a
// real per-agent tailer that moves transcript tailing into the sidecar.
type noopTailer struct{}

func (noopTailer) Tail(ctx context.Context, ch chan<- TranscriptEvent) error {
	defer close(ch)
	<-ctx.Done()
	return ctx.Err()
}

// isTmuxWindowMissing returns true when tmux can't find the target window
// (killed, renamed, or session recreated).
func isTmuxWindowMissing(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "can't find window") ||
		strings.Contains(s, "no such window") ||
		strings.Contains(s, "no current window")
}

// managedSidecar tracks a running SidecarRunner goroutine.
type managedSidecar struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Manager supervises one SidecarRunner per live agent. It starts sidecars
// for all live agents at boot and allows dynamic Spawn/Teardown as the
// fleet changes. Sync can be called periodically to pick up agents that
// came online after Boot.
type Manager struct {
	pool    *pgxpool.Pool
	session string                        // tmux session name (e.g. "maquinista")
	onClaim func(agentID, inboxID string) // forwarded to each sidecar's Config.OnClaim
	prov    sandbox.Provider              // P1 seam: where agent panes live (tmux today)
	// tmuxProv drives tmux-native panes regardless of the fleet backend
	// (MAQ-288): a firecracker provider's Attach rejects "@N" handles
	// (vmIDRe forbids '@'), so the tmux drive path must never ride prov.
	tmuxProv sandbox.Provider

	// CaptureTranscript is the ADR-0032 transition hook (wired by the cmd
	// layer). nil disables capture; the monitor sweep remains the backstop.
	CaptureTranscript func(ctx context.Context, agentID, reason string) error

	mu        sync.Mutex
	running   map[string]*managedSidecar
	parentCtx context.Context
}

// NewManager creates a Manager. prov is the sandbox provider used to reach
// agent panes — nil means the tmux provider. onClaim is called by each
// sidecar just before it drives an inbox row into the PTY; the monitor's
// OutboxSink reads this mapping to stamp in_reply_to on outbox rows.
// May be nil.
func NewManager(pool *pgxpool.Pool, tmuxSession string, onClaim func(agentID, inboxID string), prov sandbox.Provider) *Manager {
	if prov == nil {
		prov = sandboxtmux.Provider{}
	}
	return &Manager{
		pool:     pool,
		session:  tmuxSession,
		onClaim:  onClaim,
		prov:     prov,
		tmuxProv: sandboxtmux.Provider{},
		running:  make(map[string]*managedSidecar),
	}
}

// Boot calls Sync once after storing the parent context. Call this at
// daemon startup after reconcileAgentPanes has brought agents online.
func (m *Manager) Boot(ctx context.Context) (int, error) {
	m.mu.Lock()
	m.parentCtx = ctx
	m.mu.Unlock()
	return m.Sync(ctx)
}

// Sync reconciles the running sidecar set with the DB's live-agent set. It
// starts sidecars for agents that just came online AND retires the sidecars
// of agents that left the live set (retired/dead/stop_requested). Retiring
// cancels the sidecar's ctx, which closes its LISTEN connection immediately —
// without this, every agent that ever ran leaked one Postgres connection
// until daemon shutdown (MAQ-372: 90 stale listeners exhausted
// max_connections and froze the pipeline). Returns the number started.
func (m *Manager) Sync(ctx context.Context) (int, error) {
	rows, err := m.pool.Query(ctx, `
		SELECT id FROM agents
		WHERE status IN ('running','idle','working')
		  AND instance_ref <> ''
		  AND stop_requested = FALSE
	`)
	if err != nil {
		return 0, fmt.Errorf("sidecar manager sync: %w", err)
	}
	var ids []string
	live := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
		live[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	m.mu.Lock()
	started := 0
	for _, id := range ids {
		if _, exists := m.running[id]; !exists {
			m.spawnLocked(id)
			started++
		}
	}
	retired := m.retireMissingLocked(live)
	m.mu.Unlock()

	if started > 0 {
		log.Printf("sidecar manager: started %d new sidecar(s) (%d total)",
			started, len(live))
	}
	if len(retired) > 0 {
		log.Printf("sidecar manager: retired %d sidecar(s) whose agent left the live set", len(retired))
	}
	return started, nil
}

// retireMissingLocked removes and cancels every running sidecar whose agent is
// not in the live set. Entries leave the map before cancellation so a
// concurrent Sync can start a fresh sidecar if the agent comes back; the exit
// path only deletes its own managedSidecar pointer.
func (m *Manager) retireMissingLocked(live map[string]bool) []*managedSidecar {
	var retired []*managedSidecar
	for id, ms := range m.running {
		if live[id] {
			continue
		}
		delete(m.running, id)
		ms.cancel()
		retired = append(retired, ms)
	}
	return retired
}

// Spawn starts a sidecar for agentID immediately without querying the DB.
// Use this when you know an agent just came online. No-op if already running.
func (m *Manager) Spawn(agentID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.running[agentID]; exists {
		return
	}
	m.spawnLocked(agentID)
}

// Teardown stops the sidecar for agentID and blocks until it exits.
// No-op if no sidecar is running for agentID.
func (m *Manager) Teardown(agentID string) {
	m.mu.Lock()
	ms, ok := m.running[agentID]
	m.mu.Unlock()
	if !ok {
		return
	}
	ms.cancel()
	<-ms.done
	log.Printf("sidecar manager: tore down sidecar for agent %s", agentID)
}

// ActiveCount returns the number of currently running sidecars.
func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.running)
}

// driverFor selects the PTY driver for agentID at drive time (MAQ-288).
// Each Drive re-reads the agents row's instance handle and dispatches on
// its shape — sandbox.IsTmuxHandle — instead of on the fleet-global
// backend. agentspawn mints tmux-native panes directly (internal/tmux
// NewWindow) regardless of the configured sandbox backend, so with
// MAQUINISTA_SANDBOX_BACKEND=firecracker a tmux-native agent's "@N" handle
// used to be fed to the provider's VM attach: every message died in the
// inbox with `firecracker: bad instance id "@N"` (5 attempts → dead row,
// first message never reached the pane). Backend selection stays a
// spawn-time concern: the global backend decides where NEW panes are
// minted (reconcile/respawn via prov.Spawn); the drive path follows the
// handle each agent actually carries. The tmux branch attaches through
// the dedicated tmux provider (tmuxProv), never the fleet provider: a
// firecracker Attach rejects "@N" ids (vmIDRe forbids '@'), so routing
// tmux handles through prov would resurrect the very bad-instance-id
// failure this dispatch exists to prevent. A tmux global provider keeps
// driving everything tmux-side — it has no VM attach to offer.
func (m *Manager) driverFor(agentID string) PtyDriver {
	return ptyDriver{m: m, agentID: agentID}
}

// ptyDriver is the Manager's per-agent drive handle. Drive dispatches on the
// agent's substrate handle at call time (MAQ-288); Interrupt (MAQ-324) sends
// the ESC byte — the first-token stall watch's in-place cancel for the TUI
// runners. Both re-read the handle per call, so a respawned pane between
// calls follows the row like any other drive.
type ptyDriver struct {
	m       *Manager
	agentID string
}

// Drive implements PtyDriver.
func (d ptyDriver) Drive(ctx context.Context, text string) error {
	backend, instanceID, err := d.m.agentHandle(ctx, d.agentID)
	if err != nil {
		return err
	}
	if backend != "tmux" {
		return d.m.driveVM(ctx, d.agentID, instanceID, text)
	}
	return d.m.driveTmux(ctx, d.agentID, instanceID, text)
}

// Interrupt implements Interrupter: one ESC byte into the pane — pi and the
// claude/opencode TUI family cancel an in-flight model request on it. The
// byte rides the same Instance seam as Drive (tmux `send-keys -l` passes the
// control character through; the firecracker guest PTY writer emits it raw).
func (d ptyDriver) Interrupt(ctx context.Context) error {
	backend, instanceID, err := d.m.agentHandle(ctx, d.agentID)
	if err != nil {
		return err
	}
	if backend != "tmux" {
		inst, aerr := d.m.prov.Attach(d.m.session, instanceID)
		if aerr != nil {
			return fmt.Errorf("sidecar %s: attach vm %s: %w", d.agentID, instanceID, aerr)
		}
		return inst.SendKeys(escKey)
	}
	prov := d.m.tmuxProv
	if prov == nil { // zero-value Managers (direct struct tests) still drive
		prov = sandboxtmux.Provider{}
	}
	inst, aerr := prov.Attach(d.m.session, instanceID)
	if aerr != nil {
		return fmt.Errorf("sidecar %s: attach %s: %w", d.agentID, instanceID, aerr)
	}
	return inst.SendKeys(escKey)
}

// compile-time: the production driver carries the interrupt capability.
var _ Interrupter = ptyDriver{}

// agentHandle reads the agent's canonical instance_ref and resolves the
// backend discriminator from it. The spawn seams write "<backend>:<id>"; a
// legacy bare handle keeps the historical shape inference so pre-migration
// rows stay drivable. The fleet backend is not consulted: mixed fleets are a
// supported steady state (MAQ-288), and the ref is the per-agent truth
// (MAQ-521).
func (m *Manager) agentHandle(ctx context.Context, agentID string) (backend, instanceID string, err error) {
	var ref string
	if err := m.pool.QueryRow(ctx,
		`SELECT COALESCE(instance_ref,'') FROM agents WHERE id=$1`, agentID,
	).Scan(&ref); err != nil {
		return "", "", fmt.Errorf("sidecar %s: lookup instance ref: %w", agentID, err)
	}
	if ref == "" {
		return "", "", fmt.Errorf("sidecar %s: no instance ref set", agentID)
	}
	backend, instanceID, ok := sandbox.SplitInstanceRef(ref)
	if !ok {
		if sandbox.IsTmuxHandle(ref) {
			return "tmux", ref, nil
		}
		return "firecracker", ref, nil
	}
	if instanceID == "" {
		return "", "", fmt.Errorf("sidecar %s: malformed instance ref %q", agentID, ref)
	}
	return backend, instanceID, nil
}

// driveVM forwards inbox text into a Firecracker VM agent's PTY via the
// sandbox provider. Attach never probes liveness (ADR-0010): a gone
// instance surfaces on SendKeysWithDelay and the inbox row fails with
// retry, mirroring the tmux driver's vanished-window contract.
func (m *Manager) driveVM(ctx context.Context, agentID, vmID, text string) error {
	// MAQ-290: an idle session may be hibernated (snapshot on disk, no FC
	// process). Resume is triggered by the first inbox row, before Attach,
	// so the normal drive path completes a full round transparently. A live
	// VM or an id with no snapshot is a no-op.
	if h, ok := m.prov.(sandbox.Hibernator); ok {
		if err := h.Resume(vmID); err != nil {
			return fmt.Errorf("sidecar %s: resume vm %s: %w", agentID, vmID, err)
		}
	}
	inst, attErr := m.prov.Attach(m.session, vmID)
	if attErr != nil {
		return fmt.Errorf("sidecar %s: attach vm %s: %w", agentID, vmID, attErr)
	}
	if err := inst.SendKeysWithDelay(text, 500); err != nil {
		return err
	}
	// MAQ-338: the Enter that rides the drive is easy to lose on a TUI that
	// is still painting its boot banner. Confirm the runner took the prompt.
	return m.ensureSubmitted(inst, text)
}

func (m *Manager) spawnLocked(agentID string) {
	ctx, cancel := context.WithCancel(m.parentCtx)
	ms := &managedSidecar{cancel: cancel, done: make(chan struct{})}

	cfg := DefaultConfig(agentID)
	cfg.OnClaim = m.onClaim

	driver := m.driverFor(agentID)
	s := New(m.pool, cfg, driver, noopTailer{})

	go func() {
		defer close(ms.done)
		defer func() {
			m.mu.Lock()
			// Only remove our own entry: a retire+respawn can install a new
			// managedSidecar for the same agent before this goroutine exits.
			if m.running[agentID] == ms {
				delete(m.running, agentID)
			}
			m.mu.Unlock()
		}()
		if err := s.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("sidecar %s: exited unexpectedly: %v", agentID, err)
		}
	}()

	m.running[agentID] = ms
	log.Printf("sidecar manager: spawned sidecar for agent %s", agentID)
}

// driveTmux forwards text into a tmux-native pane via SendKeysWithDelay.
// If the window has vanished the agent is marked stopped in the DB.
func (m *Manager) driveTmux(ctx context.Context, agentID, tmuxWindow, text string) error {
	tmuxProv := m.tmuxProv
	if tmuxProv == nil { // zero-value Managers (direct struct tests) still drive
		tmuxProv = sandboxtmux.Provider{}
	}
	inst, attErr := tmuxProv.Attach(m.session, tmuxWindow)
	if attErr != nil {
		return fmt.Errorf("sidecar %s: attach %s: %w", agentID, tmuxWindow, attErr)
	}
	driveErr := inst.SendKeysWithDelay(text, 500)
	if driveErr == nil {
		// MAQ-338: one lost Enter parks the prompt in the input box and the
		// model is never called (looks exactly like a first-token stall).
		if serr := m.ensureSubmitted(inst, text); serr != nil {
			log.Printf("sidecar %s: %v", agentID, serr)
			return serr
		}
	}
	if driveErr != nil && isTmuxWindowMissing(driveErr) {
		// Guarded on status <> 'dead': a watchdog-retired row (MAQ-31
		// freeze arms kill the pane while the sidecar may still be
		// mid-drive) must never resurrect to 'stopped' — that would
		// re-block the re-dispatch (candidate SQL excludes only 'dead').
		if _, err := m.pool.Exec(ctx,
			`UPDATE agents SET status='stopped', stop_requested=TRUE,
			 last_seen=NOW() WHERE id=$1 AND status <> 'dead'`, agentID); err != nil {
			log.Printf("sidecar %s: mark-stopped: %v", agentID, err)
		} else {
			log.Printf("sidecar %s: window %s vanished — marked stopped",
				agentID, tmuxWindow)
			if m.CaptureTranscript != nil {
				if err := m.CaptureTranscript(ctx, agentID, "stop"); err != nil {
					log.Printf("sidecar %s: transcript capture at stop: %v", agentID, err)
				}
			}
		}
	}
	return driveErr
}
