// firecracker is the sandbox.Provider backend that runs each agent session
// inside a Firecracker microVM on the shared host (plan §4: one FC process
// per agent). The host talks to the guest agent over virtio-vsock through
// FC's UDS muxer — never AF_VSOCK directly (vsockdial package doc).
//
// Channels (protocol package): 5001 exec (P3, frozen — used here only as the
// boot-readiness probe), 5002 PTY (the agent runner session), 5003
// transcript follow (byte-identical mirror of the runner's JSONL).
//
// The provider owns: VM lifecycle (launch, readiness, stop, no-orphans), the
// persistent PTY attach client (the host IS the pane holder: it keeps a
// bounded scrollback ring so CapturePane works like tmux capture-pane), and
// the transcript mirror plumbing. VM registry/reconcile-in-DB is P5+.
package firecracker

import (
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol"
	"github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/vsockdial"
	"github.com/maquinista-labs/maquinista/internal/sandbox/runner"
)

// Config sets where VM assets and per-VM state live.
type Config struct {
	// AssetsDir holds the FC binary (firecracker-v*-x86_64), the kernel
	// (vmlinux-*) and the rootfs image (rootfs.img) — the P2/P3 layout
	// proven by scripts/sandbox-handboot.sh.
	AssetsDir string
	// RunDir is the parent of per-VM run dirs (config.json, sockets,
	// serial.log). Plan gate 8: never /tmp.
	RunDir string
	VCPUs  int
	MemMib int
	// BootTimeout bounds the wait for guest-agent readiness after launch.
	BootTimeout time.Duration

	// MinFreeDiskBytes is the free-space floor on RunDir's filesystem before
	// Spawn boots a VM (MAQ-291). Zero disables the check — injected/test
	// launchers that never materialize a disk use that. DefaultConfig seeds
	// it from MAQUINISTA_SANDBOX_MIN_FREE_DISK (default 2 GiB).
	MinFreeDiskBytes int64
	// MinAvailableRAMBytes is the host MemAvailable floor before Spawn boots
	// a VM. Zero disables it. DefaultConfig seeds it from
	// MAQUINISTA_SANDBOX_MIN_AVAILABLE_RAM (default 1 GiB).
	MinAvailableRAMBytes int64
}

// DefaultConfig mirrors the hand-proof script values.
func DefaultConfig(assetsDir, runDir string) Config {
	diskFloor, ramFloor := capacityLimitsFromEnv()
	return Config{
		AssetsDir:            assetsDir,
		RunDir:               runDir,
		VCPUs:                2,
		MemMib:               512,
		BootTimeout:          60 * time.Second,
		MinFreeDiskBytes:     diskFloor,
		MinAvailableRAMBytes: ramFloor,
	}
}

// vmIDRe guards per-VM dir names (no traversal, no shell metacharacters).
var vmIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// adoptionTimeout bounds the liveness probe when Attach adopts a VM launched
// by another process (daemon restart walks every agent, one after another).
const adoptionTimeout = 2 * time.Second

// Provider implements sandbox.Provider for the firecracker backend.
// Safe for concurrent use.
type Provider struct {
	cfg      Config
	launcher Launcher

	// Egress, when set, decides per agent whether the host serves the P4-6
	// egress proxy for that VM. Injected (not imported): this package stays
	// free of the database and of the allowlist policy, and a nil Egress
	// means egress is off — the guest still boots, just with no outbound
	// path and no proxy env in its children.
	Egress EgressFactory

	// Completion, when set, serves the MAQ-303 guest→host completion
	// channel (protocol.PortDone 5005) for every VM: one envelope line in
	// (the guest's done verb), one ack line back, guarded transitions
	// host-side (internal/completion). Injected like Egress — this package
	// stays free of the database — and nil means the channel is off: guest
	// dials fail fast (ECONNREFUSED), which is the honest state for a
	// daemon wiring that opted out.
	Completion CompletionSink

	mu      sync.Mutex
	vms     map[string]*Instance // live instances by agent id
	nextCID uint32               // guest CIDs are allocated monotonically

	// hibernateMu serializes snapshot/restore lifecycle operations by id.
	// The idle sweeper and an on-demand sidecar resume can race: the resume
	// must wait out an in-flight snapshot and then load it, not fight it.
	hibernateMu sync.Mutex

	// MAQ-335 test seams for the Destroyer capability: procScan is the
	// /proc binding scan (the same authority the orphan sweep uses —
	// which run dirs have a live FC process), stopBound the enforcement
	// stop for processes still bound after the graceful paths. Tests swap
	// both so Destroy/LiveLegs run without a real /proc.
	procScan  func() (map[string]bool, error)
	stopBound func(dir string) int

	// MAQ-291 capacity-gate seams: the Spawn preflight measures free disk on
	// the run-dir filesystem and host MemAvailable. Tests swap both so the
	// gate can be exercised without filling a disk or starving the host.
	diskFreeBytes     func(path string) (int64, error)
	availableRAMBytes func() (int64, error)
}

