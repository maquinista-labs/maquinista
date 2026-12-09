// stage.go — pre-boot stage-in (ADR-0021 unblock 4, MAQ-301). Files a
// guest-capable role needs inside the VM are written into the per-VM disk
// image BEFORE boot, via debugfs, under /stage; the guest's init
// (scripts/mkrootfs.sh, rc.sandbox) expands /stage into /work and bootstraps
// git from the staged bundle.
//
// Why debugfs into disk.img and not an exec-channel tar over vsock: the VM
// does not exist yet when staging runs. The disk at that moment is the
// launcher's fresh materialized copy (MAQ-95), so staging has no reader —
// a crash anywhere in the sequence leaves either a never-booted disk (the
// next spawn rematerializes it) or a booted VM whose /work was complete
// before its first PTY session. There is NO write-back in this slice (the
// reviewer is read-only; VERDICT is parsed host-side from the transcript
// mirror) — the flow is one-way by design, per ADR-0021.
//
// debugfs writes into the unmounted image are safe here for the same reason
// mkrootfs.sh populates the rootfs unprivileged: nothing has the image open.
// One trap shapes the whole file: debugfs exits 0 even when an operation
// fails (a missing source file and an allocation failure both only print to
// stderr — observed on e2fsprogs 1.47.2). Exit codes are therefore never
// trusted; every written file is verified back with `stat` and byte-counted.
package firecracker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
)

// stageDirName is both the host-side layout under a run dir
// (<RunDir>/<id>/stage/) and the guest path the files land at (/stage).
const stageDirName = "stage"

// stageFileRe guards /stage basenames the same way vmIDRe guards run-dir
// names: no traversal, no shell metacharacters, no leading dot.
var stageFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Staging budget. The disk is a 1 G rootfs copy that carries node + pi +
// guest-agent; a maquinista-sized worktree stages ~50 MB tar + ~40 MB
// bundle. The caps exist so a runaway worktree fails the spawn loudly at
// stage time instead of corrupting the guest boot with a half-allocated
// image later (debugfs does not fail allocation errors at exit-code level).
const (
	stageMaxFileBytes  = 256 << 20
	stageMaxTotalBytes = 256 << 20
)

// StageIn implements sandbox.Stager: it parks files for id under
// <RunDir>/<id>/stage/, where the next Spawn of that id picks them up and
// injects them into the fresh disk copy pre-boot. Staging starts clean —
// leftovers from an earlier round of the same id are removed first.
func (p *Provider) StageIn(id string, files map[string][]byte) error {
	if !vmIDRe.MatchString(id) {
		return fmt.Errorf("firecracker: stage-in: bad instance id %q", id)
	}
	if len(files) == 0 {
		return fmt.Errorf("firecracker: stage-in %s: no files", id)
	}
	total := 0
	for name, data := range files {
		if !stageFileRe.MatchString(name) {
			return fmt.Errorf("firecracker: stage-in %s: bad file name %q", id, name)
		}
		if len(data) == 0 {
			return fmt.Errorf("firecracker: stage-in %s: empty file %q", id, name)
		}
		if len(data) > stageMaxFileBytes {
			return fmt.Errorf("firecracker: stage-in %s: %s is %d bytes, over the %d cap", id, name, len(data), stageMaxFileBytes)
		}
		total += len(data)
	}
	if total > stageMaxTotalBytes {
		return fmt.Errorf("firecracker: stage-in %s: %d total bytes, over the %d cap", id, total, stageMaxTotalBytes)
	}

	dir := filepath.Join(p.cfg.RunDir, id, stageDirName)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("firecracker: stage-in %s: clear stale stage: %w", id, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("firecracker: stage-in %s: mkdir: %w", id, err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return fmt.Errorf("firecracker: stage-in %s: write %s: %w", id, name, err)
		}
	}
	return nil
}

