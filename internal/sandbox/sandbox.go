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

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNoCapacity is returned by Provider.Spawn when the host cannot admit a
// new instance (P6 admission control: measured free RAM / MAX_VMS). The
// caller keeps the work queued instead of launching.
var ErrNoCapacity = errors.New("sandbox: no capacity for new instance")

// CapacityError is the structured form of ErrNoCapacity: which host resource
// the spawn gate measured, what was available, and the configured floor. It
// unwraps to ErrNoCapacity so callers (taskscheduler) classify it with
// errors.Is even after the backend/agentspawn wrappers add context. The
// resource values are bytes.
type CapacityError struct {
	Resource       string // "disk" or "ram"
	AvailableBytes int64
	RequiredBytes  int64
}

// Error renders the refusal with both numbers — an operator must be able to
// tell "disk is genuinely full" from "someone configured a silly threshold".
func (e *CapacityError) Error() string {
	return fmt.Sprintf("%v: %s headroom %d bytes is below the %d-byte floor",
		ErrNoCapacity, e.Resource, e.AvailableBytes, e.RequiredBytes)
}

// Unwrap makes errors.Is(err, ErrNoCapacity) true for every CapacityError.
func (e *CapacityError) Unwrap() error { return ErrNoCapacity }

// ErrBackendUnknown is returned by the backend resolver (sandbox/tmux.For)
// for a backend name that has no implementation registered.
var ErrBackendUnknown = errors.New("sandbox: unknown backend")

// GuestWorkDir is the working directory every VM agent session opens in.
// The rootfs bakes it empty (scripts/mkrootfs.sh); the guest has no host
// mounts — no task worktree crosses the boundary (ADR-0021) — so a guest
// session always starts here, and agents rows minted into VMs carry this
// path in cwd (reconcile respawn feeds it back as the PTY cwd).
const GuestWorkDir = "/work"

// IsTmuxHandle reports whether an agents-row instance handle names a
// tmux-native pane. tmux window ids (#{window_id}) are always '@' followed
// by a decimal index (e.g. "@216"); firecracker instance ids are the agent
// id and are guarded by the provider's vmIDRe, which forbids '@'. The
// handle shape — not the fleet-global backend — is the per-agent ground
// truth for which substrate an agent lives on (MAQ-288): agentspawn mints
// tmux-native panes directly regardless of the configured backend, so a
// mixed fleet is a supported steady state and every drive/adopt path must
// dispatch on this. Malformed handles (bare "@", non-numeric index) fail
// the shape check and surface on the VM attach as a bad instance id.
func IsTmuxHandle(handle string) bool {
	rest, ok := strings.CutPrefix(handle, "@")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// InstanceRefSeparator separates the backend discriminator from the
// backend's instance id in agents.instance_ref.
const InstanceRefSeparator = ":"

// FormatInstanceRef renders the backend-agnostic agents.instance_ref value:
// "<backend>:<id>" (for example "tmux:@216" or "firecracker:reviewer-t1-r3").
// An empty id means "no live instance" and yields the empty string, never a
// dangling "backend:" prefix.
func FormatInstanceRef(backend, id string) string {
	backend = strings.TrimSpace(backend)
	id = strings.TrimSpace(id)
	if backend == "" || id == "" {
		return ""
	}
	return backend + InstanceRefSeparator + id
}

// SplitInstanceRef resolves an agents.instance_ref into its backend
// discriminator and instance id. The boolean is false for a legacy/bare
// handle that carries no discriminator; callers may then fall back to
// IsTmuxHandle to infer the old tmux shape. A malformed "backend:" with no
// id is also reported as unrecognized so callers fail loud instead of
// attaching to an empty id.
func SplitInstanceRef(ref string) (backend, id string, recognized bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", "", false
	}
	backend, id, found := strings.Cut(ref, InstanceRefSeparator)
	if !found || backend == "" || id == "" {
		return "", ref, false
	}
	return backend, id, true
}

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

// Submitter is the optional clean-submit capability (MAQ-342). A present
// Enter is not enough on a TUI: a CR sent inside (or too soon after) a
// bracketed-paste sequence, or a retry framed as an empty paste, can be
// swallowed while the text visibly sits in the input box. Submit sends the
// bare submit keystroke through the backend's native path — tmux's `Enter`
// key name, the guest PTY's raw CR — with no paste framing, so the sidecar's
// parked-prompt retry never re-enters the framing that lost the first Enter.
// Backends that do not implement it keep the historical
// SendKeysWithDelay("", 0) fallback.
type Submitter interface {
	Submit() error
}