// Compile-time proof this backend satisfies the seam the orchestrator codes
// against: swapping tmux → firecracker must not need a call-site change.
var (
	_ sandbox.Provider      = (*Provider)(nil)
	_ sandbox.SizedProvider = (*Provider)(nil)
	_ sandbox.Instance      = (*Instance)(nil)
	_ sandbox.Submitter     = (*Instance)(nil)
	_ sandbox.Destroyer     = (*Provider)(nil)
	_ sandbox.Hibernator    = (*Provider)(nil)
)

// NewProvider builds a provider. launcher is injectable for tests; nil uses
// the real Firecracker launcher (assets under cfg.AssetsDir).
func NewProvider(cfg Config, launcher Launcher) *Provider {
	if launcher == nil {
		launcher = &firecrackerLauncher{assetsDir: cfg.AssetsDir, bootWait: cfg.BootTimeout}
	}
	return &Provider{
		cfg:       cfg,
		launcher:  launcher,
		vms:       make(map[string]*Instance),
		nextCID:   3, // 0 invalid, 1 hypervisor, 2 host — guests start at 3
		procScan:  liveProcRunDirs,
		stopBound: stopBoundProcesses,

		diskFreeBytes:     diskFreeBytes,
		availableRAMBytes: availableRAMBytes,
	}
}

// Backend names the implementation.
func (p *Provider) Backend() string { return "firecracker" }

// EnsureSession is the host-side preflight: assets present, /dev/kvm usable,
// run dir creatable. The session name itself is meaningless here (VMs are
// per-agent, not per-session) but the seam keeps it for tmux symmetry.
func (p *Provider) EnsureSession(session string) error {
	real, ok := p.launcher.(*firecrackerLauncher)
	if !ok {
		return nil // test/injected launcher: skip machine preflight
	}
	return real.preflight(p.cfg)
}

// vmSize merges the per-spawn override with the provider default. The launcher
// still owns the final fallback (2 vCPU / 512 MiB) when both are zero, so a
// provider built with an empty Config keeps its historical behavior.
func (p *Provider) vmSize(override sandbox.VMSize) sandbox.VMSize {
	size := sandbox.VMSize{VCPUs: p.cfg.VCPUs, MemMib: p.cfg.MemMib}
	if override.VCPUs > 0 {
		size.VCPUs = override.VCPUs
	}
	if override.MemMib > 0 {
		size.MemMib = override.MemMib
	}
	return size
}

// Spawn boots (or reuses) the agent's VM and PTY-spawns the command inside.
// cmd is one shell line run as /bin/sh -c <cmd>; env replaces the guest
// child environment entirely (guests hold no credentials — protocol doc).
//
// cmd == "" selects the runner profile from env["RUNNER_TYPE"]
// (internal/sandbox/runner): the profile's shell line becomes the command
// and, when the profile carries a TranscriptGlob, Spawn also opens the
// follow channel and mirrors the guest transcript under
// <RunDir>/<id>/transcript/ — the durable record the monitor parses. A
// mirror that cannot start fails the spawn: without it the session produces
// no agent_outbox rows, which is exactly the failure the P4 gate exists to
// catch.
func (p *Provider) Spawn(session, id, dir, cmd string, env map[string]string) (sandbox.Instance, error) {
	return p.spawn(session, id, dir, cmd, env, sandbox.VMSize{})
}

