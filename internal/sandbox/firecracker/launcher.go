// launcher.go — real Firecracker VM lifecycle. Shape mirrors the P3
// hand-proof (scripts/sandbox-handboot.sh): one FC process per VM, a
// config-file boot, vsock muxer socket at <runDir>/vmux.sock, serial log to
// <runDir>/serial.log, Stop() = SIGTERM → wait → SIGKILL, no orphans.
package firecracker

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// VMSpec is one VM the launcher must bring up.
type VMSpec struct {
	ID       string // agent/instance id (validated by the provider)
	RunDir   string // per-VM dir: config.json, sockets, serial.log
	GuestCID uint32 // virtio-vsock context id (unique among running VMs)
	VCPUs    int
	MemMib   int
	// StageDir, when set, is a host dir whose files are written into the
	// fresh disk copy under /stage before boot (pre-boot stage-in, MAQ-301
	// / ADR-0021 unblock 4). The guest's rc.sandbox expands /stage into
	// /work. Injection happens here — between materializeDisk and the FC
	// process start — because that is the only moment the image has no
	// reader; a boot failure discards the disk with the staged copy.
	StageDir string
}

// VMProcess is a running VM as the provider sees it. Done() closes when the
// FC process exits by itself (crash detection); Stop() tears it down and
// waits (no-orphan rule).
type VMProcess interface {
	VsockUDS() string
	Stop() error
	Done() <-chan struct{}
}

// Launcher abstracts VM boot (injected by tests; default is firecracker).
type Launcher interface {
	Launch(spec VMSpec) (VMProcess, error)
}

// RestoreSpec is one snapshot restore: the run dir already holds disk.img,
// config.json, snapshot-state and snapshot-memory. Restore starts the FC
// process with a fresh API socket; the provider then loads the snapshot
// through that socket and reattaches the host-side channels.
type RestoreSpec struct {
	ID     string
	RunDir string
}

// Restorer is the optional launcher capability used by Provider.Resume.
// Keeping it separate from Launcher means fake/test launchers that only boot
// fresh VMs do not have to implement restore.
type Restorer interface {
	Restore(spec RestoreSpec) (VMProcess, error)
}

type firecrackerLauncher struct {
	assetsDir string
	bootWait  time.Duration
}

// preflight verifies the machine can run Firecracker before any Spawn.
func (l *firecrackerLauncher) preflight(cfg Config) error {
	if _, err := l.fcBinary(); err != nil {
		return err
	}
	if _, err := l.kernel(); err != nil {
		return err
	}
	if _, err := l.rootfs(); err != nil {
		return err
	}
	if cfg.RunDir == "" {
		return fmt.Errorf("firecracker: RunDir not set")
	}
	if err := os.MkdirAll(cfg.RunDir, 0o755); err != nil {
		return fmt.Errorf("firecracker: run dir: %w", err)
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("firecracker: /dev/kvm not usable: %w (plan gate 1)", err)
	}
	kvm.Close()
	return nil
}

func (l *firecrackerLauncher) fcBinary() (string, error) {
	matches, err := filepath.Glob(filepath.Join(l.assetsDir, "firecracker-v*-x86_64"))
	if err != nil || len(matches) == 0 {
		return "", fmt.Errorf("firecracker: no FC binary in %s (want firecracker-v*-x86_64)", l.assetsDir)
	}
	sort.Strings(matches)
	bin := matches[len(matches)-1]
	if fi, err := os.Stat(bin); err != nil || fi.IsDir() {
		return "", fmt.Errorf("firecracker: FC binary %s unusable", bin)
	}
	return bin, nil
}

func (l *firecrackerLauncher) kernel() (string, error) {
	matches, err := filepath.Glob(filepath.Join(l.assetsDir, "vmlinux-*"))
	if err != nil || len(matches) == 0 {
		return "", fmt.Errorf("firecracker: no kernel in %s (want vmlinux-*)", l.assetsDir)
	}
	sort.Strings(matches)
	return matches[len(matches)-1], nil
}

