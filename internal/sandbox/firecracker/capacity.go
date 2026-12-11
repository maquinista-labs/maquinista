// capacity.go — host-headroom admission gate before a VM boot (MAQ-291).
//
// Booting a VM costs at least a ~415 MiB disk copy plus transcript growth, and
// 512 MiB of guest RAM. Without a gate a full host fails mid-round (ENOSPC in
// the guest, or the OOM killer) instead of refusing the spawn cleanly. Spawn
// measures free disk on the run-dir filesystem and available host RAM before
// the launcher touches the rootfs; a refusal is a structured
// sandbox.CapacityError wrapping sandbox.ErrNoCapacity, which the task
// scheduler already retries on its spawn-failure backoff ladder.
//
// Thresholds live on Config (MinFreeDiskBytes / MinAvailableRAMBytes) and
// DefaultConfig seeds them from the environment. A zero Config field disables
// that check — useful for injected/test launchers that never touch the disk.
package firecracker

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/maquinista-labs/maquinista/internal/sandbox"
)

const (
	// DefaultMinFreeDiskBytes is the disk floor before a boot: the per-VM
	// rootfs copy is >=415 MiB and transcripts add growth on top, so ~2 GiB
	// leaves room for the copy plus a round's writes.
	DefaultMinFreeDiskBytes int64 = 2 << 30
	// DefaultMinAvailableRAMBytes is the host-RAM floor before a boot. One
	// 512 MiB guest plus daemon/OS headroom must fit; below ~1 GiB the next
	// boot is an OOM candidate.
	DefaultMinAvailableRAMBytes int64 = 1 << 30

	// Canonical environment knobs. The *_BYTES spellings are accepted as
	// aliases; values may be plain bytes or human suffixes (K/KiB/M/MiB/G/GiB).
	EnvMinFreeDisk      = "MAQUINISTA_SANDBOX_MIN_FREE_DISK"
	EnvMinAvailableRAM  = "MAQUINISTA_SANDBOX_MIN_AVAILABLE_RAM"
	envMinFreeDiskBytes = "MAQUINISTA_SANDBOX_MIN_FREE_DISK_BYTES"
	envMinRAMBytes      = "MAQUINISTA_SANDBOX_MIN_AVAILABLE_RAM_BYTES"
	// Dashboard/plan spelling aliases (SANDBOX_* is already used for the
	// display-only MAX_VMS / VM_DISK_MB knobs).
	envSandboxMinFreeDiskMB = "SANDBOX_MIN_FREE_DISK_MB"
	envSandboxMinRAMMB      = "SANDBOX_MIN_AVAILABLE_RAM_MB"
)

// Accepted byte-spelling aliases (longest-standing first). Kept broad so an
// operator's existing convention keeps working across the pre-MAQ-291 names.
var (
	minDiskByteEnvs = []string{
		EnvMinFreeDisk,
		envMinFreeDiskBytes,
		"MAQUINISTA_SANDBOX_MIN_DISK",
		"MAQUINISTA_SANDBOX_MIN_DISK_BYTES",
		"MAQUINISTA_SANDBOX_DISK_MIN_FREE",
	}
	minRAMByteEnvs = []string{
		EnvMinAvailableRAM,
		envMinRAMBytes,
		"MAQUINISTA_SANDBOX_MIN_RAM",
		"MAQUINISTA_SANDBOX_MIN_RAM_BYTES",
		"MAQUINISTA_SANDBOX_MIN_FREE_RAM",
	}
	minDiskMBEnvs = []string{
		envSandboxMinFreeDiskMB,
		"MAQUINISTA_SANDBOX_MIN_FREE_DISK_MB",
		"MAQUINISTA_SANDBOX_MIN_DISK_MB",
		"SANDBOX_MIN_DISK_MB",
	}
	minRAMMBEnvs = []string{
		envSandboxMinRAMMB,
		"MAQUINISTA_SANDBOX_MIN_AVAILABLE_RAM_MB",
		"MAQUINISTA_SANDBOX_MIN_RAM_MB",
		"MAQUINISTA_SANDBOX_MIN_FREE_RAM_MB",
		"SANDBOX_MIN_RAM_MB",
	}
)

// diskFreeBytes is the statfs seam (tests replace it to exercise the gate
// without filling a real filesystem).
var diskFreeBytes = func(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// availableRAMBytes reads MemAvailable from /proc/meminfo — the kernel's
// estimate of allocatable memory without swapping, which is the right number
// for an admission gate. Tests replace it to avoid depending on the host.
var availableRAMBytes = func() (int64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "MemAvailable:" {
			continue
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse MemAvailable %q: %w", fields[1], err)
		}
		return kb * 1024, nil
	}
	return 0, fmt.Errorf("MemAvailable missing from /proc/meminfo")
}