// SpawnSized is the optional per-agent VM-sizing path (MAQ-292). A non-zero
// VMSize field overrides the provider default for this boot only; zero keeps
// the deployment default. The size is resolved before the launcher's disk
// copy so an invalid/negative spec never reaches Firecracker.
func (p *Provider) SpawnSized(session, id, dir, cmd string, env map[string]string, size sandbox.VMSize) (sandbox.Instance, error) {
	if size.VCPUs < 0 || size.MemMib < 0 {
		return nil, fmt.Errorf("firecracker: invalid VM size for %s (vcpus=%d mem_mib=%d)", id, size.VCPUs, size.MemMib)
	}
	return p.spawn(session, id, dir, cmd, env, size)
}

func (p *Provider) spawn(session, id, dir, cmd string, env map[string]string, size sandbox.VMSize) (sandbox.Instance, error) {
	if !vmIDRe.MatchString(id) {
		return nil, fmt.Errorf("firecracker: bad instance id %q", id)
	}
	// MAQ-291: refuse a boot the host cannot carry BEFORE any resource is
	// touched (no rootfs copy, no stage consumed). CapacityError unwraps to
	// sandbox.ErrNoCapacity, which the scheduler treats as a retryable spawn
	// failure (backoff), not a silent ENOSPC/OOM later in the round.
	if err := p.checkCapacity(); err != nil {
		return nil, err
	}

	// Profile resolution happens BEFORE the VM boots: a bad runner name must
	// not cost a boot cycle.
	var transcriptGlob string
	if cmd == "" {
		prof, err := runner.Lookup(env["RUNNER_TYPE"])
		if err != nil {
			return nil, fmt.Errorf("firecracker: spawn %s: %w", id, err)
		}
		cmd = prof.Command()
		transcriptGlob = prof.TranscriptGlob
		// Profile env defaults ride the spawn (P4-7): pi's placeholder
		// ZAI_API_KEY and friends. Caller-provided keys win, so a test or
		// the daemon can override any profile default.
		if len(prof.Env) > 0 {
			merged := make(map[string]string, len(env)+len(prof.Env))
			for k, v := range env {
				merged[k] = v
			}
			for k, v := range prof.Env {
				if _, ok := merged[k]; !ok {
					merged[k] = v
				}
			}
			env = merged
		}
	}

	// P4-8 drive (05/12): guestagent/pty.go replaces the whole child
	// environment with req.Env ("COMPLETE environment" contract), but the
	// daemon's env carried no PATH/HOME/TERM — pi booted and reached its
	// model fine (config lookup falls back to getpwuid), yet every tool
	// spawn failed with `spawn sh ENOENT` (node resolves bare "sh" via
	// PATH). Baseline defaults here, caller-wins, mirroring egressEnv's
	// merge style.
	env = withGuestDefaults(env)

	p.mu.Lock()
	if inst := p.vms[id]; inst != nil && inst.alive() {
		p.mu.Unlock()
		return nil, fmt.Errorf("firecracker: instance %s already running", id)
	}
	cid := p.nextCID
	p.nextCID++
	p.mu.Unlock()

	runDir := fmt.Sprintf("%s/%s", p.cfg.RunDir, id)
	// MAQ-290: a hibernated session's disk.img is the snapshot's rootfs. A
	// fresh Spawn would materialize a new disk over it and silently destroy
	// the resumable state, so refuse loudly — Resume (on demand) or Discard
	// (terminal row) are the only valid ways out of hibernation.
	if hasCompleteSnapshot(runDir) {
		return nil, fmt.Errorf("firecracker: spawn %s: session is hibernated (snapshot present) — resume or discard it first", id)
	}
	// Pre-boot stage-in (MAQ-301): files StageIn'd for this id ride the fresh
	// disk copy exactly once. The host copy is consumed by the launch —
	// removed on every exit path, since the disk it was written into dies
	// with the VM process (fcProcess.Stop) and a leftover host copy would
	// only leak space. An abandoned stage (Spawn never reached) is collected
	// by the orphan sweep.
	stageDir := filepath.Join(runDir, stageDirName)
	specStage := ""
	if entries, serr := os.ReadDir(stageDir); serr == nil && len(entries) > 0 {
		specStage = stageDir
		defer os.RemoveAll(stageDir)
	}
	vmSize := p.vmSize(size)
	proc, err := p.launcher.Launch(VMSpec{
		ID: id, RunDir: runDir, GuestCID: cid,
		VCPUs: vmSize.VCPUs, MemMib: vmSize.MemMib,
		StageDir: specStage,
	})
	if err != nil {
		return nil, fmt.Errorf("firecracker: launch %s: %w", id, err)
	}

	// Persist the runner profile for daemon-restart adoption: Attach must
	// re-open the transcript follow with the profile's glob, and the spawn
	// env that carried RUNNER_TYPE is gone by then (VM registry is P5+).
	if werr := os.WriteFile(filepath.Join(runDir, "profile.txt"), []byte(env["RUNNER_TYPE"]+"\n"), 0o644); werr != nil {
		log.Printf("firecracker: persist profile for %s: %v", id, werr)
	}

	// Readiness = the P3 exec channel answering `true` (guest agent up).
	uds := proc.VsockUDS()
	if err := execProbe(uds, p.cfg.BootTimeout); err != nil {
		proc.Stop() // never leave a half-booted VM behind (no-orphan rule)
		return nil, fmt.Errorf("firecracker: guest %s not ready: %w", id, err)
	}

	// P4-6: start the host egress proxy BEFORE the guest can run anything, so
	// the first command a runner issues already has a working HTTP_PROXY. A
	// failure here is logged, not fatal: the VM stays usable, just with no
	// outbound path (and no proxy env, so children fail loudly rather than
	// hammering a dead proxy).
	var egressSrv *egressServer
	if p.Egress != nil {
		if px := p.Egress(id); px != nil {
			srv, eerr := serveEgress(uds, px)
			if eerr != nil {
				log.Printf("firecracker: egress disabled for %s: %v", id, eerr)
			} else {
				egressSrv = srv
				env = egressEnv(env)
			}
		}
	}

	inst, err := ptyAttach(uds, protocol.PTYRequest{
		Cmd:  []string{"/bin/sh", "-c", cmd},
		Cwd:  dir,
		Env:  redactDaemonSecrets(env),
		Rows: 24, Cols: 80,
	})
	if err != nil {
		if egressSrv != nil {
			egressSrv.Close()
		}
		proc.Stop()
		return nil, fmt.Errorf("firecracker: pty spawn %s: %w", id, err)
	}
	inst.init(id, runDir, proc)
	if egressSrv != nil {
		// Owned by the instance: Kill closes it and drops the socket file.
		inst.addCloser(egressSrv)
	}
	// MAQ-303: serve the completion listener BEFORE the runner's first
	// turn — an implementor that finishes before we finished wiring would
	// dial into ECONNREFUSED. A failure is logged, not fatal (same
	// contract as egress): the VM stays usable, its guest verb fails
	// loudly instead of silently mis-completing.
	if p.Completion != nil {
		if srv, cerr := serveCompletion(uds, id, p.Completion); cerr != nil {
			log.Printf("firecracker: completion channel disabled for %s: %v", id, cerr)
		} else {
			inst.addCloser(srv)
		}
	}
	if transcriptGlob != "" {
		if err := p.startTranscriptMirror(inst, transcriptGlob); err != nil {
			proc.Stop()
			return nil, fmt.Errorf("firecracker: transcript mirror %s: %w", id, err)
		}
	}
	p.track(inst)
	return inst, nil
}

