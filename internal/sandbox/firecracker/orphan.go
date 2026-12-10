// orphan.go — runDir garbage collection for VMs that died outside the
// provider's lifecycle (MAQ-293). The no-orphan rule (launcher.go: Stop()
// removes the per-VM disk copy) only holds on paths that run code; a
// daemon SIGKILL, a host crash or a hand-killed FC process leaves the
// per-VM runDir behind with its disk.img (≥400MB of materialized rootfs),
// serial.log and the api/vmux sockets — and the next spawn of the same
// agent writes a fresh disk next to the stale one. SweepOrphans walks the
// provider's RunDir and collects the space-heavy runtime artifacts of
// dirs no live process is bound to:
//
//   - a live firecracker process claims its dir via the /proc cmdline
//     scan (the --api-sock/--config-file args name the runDir — the same
//     authority the dashboard's VM panel derives "running" from);
//   - a dir whose mtime is inside the grace period is skipped — between
//     MkdirAll and cmd.Start() the launcher copies the rootfs, so a
//     just-booting VM has a dir with no process to bind it yet;
//   - a dir holding FC snapshot artifacts (snapshot-*) is a HIBERNATED
//     VM: its disk.img backs a restorable snapshot, not garbage — the
//     dashboard's deriveVmState keys on the same markers;
//   - everything else loses disk.img, serial.log and the sockets. The
//     durable record — the transcript mirror, config.json, profile.txt —
//     stays for post-mortem and for the monitor's VMSource.
//
// The doctor sweep loop is the caller (internal/doctor, firecracker arm);
// this package owns the layout knowledge.
package firecracker

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// CollectedDir is one orphan runDir's outcome: the dir, the artifact file
// names removed from it, and the bytes they cost (apparent size — the
// disk copy is sparse, so freed allocation is typically smaller).
type CollectedDir struct {
	Dir   string
	Files []string
	Bytes int64
}

// procScanner returns the set of run dirs (absolute, cleaned) that some
// live process is bound to. Injectable so tests run without /proc games.
type procScanner func() (map[string]bool, error)

// SweepOrphans walks runDir's per-VM subdirs and collects the runtime
// artifacts of every dir with no live firecracker process bound to it
// whose last activity (dir mtime) is older than grace. A missing runDir
// is the "no VM ever spawned" state, not an error. Per-file removal
// failures are logged and skip that file; the sweep never fails a dir for
// one stubborn artifact.
func SweepOrphans(runDir string, grace time.Duration) ([]CollectedDir, error) {
	return sweepOrphans(runDir, grace, time.Now, liveProcRunDirs)
}

func sweepOrphans(runDir string, grace time.Duration, now func() time.Time, live procScanner) ([]CollectedDir, error) {
	// Normalize once: the /proc args are absolute, so a relative runDir
	// (config resolves it, but callers/tests may not) would never match
	// and live VM dirs would look orphaned.
	if abs, err := filepath.Abs(runDir); err == nil {
		runDir = abs
	}
	bound, err := live()
	if err != nil {
		return nil, fmt.Errorf("firecracker: orphan sweep: proc scan: %w", err)
	}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // never spawned a VM — nothing to sweep
		}
		return nil, fmt.Errorf("firecracker: orphan sweep: run dir %s: %w", runDir, err)
	}
	cutoff := now().Add(-grace)
	var out []CollectedDir
	for _, e := range entries {
		// vmIDRe is the dir-name contract every spawn path passes through
		// (provider.Spawn); anything else under RunDir is not ours to touch.
		if !e.IsDir() || !vmIDRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(runDir, e.Name())
		if bound[dir] {
			continue // live VM: its Stop() owns the cleanup (no-orphan rule)
		}
		info, err := os.Stat(dir)
		if err != nil {
			continue // raced a concurrent removal; the next sweep re-checks
		}
		if info.ModTime().After(cutoff) {
			continue // grace: a just-booted VM's dir precedes its process
		}
		if hasSnapshotArtifacts(dir) {
			continue // hibernated: the snapshot resumes from this disk.img
		}
		collected := collectArtifacts(dir)
		if len(collected.Files) == 0 {
			continue
		}
		out = append(out, collected)
	}
	return out, nil
}

// collectArtifacts removes one orphan dir's space-heavy runtime artifacts
// — disk.img, serial.log and every api/vmux socket (the egress listener
// names them <vmux.sock>_<port>) — plus an unconsumed stage-in dir (MAQ-301:
// StageIn parked files that Spawn never injected are pure space) — and
// reports what went.
func collectArtifacts(dir string) CollectedDir {
	out := CollectedDir{Dir: dir}
	names := []string{
		filepath.Join(dir, "disk.img"),
		filepath.Join(dir, "serial.log"),
		filepath.Join(dir, "api.sock"),
	}
	if sockets, err := filepath.Glob(filepath.Join(dir, "vmux.sock*")); err == nil {
		names = append(names, sockets...)
	}
	// The stage dir is collected as a subtree; its files count toward the
	// reclaimed bytes.
	stageDir := filepath.Join(dir, stageDirName)
	if entries, err := os.ReadDir(stageDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if info, err := e.Info(); err == nil {
				out.Bytes += info.Size()
				out.Files = append(out.Files, filepath.Join(stageDirName, e.Name()))
			}
		}
		_ = entries
	}
	for _, p := range names {
		info, err := os.Stat(p)
		if err != nil {
			continue // not present in this dir
		}
		if info.IsDir() {
			continue // paranoia: an artifact name is never a directory
		}
		if err := os.Remove(p); err != nil {
			log.Printf("firecracker: orphan sweep %s: remove %s: %v (kept)", dir, p, err)
			continue
		}
		out.Files = append(out.Files, filepath.Base(p))
		out.Bytes += info.Size()
	}
	// The stage subtree goes with the rest of the artifacts (its files are
	// accounted above). A missing dir is a no-op.
	if err := os.RemoveAll(stageDir); err != nil {
		log.Printf("firecracker: orphan sweep %s: remove %s: %v (kept)", dir, stageDir, err)
	}
	return out
}