// parseByteCount accepts a plain byte count or a K/KiB/M/MiB/G/GiB suffix
// (case-insensitive, powers of 1024). It deliberately rejects negative values:
// a threshold below zero is a config bug, not "disable".
func parseByteCount(s string) (int64, error) {
	v := strings.ToUpper(strings.TrimSpace(s))
	if v == "" {
		return 0, fmt.Errorf("empty byte count")
	}
	mult := int64(1)
	for _, suffix := range []struct {
		s string
		m int64
	}{
		{"KIB", 1 << 10}, {"KB", 1 << 10}, {"K", 1 << 10},
		{"MIB", 1 << 20}, {"MB", 1 << 20}, {"M", 1 << 20},
		{"GIB", 1 << 30}, {"GB", 1 << 30}, {"G", 1 << 30},
		{"B", 1},
	} {
		if strings.HasSuffix(v, suffix.s) {
			mult = suffix.m
			v = strings.TrimSpace(strings.TrimSuffix(v, suffix.s))
			break
		}
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("negative byte count %q", s)
	}
	return n * mult, nil
}

// envByteCount returns the first set env var among names. An invalid value is
// logged and falls back to def rather than silently changing the floor to 0.
func envByteCount(def int64, names ...string) (int64, bool) {
	for _, name := range names {
		raw, ok := os.LookupEnv(name)
		if !ok || strings.TrimSpace(raw) == "" {
			continue
		}
		n, err := parseByteCount(raw)
		if err != nil {
			log.Printf("firecracker: ignoring invalid %s=%q: %v (using %d bytes)", name, raw, err, def)
			return def, true
		}
		return n, true
	}
	return def, false
}

// capacityLimitsFromEnv resolves the DefaultConfig floors. Explicit byte
// spellings win over the MB display aliases.
func capacityLimitsFromEnv() (disk, ram int64) {
	disk, diskSet := envByteCount(DefaultMinFreeDiskBytes, minDiskByteEnvs...)
	if !diskSet {
		if mb, ok := envMBList(minDiskMBEnvs...); ok {
			disk = mb
		}
	}
	ram, ramSet := envByteCount(DefaultMinAvailableRAMBytes, minRAMByteEnvs...)
	if !ramSet {
		if mb, ok := envMBList(minRAMMBEnvs...); ok {
			ram = mb
		}
	}
	return disk, ram
}

// envMBList returns the first valid MiB value among names. Invalid values are
// logged and treated as unset so a typo can never silently drop the floor to 0.
func envMBList(names ...string) (int64, bool) {
	for _, name := range names {
		mb, ok, err := envMB(name)
		if err != nil {
			log.Printf("firecracker: ignoring invalid %s: %v", name, err)
			continue
		}
		if ok {
			return mb, true
		}
	}
	return 0, false
}

// envMB reads a plain number of MiB for the SANDBOX_*_MB aliases and reports
// whether it was set.
func envMB(name string) (int64, bool, error) {
	raw, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, true, err
	}
	if n < 0 {
		return 0, true, fmt.Errorf("negative value %q", raw)
	}
	return n * (1 << 20), true, nil
}

// nearestExistingPath walks up until it finds a stat-able path, so the gate
// works even before the launcher has created RunDir.
func nearestExistingPath(path string) string {
	for p := path; p != ""; {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return path
}

// checkCapacity enforces the configured floors. It is called at the top of
// Spawn, before any disk copy / stage-in / process start. Probe errors fail
// the spawn loudly too: blindly booting when headroom is unmeasurable is the
// ENOSPC/OOM surprise this gate exists to prevent.
func (p *Provider) checkCapacity() error {
	diskFloor := p.cfg.MinFreeDiskBytes
	if diskFloor > 0 {
		path := p.cfg.RunDir
		if path == "" {
			path = os.TempDir()
		}
		free, err := p.diskFreeBytes(nearestExistingPath(path))
		if err != nil {
			return fmt.Errorf("firecracker: capacity probe (disk %s): %w", path, err)
		}
		if free < diskFloor {
			return &sandbox.CapacityError{Resource: "disk", AvailableBytes: free, RequiredBytes: diskFloor}
		}
	}
	ramFloor := p.cfg.MinAvailableRAMBytes
	if ramFloor > 0 {
		avail, err := p.availableRAMBytes()
		if err != nil {
			return fmt.Errorf("firecracker: capacity probe (RAM): %w", err)
		}
		if avail < ramFloor {
			return &sandbox.CapacityError{Resource: "ram", AvailableBytes: avail, RequiredBytes: ramFloor}
		}
	}
	return nil
}
