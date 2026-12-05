// Package sandbox is the execution-substrate seam for maquinista agents
// (plan: plans/draft/sandbox-deployment.md rev 2, Phase 1).
//
// It defines where an agent's interactive session lives. Today that is a
// tmux window on the shared host; the plan moves agent execution into
// Firecracker microVMs on barceloneta (P2+) while keeping tmux as the
// default backend and fallback through P7.
//
// The seam is deliberately thin: Provider for lifecycle (ensure host
// session, spawn, attach), Instance for the per-agent handle (keys in,
// pane capture out, kill). No backend logic lives here. The transcript
// tailing seam already exists as sidecar.TranscriptTailer; Stats and
// admission errors are declared for later phases so callers can reference
// them without a second migration.
package sandbox

import "errors"

// ErrNoCapacity is returned by Provider.Spawn when the host cannot admit a
// new instance (P6 admission control: measured free RAM / MAX_VMS). The
// caller keeps the work queued instead of launching.
var ErrNoCapacity = errors.New("sandbox: no capacity for new instance")

// ErrBackendUnknown is returned by the backend resolver (sandbox/tmux.For)
// for a backend name that has no implementation registered.
var ErrBackendUnknown = errors.New("sandbox: unknown backend")

// Provider abstracts the execution substrate for agent sessions.
//
// Implementations must be safe for concurrent use. Spawn and Attach return
// live handles; Attach does not probe liveness — callers treat subsequent
// Instance errors as "instance gone" (same contract as today's tmux paths).
type Provider interface {
	// Backend names the implementation ("tmux", "firecracker").
	Backend() string

	// EnsureSession prepares the host-side container of instances (the tmux
	// session today; a no-op or VM-host preflight for other backends).
	EnsureSession(session string) error

	// Spawn creates a new instance named id running cmd in dir with env,
	// returning the live handle.
	Spawn(session, id, dir, cmd string, env map[string]string) (Instance, error)

	// Attach re-opens a handle to an existing instance identified by
	// (session, id) — e.g. an agent restored from the agents table after a
	// daemon restart. Attach never fails on a missing instance for backends
	// where liveness is only observable at I/O time (tmux today).
	Attach(session, id string) (Instance, error)
}

// Instance is the per-agent handle to a running session.
type Instance interface {
	// ID is the backend's instance identifier (tmux window ID today).
	ID() string

	// SendKeys sends literal text into the instance (no implicit Enter).
	SendKeys(text string) error

	// SendKeysWithDelay sends text, waits delayMs, then sends Enter.
	SendKeysWithDelay(text string, delayMs int) error

	// CapturePane reads the visible pane content.
	CapturePane(withAnsi bool) (string, error)

	// Kill terminates the instance.
	Kill() error

	// Alive reports whether the underlying instance is reachable right
	// now: tmux checks the window still exists; firecracker checks the
	// registry/VM socket. Dead handles (the seam's "gone" answer) are
	// always false. Reconcile-style callers use this instead of probing
	// I/O so a live VM-backed agent is never respawned.
	Alive() bool
}

// Stats is per-instance resource accounting (P6: dashboard cost feed,
// admission control). Populated only by backends that can measure it;
// the tmux backend reports zero values.
type Stats struct {
	MemBytes uint64
	CPUMs    uint64
}
