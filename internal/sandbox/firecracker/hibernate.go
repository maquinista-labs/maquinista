// hibernate.go — MAQ-290 snapshot idle sessions to disk to free RAM.
//
// PauseVM keeps the guest's RAM resident; CreateSnapshot writes memory +
// device state to files and lets the FC process exit, which is the only
// variant that actually returns several hundred MiB per dormant session.
// The per-VM disk copy (MAQ-95) remains the writable rootfs the snapshot
// refers to, so guest filesystem state survives alongside memory.
//
// Lifecycle on this package side:
//
//	Suspend: PATCH /vm {"state":"Paused"} -> PUT /snapshot/create
//	         -> stop the FC process WITHOUT deleting disk.img
//	Resume:  start FC process again -> PUT /snapshot/load (resume_vm)
//	         -> remove snapshot-* (run dir cleaned; disk remains)
//	Discard: remove snapshot-* then Destroy (terminal row cleanup)
//
// Policy (idle threshold, LRU cap) deliberately lives outside this package:
// it needs DB inbox activity and the daemon's env. PlanHibernation below is
// the pure half so the ordering can be tested without Postgres.
package firecracker

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// snapshotStateName/snapshotMemoryName are the two files FC writes for a
	// Full snapshot. The shared "snapshot" prefix is the hibernation marker
	// the orphan sweep and dashboard already understand.
	snapshotStateName  = "snapshot-state"
	snapshotMemoryName = "snapshot-memory"
)

// HibernateCandidate is one live VM considered by the idle/LRU policy.
type HibernateCandidate struct {
	ID           string
	LastActivity time.Time // newest inbox/transcript/agent timestamp
	Busy         bool      // pending or processing inbox row: never idle-suspend
}

// PlanHibernation returns the ids to suspend, ordered least-recently-active
// first. Two rules compose:
//
//  1. idle: not busy and no activity for at least idleFor.
//  2. cap: if more than maxLive would remain, suspend further sessions by
//     LRU until the live count fits. Busy sessions are only evicted by the
//     cap rule (overflow), never by the idle rule.
//
// maxLive <= 0 disables the cap; idleFor <= 0 disables the idle rule. A
// zero LastActivity is treated as ancient, so a just-enumerated VM without
// transcript/inbox history is suspendable — callers seed it from the agent
// row's started_at/last_seen.
func PlanHibernation(cands []HibernateCandidate, now time.Time, idleFor time.Duration, maxLive int) []string {
	ordered := append([]HibernateCandidate(nil), cands...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].LastActivity.Equal(ordered[j].LastActivity) {
			return ordered[i].ID < ordered[j].ID
		}
		return ordered[i].LastActivity.Before(ordered[j].LastActivity)
	})

	suspend := make([]string, 0)
	chosen := make(map[string]bool)
	if idleFor > 0 {
		for _, c := range ordered {
			if c.Busy {
				continue
			}
			if now.Sub(c.LastActivity) >= idleFor {
				suspend = append(suspend, c.ID)
				chosen[c.ID] = true
			}
		}
	}
	if maxLive > 0 {
		remaining := len(ordered) - len(chosen)
		for _, c := range ordered {
			if remaining <= maxLive {
				break
			}
			if chosen[c.ID] {
				continue
			}
			suspend = append(suspend, c.ID)
			chosen[c.ID] = true
			remaining--
		}
	}
	return suspend
}

// snapshotPaths returns the FC snapshot file paths for a run dir.
func snapshotPaths(runDir string) (state, memory string) {
	return filepath.Join(runDir, snapshotStateName), filepath.Join(runDir, snapshotMemoryName)
}