func (l *firecrackerLauncher) rootfs() (string, error) {
	path := filepath.Join(l.assetsDir, "rootfs.img")
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("firecracker: rootfs %s: %w (build with scripts/mkrootfs.sh)", path, err)
	}
	return path, nil
}

// Restore starts an FC process against an existing run dir so the provider
// can PUT /snapshot/load. Unlike Launch it must NOT materialize or touch
// disk.img (that file is the hibernated guest's filesystem), and it does not
// write config.json (the snapshot's device state replaces the boot config).
func (l *firecrackerLauncher) Restore(spec RestoreSpec) (VMProcess, error) {
	if spec.RunDir == "" {
		return nil, fmt.Errorf("firecracker: restore %s: empty run dir", spec.ID)
	}
	bin, err := l.fcBinary()
	if err != nil {
		return nil, err
	}
	apiSock := filepath.Join(spec.RunDir, "api.sock")
	vmuxSock := filepath.Join(spec.RunDir, "vmux.sock")
	for _, stale := range []string{apiSock, vmuxSock} {
		if err := os.Remove(stale); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("stale socket %s: %w", stale, err)
		}
	}
	serialPath := filepath.Join(spec.RunDir, "serial.log")
	serial, err := os.OpenFile(serialPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("serial log: %w", err)
	}
	defer serial.Close()

	cmd := exec.Command(bin, "--api-sock", apiSock)
	cmd.Stdout = serial
	cmd.Stderr = serial
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start FC restore: %w", err)
	}
	p := &fcProcess{cmd: cmd, uds: vmuxSock, disk: filepath.Join(spec.RunDir, "disk.img"), done: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	wait := l.bootWait
	if wait <= 0 {
		wait = 10 * time.Second
	}
	// FC creates api.sock during early init; poll until it exists so the
	// provider's snapshot-load call has something to dial. A process that
	// exits here (corrupt snapshot / missing asset) fails loud immediately.
	deadline := time.Now().Add(wait)
	for {
		if fileExists(apiSock) {
			return p, nil
		}
		select {
		case <-p.done:
			tail, _ := os.ReadFile(serialPath)
			msg := string(tail)
			if len(msg) > 400 {
				msg = msg[len(msg)-400:]
			}
			return nil, fmt.Errorf("FC exited during restore boot: %v; serial tail: %s", p.waitErr, msg)
		default:
		}
		if time.Now().After(deadline) {
			p.StopKeepDisk() // snapshot is still valid; do not delete its disk
			return nil, fmt.Errorf("FC restore api socket did not appear within %s", wait)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// materializeDisk gives the VM its own writable copy of a SEALED rootfs image.
// Booting the shared base rw means concurrent VMs journal-replay the same
// ext4 — the second mount sees mid-replay metadata and symlinks like
// /bin/sh resolve to garbage (ENOENT on every guest exec). One sparse copy
// per VM boot isolates journals at the cost of a few hundred MB of real
// blocks; stale copies are removed before the copy and by Stop().
//
// MAQ-463: the copy is fingerprinted against its source. A copy taken while
// the base was being rewritten could still differ from the image the guest
// expects (the 21/12 coordinator booted a fresh copy whose /bin/sh was gone),
// so a changed source or a divergent copy is refused BEFORE a VM boots.
func (l *firecrackerLauncher) materializeDisk(runDir string) (string, error) {
	base, err := l.rootfs()
	if err != nil {
		return "", err
	}
	before, err := os.Stat(base)
	if err != nil {
		return "", fmt.Errorf("stat rootfs %s: %w", base, err)
	}
	disk := filepath.Join(runDir, "disk.img")
	if err := os.Remove(disk); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("stale disk %s: %w", disk, err)
	}
	if err := copyRootfs(base, disk); err != nil {
		return "", err
	}

	// The base must not have moved while cp read it. A writer mid-rewrite
	// changes the inode's mtime/size; refuse the copy instead of booting a
	// torn image. (Fingerprint equality below catches the remaining cases.)
	after, err := os.Stat(base)
	if err != nil {
		_ = os.Remove(disk)
		return "", fmt.Errorf("stat rootfs %s after copy: %w", base, err)
	}
	if !sameFileVersion(before, after) {
		_ = os.Remove(disk)
		return "", fmt.Errorf("rootfs %s changed while copying (size %d->%d, mtime %s->%s) — refusing an unsealed base",
			base, before.Size(), after.Size(), before.ModTime(), after.ModTime())
	}

	sourceFP, err := fileSHA256(base)
	if err != nil {
		_ = os.Remove(disk)
		return "", fmt.Errorf("fingerprint rootfs %s: %w", base, err)
	}
	copyFP, err := fileSHA256(disk)
	if err != nil {
		_ = os.Remove(disk)
		return "", fmt.Errorf("fingerprint disk copy %s: %w", disk, err)
	}
	if copyFP != sourceFP {
		_ = os.Remove(disk)
		return "", fmt.Errorf("disk copy %s fingerprint %s diverges from sealed rootfs %s fingerprint %s",
			disk, copyFP, base, sourceFP)
	}

	// A source touched during the fingerprint pass is not a sealed snapshot.
	final, err := os.Stat(base)
	if err != nil || !sameFileVersion(before, final) {
		_ = os.Remove(disk)
		return "", fmt.Errorf("rootfs %s changed during fingerprinting — refusing a torn copy", base)
	}

	// Optional build-time seal: scripts/mkrootfs.sh writes <rootfs>.sha256.
	// When present it is the authority (a replaced/corrupt base is refused).
	if err := verifyRootfsManifest(base, sourceFP); err != nil {
		_ = os.Remove(disk)
		return "", err
	}
	return disk, nil
}

// copyRootfs makes the sparse per-VM copy. GNU cp keeps holes sparse; a
// minimal/BusyBox cp without --sparse=always gets one plain-cp retry (still
// correct, just less space-efficient) instead of failing a boot on a missing
// option.
func copyRootfs(base, disk string) error {
	out, err := exec.Command("cp", "--sparse=always", base, disk).CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.ToLower(string(out) + " " + err.Error())
	if !strings.Contains(msg, "unrecognized option") &&
		!strings.Contains(msg, "invalid option") &&
		!strings.Contains(msg, "illegal option") {
		return fmt.Errorf("disk copy %s -> %s: %w: %s", base, disk, err, out)
	}
	// A minimal cp rejected only the sparse flag; retry without it.
	_ = os.Remove(disk)
	out2, err2 := exec.Command("cp", base, disk).CombinedOutput()
	if err2 == nil {
		return nil
	}
	return fmt.Errorf("disk copy %s -> %s: %w: %s; plain-cp fallback: %v: %s",
		base, disk, err, out, err2, out2)
}

// sameFileVersion reports whether two stats describe the same, unmodified
// file. mtime+size catch an in-place rewrite; SameFile catches replacement.
func sameFileVersion(a, b os.FileInfo) bool {
	return a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) &&
		os.SameFile(a, b)
}

// fileSHA256 streams a file's fingerprint (sparse holes read as zeroes).
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// verifyRootfsManifest checks the optional <rootfs>.sha256 seal produced by
// mkrootfs.sh. No manifest means legacy assets (the source-vs-copy fingerprint
// above still applies); a present but unreadable/mismatched seal is fatal.
func verifyRootfsManifest(base, sourceFP string) error {
	manifest := base + ".sha256"
	data, err := os.ReadFile(manifest)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read rootfs seal %s: %w", manifest, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return fmt.Errorf("rootfs seal %s is empty", manifest)
	}
	want := strings.ToLower(fields[0])
	if want != sourceFP {
		return fmt.Errorf("rootfs %s fingerprint %s does not match its seal %s (%s) — refusing to boot an unsealed base",
			base, sourceFP, manifest, want)
	}
	return nil
}

