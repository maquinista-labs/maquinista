// Package disk manages per-agent writable overlay files for sandboxed agents.
//
// Layout (plans/draft/sandbox-deployment.md §4 "Per-agent writable disk"): the
// base rootfs is read-only and shared; each agent gets a private writable
// overlay image at <store root>/overlay/<agentID>.img. On ext4 (barceloneta
// /home) overlays are sparse files — apparent size is budgeted up front,
// allocated bytes grow only as the agent writes. The Firecracker phase mounts
// base + overlay at /work in the guest; the tmux backend never allocates one,
// so this package is pure addition until cutover.
//
// GC safety: an overlay is only removable when its agent is NOT in the active
// set AND its mtime is older than a minimum age (guards against removing a
// disk for an agent whose row was just deleted mid-spawn). Callers must always
// pass the active set; a package-level "remove everything" does not exist.
package disk

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// imgExt is the suffix of every overlay image the Store manages.
const imgExt = ".img"

// Store manages overlay images under <root>/overlay.
type Store struct {
	overlayDir string
}

// NewStore returns a Store rooted at dir (the sandbox directory, e.g.
// <MAQUINISTA_DIR>/sandbox). Images live in dir/overlay.
func NewStore(dir string) *Store {
	return &Store{overlayDir: filepath.Join(dir, "overlay")}
}

// OverlayDir is the directory that holds the overlay images.
func (s *Store) OverlayDir() string { return s.overlayDir }

// Path is where the overlay image for agentID lives (exists or not).
func (s *Store) Path(agentID string) string {
	return filepath.Join(s.overlayDir, agentID+imgExt)
}

// Ensure creates the overlay for agentID as a sparse file of size bytes, or
// grows it if a smaller image already exists. Ensure never shrinks and never
// rewrites existing content, so it is safe to call on every spawn.
func (s *Store) Ensure(agentID string, size int64) (string, error) {
	if size <= 0 {
		return "", fmt.Errorf("overlay size must be > 0 (got %d)", size)
	}
	if err := os.MkdirAll(s.overlayDir, 0o755); err != nil {
		return "", fmt.Errorf("overlay dir %s: %w", s.overlayDir, err)
	}
	path := s.Path(agentID)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return "", fmt.Errorf("overlay %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat %s: %w", path, err)
	}
	if fi.Size() < size {
		if err := f.Truncate(size); err != nil {
			return "", fmt.Errorf("truncate %s to %d bytes: %w", path, size, err)
		}
	}
	return path, nil
}

// Remove deletes the overlay for agentID. Reports whether a file was removed.
func (s *Store) Remove(agentID string) (bool, error) {
	path := s.Path(agentID)
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return false, fmt.Errorf("remove overlay %s: %w", path, err)
	}
	return true, nil
}

// FileInfo describes one overlay image on disk.
type FileInfo struct {
	AgentID   string    `json:"agent_id"`
	Path      string    `json:"path"`
	Apparent  int64     `json:"apparent_bytes"` // budgeted size (st_size)
	Allocated int64     `json:"allocated_bytes"`
	ModTime   time.Time `json:"mod_time"`
}

// AllocatedOf reports bytes actually charged to the file (sparse holes are
// free): st_blocks * 512 on filesystems that support sparse files.
func AllocatedOf(fi os.FileInfo) int64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fi.Size()
	}
	return st.Blocks * 512
}

// List returns every overlay image in the store, sorted by agent ID.
// Non-image files are ignored (the overlay dir is owned by this package, but
// operators drop notes there; GC is deliberately blind to them too).
func (s *Store) List() ([]FileInfo, error) {
	entries, err := os.ReadDir(s.overlayDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.overlayDir, err)
	}
	var out []FileInfo
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), imgExt) {
			continue
		}
		path := filepath.Join(s.overlayDir, e.Name())
		fi, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", path, err)
		}
		out = append(out, FileInfo{
			AgentID:   strings.TrimSuffix(e.Name(), imgExt),
			Path:      path,
			Apparent:  fi.Size(),
			Allocated: AllocatedOf(fi),
			ModTime:   fi.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

// Stats totals the store plus the free space on its filesystem.
type Stats struct {
	Files     int   `json:"files"`
	Apparent  int64 `json:"apparent_bytes"`
	Allocated int64 `json:"allocated_bytes"`
	Free      int64 `json:"free_bytes"`
}

// Stats sums List() and reports free bytes on the overlay filesystem.
func (s *Store) Stats() (Stats, error) {
	var st Stats
	files, err := s.List()
	if err != nil {
		return st, err
	}
	for _, f := range files {
		st.Files++
		st.Apparent += f.Apparent
		st.Allocated += f.Allocated
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(s.overlayDir, &fs); err != nil {
		if os.IsNotExist(err) {
			return st, nil // no store yet: nothing allocated, free unknown
		}
		return st, fmt.Errorf("statfs %s: %w", s.overlayDir, err)
	}
	st.Free = int64(fs.Bavail) * int64(fs.Bsize)
	return st, nil
}

// GCFreed describes one overlay removed by GC.
type GCFreed struct {
	FileInfo
}

// GC removes overlay images for agents that are not in active AND whose
// mtime is older than minAge. It returns what was removed; files for active
// agents are never touched regardless of age. minAge must be > 0.
func (s *Store) GC(minAge time.Duration, active map[string]bool) ([]GCFreed, error) {
	if minAge <= 0 {
		return nil, fmt.Errorf("GC min-age must be > 0 (got %s)", minAge)
	}
	files, err := s.List()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-minAge)
	var removed []GCFreed
	for _, f := range files {
		if active[f.AgentID] || !f.ModTime.Before(cutoff) {
			continue
		}
		if err := os.Remove(f.Path); err != nil {
			return removed, fmt.Errorf("gc remove %s: %w", f.Path, err)
		}
		removed = append(removed, GCFreed{FileInfo: f})
	}
	return removed, nil
}
