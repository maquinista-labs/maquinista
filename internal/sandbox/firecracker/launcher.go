// launcher.go — real Firecracker VM lifecycle. Shape mirrors the P3
// hand-proof (scripts/sandbox-handboot.sh): one FC process per VM, a
// config-file boot, vsock muxer socket at <runDir>/vmux.sock, serial log to
// <runDir>/serial.log, Stop() = SIGTERM → wait → SIGKILL, no orphans.
package firecracker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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

type firecrackerLauncher struct {
	assetsDir string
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

// materializeDisk gives the VM its own writable copy of the rootfs image.
// Booting the shared base rw means concurrent VMs journal-replay the same
// ext4 — the second mount sees mid-replay metadata and symlinks like
// /bin/sh resolve to garbage (ENOENT on every guest exec). One sparse copy
// per VM boot isolates journals at the cost of a few hundred MB of real
// blocks; stale copies are removed before the copy and by Stop().
func (l *firecrackerLauncher) materializeDisk(runDir string) (string, error) {
	base, err := l.rootfs()
	if err != nil {
		return "", err
	}
	disk := filepath.Join(runDir, "disk.img")
	if err := os.Remove(disk); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("stale disk %s: %w", disk, err)
	}
	if out, err := exec.Command("cp", "--sparse=always", base, disk).CombinedOutput(); err != nil {
		return "", fmt.Errorf("disk copy %s -> %s: %w: %s", base, disk, err, out)
	}
	return disk, nil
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
	os.Remove(p.disk)
	return nil
}