// Launch boots one VM and waits until the FC process accepts its API socket.
// It returns immediately after process start — readiness of the GUEST agent
// is the provider's exec probe, not the launcher's business.
func (l *firecrackerLauncher) Launch(spec VMSpec) (VMProcess, error) {
	if err := os.MkdirAll(spec.RunDir, 0o755); err != nil {
		return nil, fmt.Errorf("run dir: %w", err)
	}
	bin, err := l.fcBinary()
	if err != nil {
		return nil, err
	}
	kernel, err := l.kernel()
	if err != nil {
		return nil, err
	}
	rootfs, err := l.materializeDisk(spec.RunDir)
	if err != nil {
		return nil, err
	}
	// Pre-boot stage-in (MAQ-301): the staged files must be inside the image
	// before the FC process exists — after this point the VM owns the disk.
	if spec.StageDir != "" {
		if err := injectStage(rootfs, spec.StageDir); err != nil {
			return nil, fmt.Errorf("stage into %s: %w (spawn fails loud, no empty-/work boot)", rootfs, err)
		}
	}
	vcpus := spec.VCPUs
	if vcpus <= 0 {
		vcpus = 2
	}
	mem := spec.MemMib
	if mem <= 0 {
		mem = 512
	}

	apiSock := filepath.Join(spec.RunDir, "api.sock")
	vmuxSock := filepath.Join(spec.RunDir, "vmux.sock")
	for _, stale := range []string{apiSock, vmuxSock} {
		if err := os.Remove(stale); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("stale socket %s: %w", stale, err)
		}
	}

	cfg := fmt.Sprintf(`{
  "boot-source": {
    "kernel_image_path": %q,
    "boot_args": "console=ttyS0 reboot=k panic=1 pci=off"
  },
  "drives": [
    {"drive_id": "rootfs", "path_on_host": %q, "is_root_device": true, "is_read_only": false}
  ],
  "machine-config": {"vcpu_count": %d, "mem_size_mib": %d, "smt": false},
  "vsock": {"guest_cid": %d, "uds_path": %q}
}`, kernel, rootfs, vcpus, mem, spec.GuestCID, vmuxSock)
	cfgPath := filepath.Join(spec.RunDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}

	serialPath := filepath.Join(spec.RunDir, "serial.log")
	serial, err := os.OpenFile(serialPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("serial log: %w", err)
	}
	defer serial.Close()

	cmd := exec.Command(bin, "--api-sock", apiSock, "--config-file", cfgPath)
	cmd.Stdout = serial
	cmd.Stderr = serial
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // own group: clean teardown
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start FC: %w", err)
	}

	// The waiter goroutine owns cmd.Wait for the process lifetime; done
	// closes exactly once on exit and gates every reader.
	p := &fcProcess{cmd: cmd, uds: vmuxSock, disk: rootfs, done: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()

	// FC removes api.sock and dies when it rejects the config: a boot
	// failure surfaces as done closing almost immediately. Non-blocking
	// peek — no timers, so a healthy boot always returns a live process.
	select {
	case <-p.done:
		tail, _ := os.ReadFile(serialPath)
		msg := string(tail)
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		return nil, fmt.Errorf("FC exited at boot: %v; serial tail: %s", p.waitErr, msg)
	default:
	}
	return p, nil
}

type fcProcess struct {
	cmd     *exec.Cmd
	uds     string
	disk    string // per-VM rootfs copy, removed on Stop
	done    chan struct{}
	waitErr error // valid only after done is closed
}

func (p *fcProcess) VsockUDS() string { return p.uds }

func (p *fcProcess) Done() <-chan struct{} { return p.done }

// Stop: SIGTERM the process group, wait up to 5s, then SIGKILL. Returns
// after the process is reaped — callers can rely on "no orphan FC".
// The per-VM disk copy goes with it: no orphans on storage either.
func (p *fcProcess) Stop() error {
	return p.stop(true)
}

// StopKeepDisk stops the FC process but leaves disk.img in place — the
// hibernation path (MAQ-290) needs the per-VM filesystem for Resume.
func (p *fcProcess) StopKeepDisk() error {
	return p.stop(false)
}

func (p *fcProcess) stop(removeDisk bool) error {
	if p.cmd.Process == nil {
		return nil
	}
	syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM) // negative pid = group
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
	if removeDisk {
		os.Remove(p.disk)
	}
	return nil
}