// liveProcRunDirs scans /proc once and returns every run dir a live
// process binds. The launcher boots each VM as
// `firecracker --api-sock <runDir>/api.sock --config-file <runDir>/config.json`,
// so those flags name the bound dir; a dead process (crash, kill -9,
// rejected boot) has no /proc entry and its dir is unbound. Zombie and
// kernel-thread entries carry no usable cmdline and bind nothing.
func liveProcRunDirs() (map[string]bool, error) {
	bindings, err := procRunDirPids()
	if err != nil {
		return nil, err
	}
	bound := make(map[string]bool, len(bindings))
	for dir := range bindings {
		bound[dir] = true
	}
	return bound, nil
}

// procRunDirPids scans /proc once and maps every run dir (absolute,
// cleaned) to the pids of the live processes bound to it — the same
// cmdline authority as liveProcRunDirs, plus the pid the Destroy
// enforcement path needs (MAQ-335).
func procRunDirPids() (map[string][]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	bound := make(map[string][]int)
	for _, e := range entries {
		if !isPIDName(e.Name()) {
			continue
		}
		pid := atoiSafe(e.Name())
		if pid <= 0 {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue // vanished mid-scan / not readable — not a binding
		}
		if dir, ok := boundRunDir(splitCmdline(b)); ok {
			bound[dir] = append(bound[dir], pid)
		}
	}
	return bound, nil
}

// boundPIDs returns the pids of the live processes bound to dir.
func boundPIDs(dir string) ([]int, error) {
	bindings, err := procRunDirPids()
	if err != nil {
		return nil, err
	}
	return bindings[filepath.Clean(dir)], nil
}

// stopBoundProcesses hard-stops every live firecracker process bound to
// dir and waits for exit: SIGTERM to the process group (the launcher
// starts each VM in its own group for exactly this), 5 s grace, then
// SIGKILL. This is Destroy's enforcement half (MAQ-335): the graceful
// paths — fcProcess.Stop for provider-owned VMs, the adopted instance's
// best-effort power-off — cover only what the provider lifecycle owns;
// anything still bound after them (a hand-booted VM, a power-off the
// guest ignored) dies by the same /proc authority the orphan sweep reads.
// Returns how many live processes were bound when the stop began; when it
// returns, none remain.
func stopBoundProcesses(dir string) int {
	first, err := boundPIDs(dir)
	if err != nil || len(first) == 0 {
		return 0
	}
	for _, pid := range first {
		killProcessGroup(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pids, err := boundPIDs(dir)
		if err != nil || len(pids) == 0 {
			break // exited (or /proc unreadable — nothing more to do)
		}
		if time.Now().After(deadline) {
			for _, pid := range pids {
				killProcessGroup(pid, syscall.SIGKILL)
			}
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return len(first)
}

// killProcessGroup signals pid's process group, falling back to the
// single pid: launcher-booted VMs own their group (Setpgid), hand-booted
// ones share the booting shell's and only take a direct signal.
func killProcessGroup(pid int, sig syscall.Signal) {
	if syscall.Kill(-pid, sig) == nil {
		return
	}
	_ = syscall.Kill(pid, sig)
}

// atoiSafe parses a decimal pid, 0 on anything else.
func atoiSafe(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// splitCmdline splits a /proc/<pid>/cmdline payload (NUL-separated args).
func splitCmdline(b []byte) []string {
	return strings.Split(string(b), "\x00")
}

// boundRunDir extracts the run dir one process binds: the dir of its
// --api-sock / --config-file value. The flags are FC's boot interface
// (launcher.go and scripts/sandbox-handboot.sh alike), so the dir named
// there is exactly the dir whose artifacts belong to that process.
func boundRunDir(args []string) (string, bool) {
	for i, a := range args {
		if a != "--api-sock" && a != "--config-file" {
			continue
		}
		if i+1 >= len(args) || args[i+1] == "" {
			continue
		}
		dir := filepath.Dir(args[i+1])
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs // relative arg: best-effort against our cwd
		}
		return filepath.Clean(dir), true
	}
	return "", false
}

// isPIDName reports whether a /proc entry name is a numeric pid (skips
// top-level files like cmdline-only entries: uptime, version, ...).
func isPIDName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// hasSnapshotArtifacts reports FC snapshot files (snapshot-*) in a runDir
// — the hibernation markers. A snapshot's memory/disk state needs the
// runDir's disk.img to resume: collecting it would trade a stale image
// for a destroyed restorable VM.
func hasSnapshotArtifacts(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "snapshot") {
			return true
		}
	}
	return false
}