// LiveLegs enumerates this provider's booted legs: the per-VM run dirs a
// live firecracker process is bound to. The reconcile sweep's substrate
// half (MAQ-335): boot state lives in processes, not in the registry —
// the registry forgets every VM a previous daemon process spawned, and
// those are exactly the legs a retire could leak.
func (p *Provider) LiveLegs() ([]string, error) {
	bound, err := p.procScan()
	if err != nil {
		return nil, fmt.Errorf("firecracker: live legs: %w", err)
	}
	entries, err := os.ReadDir(p.cfg.RunDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // no VM ever booted — nothing to enumerate
		}
		return nil, fmt.Errorf("firecracker: live legs: run dir %s: %w", p.cfg.RunDir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !vmIDRe.MatchString(e.Name()) {
			continue // not ours to touch (same contract as SweepOrphans)
		}
		if bound[filepath.Join(p.cfg.RunDir, e.Name())] {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// Destroy hard-stops the leg named id and reclaims its runtime artifacts —
// the Destroyer capability the retire path and the reconcile sweep call
// (MAQ-335: retirement is not teardown, so teardown must be callable by
// id). Three enforcement layers, strongest last:
//
//  1. a provider-owned instance (this process Spawn'd it) dies through its
//     Kill: fcProcess.Stop reaps the FC process group and drops the disk;
//  2. anything still bound to the runDir after that — an adopted VM whose
//     Kill could only ask the guest to power off, one a previous daemon
//     process booted — is SIGTERM'd/SIGKILL'd by the /proc binding scan;
//  3. the space-heavy runtime artifacts (disk.img, serial.log, sockets,
//     stage dir) are collected like the orphan sweep does — the durable
//     record (transcript mirror, config, profile) stays for post-mortem,
//     and a hibernated leg's snapshot stays restorable.
//
// Destroying an id that is not booted is a no-op: the retire path and the
// sweep race each other by design, and both may fire for the same leg.
func (p *Provider) Destroy(id string) error {
	if !vmIDRe.MatchString(id) {
		return fmt.Errorf("firecracker: bad instance id %q", id)
	}
	runDir := filepath.Join(p.cfg.RunDir, id)
	p.mu.Lock()
	inst := p.vms[id]
	delete(p.vms, id) // a destroyed leg never respawns under this id
	p.mu.Unlock()
	if inst != nil {
		_ = inst.Kill()
	}
	if p.stopBound(runDir) > 0 {
		log.Printf("firecracker: destroy %s: FC process still bound after the graceful stop — enforcement kill", id)
	}
	if hasSnapshotArtifacts(runDir) {
		log.Printf("firecracker: destroy %s: snapshot artifacts present — disk kept (restorable hibernation, MAQ-290)", id)
		return nil
	}
	collected := collectArtifacts(runDir)
	log.Printf("firecracker: destroy %s: leg torn down — %d artifact(s) removed, %d bytes reclaimed", id, len(collected.Files), collected.Bytes)
	return nil
}

// daemonSecrets are environment keys that must never reach a guest
// (ADR-0014 D6: credentials never leave the host). The caller's env map
// crosses the vsock as the guest child's COMPLETE environment, so the
// boundary is enforced here — mechanically, at the one choke point every
// VM spawn passes through. This is the OWNER of that boundary: callers
// upstream also shape their maps per target substrate (ResolveRunnerCmd
// withholds DATABASE_URL for a firecracker target since MAQ-289; that
// deployment-level variant of the gate is what broke every host-pane
// spawn in the 07/12 incident, MAQ-277), but enforcement must not depend
// on a caller remembering to build the map right — any future spawn path
// (the P5/P6 chain) that hands this provider a host-shaped map still
// cannot leak through the vsock.
var daemonSecrets = []string{"DATABASE_URL"}

// redactDaemonSecrets returns a copy of env without daemon-only secrets.
// It never mutates the caller's map (profile persistence re-reads
// RUNNER_TYPE from it).
func redactDaemonSecrets(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	for _, k := range daemonSecrets {
		delete(out, k)
	}
	return out
}

// withGuestDefaults fills the baseline guest environment caller-wins: only
// keys the caller (or profile merge) did not set. The guest PTY handler
// treats req.Env as the COMPLETE child environment, so a missing PATH makes
// every bare-binary spawn inside the VM fail with ENOENT.
func withGuestDefaults(env map[string]string) map[string]string {
	defaults := [][2]string{
		{"PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		{"HOME", "/root"},
		{"TERM", "xterm-256color"},
	}
	missing := false
	for _, kv := range defaults {
		if _, ok := env[kv[0]]; !ok {
			missing = true
			break
		}
	}
	if !missing {
		return env
	}
	out := make(map[string]string, len(env)+len(defaults))
	for k, v := range env {
		out[k] = v
	}
	for _, kv := range defaults {
		if _, ok := out[kv[0]]; !ok {
			out[kv[0]] = kv[1]
		}
	}
	return out
}

// startTranscriptMirror opens the follow channel for the profile glob and
// mirrors every guest transcript file under <runDir>/transcript/. The
// follow conn is owned by the instance (closed on Kill); the mirror file is
// closed by the follow goroutine when the stream ends.
func (p *Provider) startTranscriptMirror(inst *Instance, glob string) error {
	mirror, err := newTranscriptMirror(inst.runDir + "/transcript")
	if err != nil {
		return err
	}
	return inst.TailTranscript(glob, mirror)
}

// Attach re-opens a handle to a running instance.
//
// Two cases: (a) the provider itself spawned it → same *Instance back;
// (b) a previous orchestrator process launched the VM (adoption) → find the
// muxer socket under RunDir/<id>, prove the guest is alive via the exec
// probe, and attach the PTY. Adoption does NOT own the FC process — Kill
// stops the session but logs that the VM itself is unmanaged (full DB-state
// reconcile is P5+). A missing VM matches the seam contract: Attach does not
// fail for backends where liveness shows only at I/O time, so this returns a
// handle that reports dead on first use rather than an error.
func (p *Provider) Attach(session, id string) (sandbox.Instance, error) {
	// Serialize with hibernation: without this, the reconcile probe could
	// re-adopt a VM in the tiny window between snapshot-create and process
	// stop, resurrecting the handle the Suspend path is about to kill.
	p.hibernateMu.Lock()
	defer p.hibernateMu.Unlock()
	return p.attach(id, nil)
}

// attach re-opens the PTY side of a running VM. restoredProc is non-nil for
// the Resume path (a freshly restored FC process this provider then owns);
// nil means adoption of a VM launched by an earlier daemon process.
func (p *Provider) attach(id string, restoredProc VMProcess) (sandbox.Instance, error) {
	if !vmIDRe.MatchString(id) {
		return nil, fmt.Errorf("firecracker: bad instance id %q", id)
	}
	p.mu.Lock()
	inst := p.vms[id]
	p.mu.Unlock()
	if inst != nil && inst.alive() {
		return inst, nil
	}

	runDir := fmt.Sprintf("%s/%s", p.cfg.RunDir, id)
	uds := runDir + "/vmux.sock"
	// No socket = no VM: answer instantly instead of burning the probe
	// timeout (daemon-restart reconcile calls Attach per agent). This is the
	// key reason Resume is NOT auto-triggered from Attach: reconcile probes
	// every hibernated agent periodically, and auto-resuming there would
	// undo the RAM saving on every tick.
	if _, err := os.Stat(uds); err != nil {
		return deadInstance(id), nil
	}
	if err := execProbe(uds, adoptionTimeout); err != nil {
		// VM not reachable: return a dead handle (seam contract) so callers
		// treat first I/O as "instance gone", same as tmux.
		return deadInstance(id), nil
	}
	conn, err := ptyAttach(uds, protocol.PTYRequest{Attach: true, Rows: 24, Cols: 80})
	if err != nil {
		return deadInstance(id), nil
	}
	if restoredProc == nil {
		conn.closeVM = true // Kill on an adopted instance must stop the VM too
	}
	inst = conn
	inst.init(id, runDir, restoredProc)
	// Failure cleanup must not destroy a restored VM's disk. Resume attaches a
	// just-restored process whose disk.img is the hibernated guest's filesystem;
	// the snapshot files are still present until Resume succeeds, so stop the
	// process keep-disk and leave a retryable snapshot. Adoption keeps the
	// terminal Kill (no disk to preserve).
	failAttach := func() {
		if restoredProc != nil {
			_ = inst.shutdown(true)
			return
		}
		_ = inst.Kill()
	}
	// P4 adoption wiring: a daemon restart lost the two host-side runtime
	// services the spawn path created, leaving the adopted VM's agent
	// invisible (no transcript mirror) and mute (no egress):
	//   - the egress proxy. The guest's frozen env points at the stable
	//     <vmux.sock>_5004 UDS, so re-serving restores model egress for the
	//     already-running runner. Mirroring the spawn contract, a failure
	//     is logged, not fatal.
	//   - the transcript follow. Reopened "from now" (the guest clamps the
	//     offset to the file's live size) so the fresh mirror never replays
	//     history into the monitor. Like the spawn path, a mirror-less
	//     session is invisible, so a failure fails the attach — reconcile
	//     answers by respawning fresh.
	if p.Egress != nil {
		px := p.Egress(id)
		if px == nil {
			log.Printf("firecracker: egress factory returned no proxy for adopted %s (no rules?)", id)
		} else if srv, eerr := serveEgress(uds, px); eerr != nil {
			log.Printf("firecracker: egress re-serve for adopted %s: %v", id, eerr)
		} else {
			inst.addCloser(srv)
			log.Printf("firecracker: egress re-served for adopted %s", id)
		}
	}
	// MAQ-303 adoption wiring: like the egress proxy, the completion
	// listener died with the previous orchestrator process — re-serve it
	// (the guest env points at the stable <vmux.sock>_5005 UDS). A
	// completion-less adopted VM implementor could work but never signal
	// done; a re-serve failure is logged, not fatal (mirror egress).
	if p.Completion != nil {
		if srv, cerr := serveCompletion(uds, id, p.Completion); cerr != nil {
			log.Printf("firecracker: completion re-serve for adopted %s: %v", id, cerr)
		} else {
			inst.addCloser(srv)
			log.Printf("firecracker: completion channel re-served for adopted %s", id)
		}
	}
	if glob := attachProfileGlob(runDir); glob != "" {
		mirror, merr := newTranscriptMirror(inst.runDir + "/transcript")
		if merr != nil {
			failAttach()
			return nil, fmt.Errorf("firecracker: transcript mirror attach %s: %w", id, merr)
		}
		if err := inst.TailTranscriptFrom(glob, math.MaxInt64, mirror); err != nil {
			failAttach()
			return nil, fmt.Errorf("firecracker: transcript follow attach %s: %w", id, err)
		}
	}
	p.track(inst)
	return inst, nil
}

// attachProfileGlob resolves the transcript glob of an adopted VM's runner.
// Spawn persists the runner name in runDir/profile.txt; VMs spawned before
// that marker existed fall back to the P4-7 default sandbox runner (pi).
func attachProfileGlob(runDir string) string {
	name := "pi"
	if b, err := os.ReadFile(filepath.Join(runDir, "profile.txt")); err == nil {
		if n := strings.TrimSpace(string(b)); n != "" {
			name = n
		}
	}
	prof, err := runner.Lookup(name)
	if err != nil {
		log.Printf("firecracker: adopted profile %q: %v", name, err)
		return ""
	}
	return prof.TranscriptGlob
}

// track registers the instance and wires the crash watchdog.
func (p *Provider) track(inst *Instance) {
	if inst.proc != nil {
		go func() {
			select {
			case <-inst.proc.Done():
				inst.markDead(-1) // FC process died under us
			case <-inst.Exited():
			}
		}()
	}
	p.mu.Lock()
	p.vms[inst.id] = inst
	p.mu.Unlock()
}

// execProbe proves the guest agent is serving the P3 exec channel: run
// `true`, expect the frozen `__EXIT__:0` marker. Retries until timeout —
// during boot the muxer socket exists but the guest listener may lag.
func execProbe(uds string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = execOnce(uds)
		if lastErr == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("exec probe: %w", lastErr)
}

// execOnce is one exec-channel roundtrip, byte-faithful to the P3 contract:
// one command line, merged output, "__EXIT__:<code>\n" terminal marker.
func execOnce(uds string) error {
	conn, err := vsockdial.DialUDS(uds, protocol.PortExec)
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "true\n"); err != nil {
		return err
	}
	buf := make([]byte, 0, 256)
	tmp := make([]byte, 256)
	for {
		n, err := conn.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if i := lastExitMarker(buf); i >= 0 {
				if string(buf[i:]) != "__EXIT__:0\n" {
					// Include the guest's pre-marker output: the boot-time cause
					// (e.g. "start: fork/exec /bin/sh: no such file or directory")
					// must be visible in the spawn error, not just the marker.
					detail := strings.TrimSpace(string(buf[:i]))
					return fmt.Errorf("exec probe output %q ended with marker %q", detail, string(buf[i:]))
				}
				return nil
			}
		}
		if err != nil {
			return err
		}
	}
}

// lastExitMarker finds the start index of the __EXIT__: marker suffix, or -1.
func lastExitMarker(buf []byte) int {
	for i := len(buf) - 1; i >= 0; i-- {
		if buf[i] == '_' && len(buf)-i >= len("__EXIT__:0\n") {
			s := string(buf[i:])
			if len(s) >= len("__EXIT__:") && s[:len("__EXIT__:")] == "__EXIT__:" {
				// marker found; require the full final line to have arrived
				if s[len(s)-1] == '\n' {
					return i
				}
				return -1
			}
		}
	}
	return -1
}