// resolveDebugfs resolves the debugfs binary (e2fsprogs). On Debian it lives
// in /sbin — off the PATH of an unprivileged daemon shell — so the well-known
// sbin dirs are probed explicitly. (Named resolveDebugfs, not debugfsBin:
// completion_gate_test.go on main owns the debugfsBin test-helper name —
// the round-5 merge gate caught the redeclaration.)
func resolveDebugfs() (string, error) {
	if p, err := exec.LookPath("debugfs"); err == nil {
		return p, nil
	}
	for _, c := range []string{"/sbin/debugfs", "/usr/sbin/debugfs"} {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("firecracker: debugfs (e2fsprogs) not found on PATH or in /sbin, /usr/sbin — cannot stage into the VM disk")
}

// stageStatSizeRe extracts the inode size from `debugfs -R "stat ..."`.
// The size lives on the "User: N Group: N Project: N Size: N" line; the
// FIRST match is that line (the later "Fragment: ... Size: 0" and the
// uncolonized "Size of extra inode fields" can never win first match).
var stageStatSizeRe = regexp.MustCompile(`Size:\s+(\d+)`)

// stageStatBlocksRe extracts the 1K-unit Blockcount from the same stat
// output. Needed because debugfs write sets i_size to the FULL source size
// even when block allocation fails mid-file (observed on e2fsprogs 1.47.2:
// a 64 MB source into a 32 MB image leaves Size: 67108864 with only the
// blocks that fit allocated) — the byte count alone cannot detect a
// partial write, the block count can: a fully-written file always has
// blockcount*1024 >= size.
var stageStatBlocksRe = regexp.MustCompile(`Blockcount:\s+(\d+)`)

// injectStage writes every file in stageDir into the (unmounted) disk image
// under /stage, verifying each one back. The disk is a fresh materialized
// copy that no VM has opened — this MUST run before the FC process starts.
func injectStage(disk, stageDir string) error {
	bin, err := resolveDebugfs()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return fmt.Errorf("firecracker: stage %s: %w", stageDir, err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("firecracker: stage %s: empty stage dir", stageDir)
	}
	// Fresh rootfs copies carry no /stage; tolerate an image that does
	// (mkdir failure output is noise — the per-file verification below is
	// the gate).
	_, _ = runDebugfs(bin, disk, "mkdir "+stageDirName)
	for _, e := range entries {
		if e.IsDir() {
			return fmt.Errorf("firecracker: stage %s: %q is a directory — the stage contract is flat files only", stageDir, e.Name())
		}
		src := filepath.Join(stageDir, e.Name())
		if _, err := runDebugfs(bin, disk, fmt.Sprintf("write %s /%s/%s", src, stageDirName, e.Name())); err != nil {
			return fmt.Errorf("firecracker: stage %s: write %s: %w", stageDir, e.Name(), err)
		}
		out, err := runDebugfs(bin, disk, fmt.Sprintf("stat /%s/%s", stageDirName, e.Name()))
		if err != nil {
			return fmt.Errorf("firecracker: stage %s: verify %s: %w", stageDir, e.Name(), err)
		}
		info, err := e.Info()
		if err != nil {
			return fmt.Errorf("firecracker: stage %s: stat source %s: %w", stageDir, e.Name(), err)
		}
		m := stageStatSizeRe.FindStringSubmatch(out)
		if m == nil {
			return fmt.Errorf("firecracker: stage %s: verify %s: no /%s inode in disk (write silently failed)", stageDir, e.Name(), stageDirName)
		}
		got, perr := strconv.ParseInt(m[1], 10, 64)
		if perr != nil {
			return fmt.Errorf("firecracker: stage %s: verify %s: bad inode size %q", stageDir, e.Name(), m[1])
		}
		if got != info.Size() {
			return fmt.Errorf("firecracker: stage %s: verify %s: inode size %d, want %d", stageDir, e.Name(), got, info.Size())
		}
		// i_size alone lies on partial writes — require the blocks to back it.
		if bm := stageStatBlocksRe.FindStringSubmatch(out); bm != nil {
			blocks, berr := strconv.ParseInt(bm[1], 10, 64)
			if berr == nil && blocks*1024 < info.Size() {
				return fmt.Errorf("firecracker: stage %s: verify %s: only %d KB of blocks back a %d-byte file (allocation failed mid-write)", stageDir, e.Name(), blocks, info.Size())
			}
		}
	}
	return nil
}

func runDebugfs(bin, disk, cmd string) (string, error) {
	out, err := exec.Command(bin, "-w", "-R", cmd, disk).CombinedOutput()
	// debugfs exits 0 on most failures — treat stderr-worthy output as the
	// error text and let the caller verify outcomes (injectStage does).
	if err != nil {
		return string(out), fmt.Errorf("debugfs %s: %w: %s", cmd, err, string(out))
	}
	return string(out), nil
}