// Hibernated lists run dirs that hold restorable snapshot artifacts and no
// live FC process. This is the enumeration the idle sweeper and the terminal
// reaper share; it never trusts the in-memory registry (a previous daemon may
// have produced the snapshot).
func (p *Provider) Hibernated() ([]string, error) {
	bound, err := p.procScan()
	if err != nil {
		return nil, fmt.Errorf("firecracker: hibernated: proc scan: %w", err)
	}
	entries, err := os.ReadDir(p.cfg.RunDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("firecracker: hibernated: run dir %s: %w", p.cfg.RunDir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !vmIDRe.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(p.cfg.RunDir, e.Name())
		if bound[dir] || !hasCompleteSnapshot(dir) {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out, nil
}

// Suspend snapshots id's VM and stops its FC process without deleting the
// per-VM disk. Snapshot creation runs against the live API socket while the
// VM is paused; only after the files are on disk do we tear the process down.
// A snapshot failure resumes the VM (PATCH /vm Running) and returns the error
// — a paused-but-live VM would be worse than the idle RAM it was meant to free.
func (p *Provider) Suspend(id string) error {
	p.hibernateMu.Lock()
	defer p.hibernateMu.Unlock()
	if !vmIDRe.MatchString(id) {
		return fmt.Errorf("firecracker: bad instance id %q", id)
	}
	runDir := filepath.Join(p.cfg.RunDir, id)
	p.mu.Lock()
	inst := p.vms[id]
	p.mu.Unlock()

	if inst == nil {
		// Not in this process's registry. That is the post-restart adoption
		// case: the FC process may still be bound to the run dir. Snapshot it
		// through the API socket, then enforce the stop via the /proc scan —
		// the same authority Destroy uses. No bound process = already
		// hibernated (or absent), which is a no-op.
		bound, err := p.procScan()
		if err != nil {
			return fmt.Errorf("firecracker: suspend %s: proc scan: %w", id, err)
		}
		if !bound[runDir] {
			return nil
		}
		snapBytes, err := p.snapshotRunDir(id, runDir)
		if err != nil {
			return err
		}
		p.stopBound(runDir)
		log.Printf("hibernate: suspended %s (unregistered/adopted) — snapshot=%d bytes, disk kept, guest RAM freed", id, snapBytes)
		return nil
	}
	if !inst.alive() {
		return nil
	}
	snapBytes, err := p.snapshotRunDir(id, runDir)
	if err != nil {
		return err
	}
	// Remove from the registry before stopping so a concurrent Attach does
	// not hand out a dying handle; Resume loads the snapshot again.
	p.mu.Lock()
	delete(p.vms, id)
	p.mu.Unlock()
	if err := inst.shutdown(true); err != nil {
		return fmt.Errorf("firecracker: suspend %s: stop process: %w", id, err)
	}
	// An adopted instance has no proc handle: shutdown asked the guest to
	// power off asynchronously. Enforce the binding scan so Suspend returns
	// only once the RAM is really gone.
	if inst.proc == nil && p.stopBound != nil {
		p.stopBound(runDir)
	}
	log.Printf("hibernate: suspended %s — snapshot=%d bytes, disk kept, guest RAM freed", id, snapBytes)
	return nil
}

// snapshotRunDir pauses the VM through its API socket, writes the Full
// snapshot into the run dir and unpauses on failure. It does not stop the
// process; the caller owns that step (registry Kill vs /proc enforcement).
func (p *Provider) snapshotRunDir(id, runDir string) (int64, error) {
	apiSock := filepath.Join(runDir, "api.sock")
	if err := fcAPICall(apiSock, http.MethodPatch, "/vm", map[string]string{"state": "Paused"}); err != nil {
		return 0, fmt.Errorf("firecracker: suspend %s: pause: %w", id, err)
	}
	state, memory := snapshotPaths(runDir)
	_ = os.Remove(state)
	_ = os.Remove(memory)
	if err := fcAPICall(apiSock, http.MethodPut, "/snapshot/create", map[string]any{
		"snapshot_type": "Full",
		"snapshot_path": state,
		"mem_file_path": memory,
	}); err != nil {
		// Best effort unpause: leave the live VM usable if snapshot failed.
		_ = fcAPICall(apiSock, http.MethodPatch, "/vm", map[string]string{"state": "Running"})
		_ = os.Remove(state)
		_ = os.Remove(memory)
		return 0, fmt.Errorf("firecracker: suspend %s: create snapshot: %w", id, err)
	}
	var snapBytes int64
	for _, f := range []string{state, memory} {
		if fi, err := os.Stat(f); err == nil {
			snapBytes += fi.Size()
		}
	}
	return snapBytes, nil
}

// Resume restores id from its snapshot, starts a fresh FC process and reopens
// the host-side services (PTY attach, egress, completion, transcript mirror).
// A live registry instance is a no-op; no snapshot is a no-op (the caller's
// normal Attach/spawn path decides what to do next).
func (p *Provider) Resume(id string) error {
	p.hibernateMu.Lock()
	defer p.hibernateMu.Unlock()
	if !vmIDRe.MatchString(id) {
		return fmt.Errorf("firecracker: bad instance id %q", id)
	}
	p.mu.Lock()
	inst := p.vms[id]
	p.mu.Unlock()
	if inst != nil && inst.alive() {
		return nil
	}
	runDir := filepath.Join(p.cfg.RunDir, id)
	state, memory := snapshotPaths(runDir)
	if !fileExists(state) || !fileExists(memory) {
		return nil // nothing hibernated under this id
	}
	restorer, ok := p.launcher.(Restorer)
	if !ok {
		return fmt.Errorf("firecracker: resume %s: launcher does not implement Restorer", id)
	}
	proc, err := restorer.Restore(RestoreSpec{ID: id, RunDir: runDir})
	if err != nil {
		return fmt.Errorf("firecracker: resume %s: %w", id, err)
	}
	if err := waitFCLoad(filepath.Join(runDir, "api.sock"), state, memory, p.cfg.BootTimeout); err != nil {
		stopKeepDisk(proc) // snapshot still valid: preserve the disk it points at
		return fmt.Errorf("firecracker: resume %s: %w", id, err)
	}
	attached, err := p.attach(id, proc)
	if err != nil {
		stopKeepDisk(proc)
		return fmt.Errorf("firecracker: resume %s: reattach: %w", id, err)
	}
	if !attached.Alive() {
		// Attach answers a dead handle (seam contract) when the restored guest
		// is not reachable. Do not delete the snapshot: stop the FC process
		// keep-disk and leave the hibernation restorable for a retry.
		stopKeepDisk(proc)
		return fmt.Errorf("firecracker: resume %s: reattach: restored VM is not alive", id)
	}
	// The restore completed AND the host-side channels are live: the snapshot
	// files are now dead weight (a 512 MiB mem file per dormant session).
	// Remove them only here, so a failed reattach can still be retried; the
	// disk.img always stays — it is the guest's writable rootfs.
	for _, f := range []string{state, memory} {
		if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
			log.Printf("firecracker: resume %s: remove %s: %v (kept)", id, f, err)
		}
	}
	log.Printf("hibernate: resumed %s — snapshot loaded, PTY/egress/completion restored", id)
	return nil
}

// Discard is terminal-state cleanup: a hibernated session whose agent row is
// gone/dead/archived/stop_requested must not keep a restorable disk+memory
// copy forever. Removing the snapshot markers first makes Destroy collect the
// disk too (Destroy deliberately keeps snapshots for live hibernation).
func (p *Provider) Discard(id string) error {
	p.hibernateMu.Lock()
	defer p.hibernateMu.Unlock()
	if !vmIDRe.MatchString(id) {
		return fmt.Errorf("firecracker: bad instance id %q", id)
	}
	runDir := filepath.Join(p.cfg.RunDir, id)
	entries, err := os.ReadDir(runDir)
	if err == nil {
		var removed int
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "snapshot") {
				continue
			}
			if rerr := os.Remove(filepath.Join(runDir, e.Name())); rerr == nil {
				removed++
			} else {
				log.Printf("firecracker: discard %s: remove %s: %v (kept)", id, e.Name(), rerr)
			}
		}
		if removed > 0 {
			log.Printf("hibernate: discard %s — %d snapshot artifact(s) removed", id, removed)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("firecracker: discard %s: read run dir: %w", id, err)
	}
	return p.Destroy(id)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// stopKeepDisk stops a restore process without deleting the per-VM disk, so a
// failed snapshot load/reattach can be retried against the still-valid disk.
func stopKeepDisk(proc VMProcess) {
	if keeper, ok := proc.(interface{ StopKeepDisk() error }); ok {
		_ = keeper.StopKeepDisk()
		return
	}
	_ = proc.Stop()
}

// hasCompleteSnapshot requires BOTH FC files: a half-written create (state
// without memory, or a crash mid-snapshot) is not resumable and must not keep
// reconcile from respawning the leg or the orphan sweep from collecting it.
func hasCompleteSnapshot(dir string) bool {
	state, memory := snapshotPaths(dir)
	return fileExists(state) && fileExists(memory)
}
