// Package tmux is the tmux-backed sandbox.Provider implementation.
//
// It wraps the existing internal/tmux behaviour behind the sandbox seam
// with zero behaviour change: same session handling, same window naming,
// same send-keys semantics, same error shapes. This is the default backend
// (MAQUINISTA_SANDBOX_BACKEND=tmux) and stays the fallback for every
// Firecracker phase up to P7 (plan: sandbox-deployment rev 2).
package tmux

import (
	"fmt"

	basetmux "github.com/maquinista-labs/maquinista/internal/tmux"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

// Provider runs agent sessions as tmux windows in a shared tmux session on
// the local host. The zero value is ready to use.
type Provider struct{}

// compile-time interface conformance.
var _ sandbox.Provider = Provider{}

// Backend implements sandbox.Provider.
func (Provider) Backend() string { return "tmux" }

// For resolves the sandbox.Provider for a configured backend name.
// "" and "tmux" return the tmux provider; any other name is an error
// wrapping sandbox.ErrBackendUnknown. The empty string means "not
// configured" and keeps tmux as the silent default.
func For(backend string) (sandbox.Provider, error) {
	switch backend {
	case "", "tmux":
		return Provider{}, nil
	default:
		return nil, fmt.Errorf("%w: %q (implemented backends: tmux)", sandbox.ErrBackendUnknown, backend)
	}
}

// EnsureSession implements sandbox.Provider: creates the tmux session if
// missing (identical to the historical tmux.EnsureSession call sites).
func (Provider) EnsureSession(session string) error {
	return basetmux.EnsureSession(session)
}

// Spawn implements sandbox.Provider: opens a new tmux window named id
// running cmd in dir with env (identical to tmux.NewWindow).
func (p Provider) Spawn(session, id, dir, cmd string, env map[string]string) (sandbox.Instance, error) {
	windowID, err := basetmux.NewWindow(session, id, dir, cmd, env)
	if err != nil {
		return nil, fmt.Errorf("sandbox/tmux: spawn %s: %w", id, err)
	}
	return Instance{session: session, id: windowID}, nil
}

// Attach implements sandbox.Provider: re-opens a handle to an existing
// tmux window by ID. Attach performs no liveness probe — liveness is only
// observable when keys are sent (the historical sidecar/reconcile contract).
func (p Provider) Attach(session, id string) (sandbox.Instance, error) {
	return Instance{session: session, id: id}, nil
}

// Instance is a handle to one tmux window.
type Instance struct {
	session string
	id      string
}

// compile-time interface conformance.
var (
	_ sandbox.Instance  = Instance{}
	_ sandbox.Submitter = Instance{}
)

// ID implements sandbox.Instance: the tmux window ID.
func (i Instance) ID() string { return i.id }

// SendKeys implements sandbox.Instance.
func (i Instance) SendKeys(text string) error {
	return basetmux.SendKeys(i.session, i.id, text)
}

// SendKeysWithDelay implements sandbox.Instance.
func (i Instance) SendKeysWithDelay(text string, delayMs int) error {
	return basetmux.SendKeysWithDelay(i.session, i.id, text, delayMs)
}

// Submit implements sandbox.Submitter: the tmux-native Enter key name, never
// a literal CR inside a send-keys -l text write. Used by the sidecar's
// parked-prompt retry (MAQ-342).
func (i Instance) Submit() error {
	return basetmux.SendEnter(i.session, i.id)
}

// CapturePane implements sandbox.Instance.
func (i Instance) CapturePane(withAnsi bool) (string, error) {
	return basetmux.CapturePane(i.session, i.id, withAnsi)
}

// Kill implements sandbox.Instance: kills the tmux window.
func (i Instance) Kill() error {
	return basetmux.KillWindow(i.session, i.id)
}

// Alive implements sandbox.Instance: the window still exists in the
// session (liveness was previously only observable at I/O time; the
// reconcile now asks this instead of respawning missing panes blind).
func (i Instance) Alive() bool {
	if i.id == "" {
		return false
	}
	windows, err := basetmux.ListWindows(i.session)
	if err != nil {
		return false
	}
	for _, w := range windows {
		if w.ID == i.id {
			return true
		}
	}
	return false
}