// Destroyer is the optional hard-teardown capability (MAQ-335): stop a
// booted instance by id — including one this process did not spawn (a VM
// adopted after a daemon restart) — and reclaim its runtime resources (the
// per-instance disk copy, serial log, sockets). The seam exists because
// retirement paths outside a live handle (the freeze watchdog's guarded
// retire, the reconcile pass that walks the agents table) know only the
// instance id from the agents row; without it their kill degenerated to a
// tmux window kill, which for a VM-backed leg is a silent no-op and the
// microVM booted forever. The tmux backend does not implement it (killing
// a window IS teardown there); the firecracker backend does.
type Destroyer interface {
	// LiveLegs enumerates the instance ids the backend currently sees
	// booted — the enumeration the reconcile sweep walks.
	LiveLegs() ([]string, error)

	// Destroy hard-stops the instance named id and reclaims its runtime
	// artifacts. Destroying an id that is not booted is a no-op (the
	// sweep and the retire path race each other by design).
	Destroy(id string) error
}

// VMSize is an optional per-instance compute shape. The zero value means
// "use the backend's configured default"; a non-zero field overrides that
// dimension for this spawn only. It is intentionally separate from the base
// Provider interface so backends that cannot size (tmux) need not implement
// it and callers can fall back to Spawn unchanged.
type VMSize struct {
	VCPUs  int
	MemMib int
}

// SizedProvider is the optional per-spawn VM-sizing capability (MAQ-292).
// A provider that implements it honours the agent spec's vcpus/mem_mib on
// this boot; callers probe for it and otherwise use Provider.Spawn. The
// zero VMSize must behave exactly like Spawn.
type SizedProvider interface {
	SpawnSized(session, id, dir, cmd string, env map[string]string, size VMSize) (Instance, error)
}

// Stats is per-instance resource accounting (P6: dashboard cost feed,
// admission control). Populated only by backends that can measure it;
// the tmux backend reports zero values.
type Stats struct {
	MemBytes uint64
	CPUMs    uint64
}

// Stager is the optional pre-boot stage-in capability (ADR-0021 unblock 4,
// MAQ-301): files a guest-capable role needs inside the VM, injected into
// the instance's disk BEFORE boot so the guest's init finds them under
// /stage. The seam is type-asserted at the call site, like any optional
// capability — a backend that cannot stage must make every guest-capable
// spawn FAIL LOUD (no silent fallback to an empty work dir: a reviewer that
// sees nothing will fabricate a verdict).
//
// StageIn is called before Spawn for the same id. Staged content is bound
// to that instance's lifecycle: a spawn consumes it (the fresh disk copy
// carries it over the boundary exactly once — crash-consistency is "crashed
// VM = respawn = fresh stage"), an abandoned stage is garbage-collected
// with the instance dir. Files are keyed by their /stage basename.
type Stager interface {
	StageIn(id string, files map[string][]byte) error
}

// Hibernator is the optional snapshot/park capability (MAQ-290): write a
// VM's full memory+device state to its run dir, stop the Firecracker process
// (frees the guest RAM), and restore it later on demand. Unlike PauseVM
// (CPU paused, RAM still held), a hibernated session holds no live process —
// that is what lets a 15 GiB host keep many more dormant sessions than live
// ones. The tmux backend does not implement it; the firecracker backend does.
//
// All methods are idempotent by id: live/suspended/absent states are each
// valid inputs to Suspend/Resume/Discard, because the idle sweeper, the
// on-demand resume path and terminal reaping race each other by design.
type Hibernator interface {
	// Suspend snapshots id's VM and stops its process, keeping the per-VM
	// disk and snapshot artifacts restorable under the run dir.
	Suspend(id string) error

	// Resume loads id's snapshot, starts a Firecracker process and reopens
	// the host-side PTY/egress/completion/transcript services. A live VM or
	// a session with no snapshot is a no-op.
	Resume(id string) error

	// Hibernated lists ids with restorable snapshot artifacts under the
	// backend's run dir (no live process bound).
	Hibernated() ([]string, error)

	// Discard removes a hibernated session's snapshot artifacts and then
	// tears the leg down like Destroy, so terminal rows do not leave a
	// restorable disk+memory copy behind forever.
	Discard(id string) error
}
