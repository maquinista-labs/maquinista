package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/sandbox/disk"
)

// VM/sandbox dashboard surface (MAQ-58, ADR-0010/0012 amendment).
//
// The dashboard treats VM agents as read-only first-class citizens. The
// gateway runs on the engine host, so it can derive the same state from the
// sandbox store the former Next.js handler read. Nothing here writes VM
// state: the only mutating route is the GC button, which surfaces the
// existing disk.Store.GC verb (no new GC policy).

type dashOverlay struct {
	AgentID        string `json:"agent_id"`
	Path           string `json:"path"`
	ApparentBytes  int64  `json:"apparent_bytes"`
	AllocatedBytes int64  `json:"allocated_bytes"`
	ModTime        string `json:"mod_time"`
}

type dashVMInfo struct {
	InstanceID string       `json:"instance_id"`
	State      string       `json:"state"`
	BootedAt   any          `json:"booted_at"`
	Overlay    *dashOverlay `json:"overlay"`
}

type dashEgressRule struct {
	AgentID       string  `json:"agent_id"`
	Host          string  `json:"host"`
	Scheme        string  `json:"scheme"`
	CredentialRef *string `json:"credential_ref"`
}

type dashEgressAudit struct {
	ID          int64   `json:"id"`
	AgentID     string  `json:"agent_id"`
	AgentHandle *string `json:"agent_handle"`
	TS          string  `json:"ts"`
	Host        string  `json:"host"`
	Method      string  `json:"method"`
	Path        string  `json:"path"`
	Allowed     bool    `json:"allowed"`
	Reason      string  `json:"reason"`
	Status      *int    `json:"status"`
	Bytes       *int64  `json:"bytes"`
}

func dashExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~/"))
		}
	}
	return p
}

func dashSandboxDir() string {
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_DIR")); v != "" {
		return dashExpandHome(v)
	}
	dir := strings.TrimSpace(os.Getenv("MAQUINISTA_DIR"))
	if dir == "" {
		dir = "~/.maquinista"
	}
	return filepath.Join(dashExpandHome(dir), "sandbox")
}

func dashRunDir() string {
	if v := strings.TrimSpace(os.Getenv("MAQUINISTA_SANDBOX_RUN_DIR")); v != "" {
		return dashExpandHome(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "sandbox-run"
	}
	return filepath.Join(home, "sandbox-run")
}

// dashScanVMProcs is the same /proc authority the daemon and the old
// dashboard used: the launcher passes
// `--config-file <runDir>/<id>/config.json`, so the argument names the
// instance run dir. Non-Linux or unreadable /proc yields an empty map and
// states degrade honestly to stopped/absent.
func dashScanVMProcs(runDir string) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return out
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(b), "\x00")
		for i, a := range args {
			if a != "--config-file" || i+1 >= len(args) {
				continue
			}
			cfg := args[i+1]
			if !strings.HasPrefix(cfg, runDir+string(os.PathSeparator)) {
				continue
			}
			id := filepath.Base(filepath.Dir(cfg))
			if id != "" && id != "." {
				out[id] = true
			}
			break
		}
	}
	return out
}

func dashDeriveVMState(alive bool, agentStatus string, runDirExists, snapshot bool) string {
	if alive {
		if agentStatus == "stopped" {
			return "adopted"
		}
		return "running"
	}
	if snapshot {
		return "hibernated"
	}
	if runDirExists {
		return "stopped"
	}
	return "absent"
}

func dashOverlayFor(sandboxDir, agentID string) *dashOverlay {
	p := filepath.Join(sandboxDir, "overlay", agentID+".img")
	st, err := os.Stat(p)
	if err != nil {
		return nil
	}
	alloc := disk.AllocatedOf(st)
	return &dashOverlay{
		AgentID: agentID, Path: p, ApparentBytes: st.Size(),
		AllocatedBytes: alloc, ModTime: st.ModTime().UTC().Format(time.RFC3339Nano),
	}
}

func dashVMHasSnapshot(instDir string) bool {
	entries, err := os.ReadDir(instDir)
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

// dashHibernatedVMs lists instance ids that hold restorable snapshot
// artifacts. Suspend writes them and a successful Resume removes them, so
// the marker is the gateway's authoritative "this leg has no live VM"
// signal — the agents row keeps its pre-hibernation live status.
func dashHibernatedVMs(runDir string) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if dashVMHasSnapshot(filepath.Join(runDir, e.Name())) {
			out[e.Name()] = true
		}
	}
	return out
}

func dashVMInfoFor(runDir, sandboxDir, instanceID, agentID, status string, alive map[string]bool) dashVMInfo {
	instDir := filepath.Join(runDir, instanceID)
	info := dashVMInfo{
		InstanceID: instanceID,
		Overlay:    dashOverlayFor(sandboxDir, agentID),
	}
	st, err := os.Stat(instDir)
	runDirExists := err == nil
	snapshot := runDirExists && dashVMHasSnapshot(instDir)
	info.State = dashDeriveVMState(alive[instanceID], status, runDirExists, snapshot)
	if runDirExists {
		if cfg, err := os.Stat(filepath.Join(instDir, "config.json")); err == nil {
			info.BootedAt = cfg.ModTime().UTC().Format(time.RFC3339Nano)
		}
	}
	_ = st
	return info
}

func (s *Server) dashAttachVM(_ context.Context, agents []dashAgent) error {
	runDir, sandboxDir := dashRunDir(), dashSandboxDir()
	var procs map[string]bool
	for i := range agents {
		agents[i].VM = nil
		if agents[i].Runner != "vm" {
			continue
		}
		if procs == nil {
			procs = dashScanVMProcs(runDir)
		}
		instanceID := agents[i].ID
		if agents[i].TmuxWindow != nil && *agents[i].TmuxWindow != "" {
			instanceID = *agents[i].TmuxWindow
		}
		vm := dashVMInfoFor(runDir, sandboxDir, instanceID, agents[i].ID, agents[i].Status, procs)
		agents[i].VM = vm
	}
	return nil
}

func (s *Server) dashEgressRules(ctx context.Context, agentID string) ([]dashEgressRule, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT agent_id, host, scheme, COALESCE(credential_ref, '')
		FROM sandbox_egress_rules WHERE agent_id = $1
		ORDER BY host, scheme`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashEgressRule{}
	for rows.Next() {
		var r dashEgressRule
		var cred string
		if err := rows.Scan(&r.AgentID, &r.Host, &r.Scheme, &cred); err != nil {
			return nil, err
		}
		if cred != "" {
			r.CredentialRef = &cred
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) dashEgressAudit(ctx context.Context, agentID string, limit int) ([]dashEgressAudit, error) {
	args := []any{}
	where := ""
	if agentID != "" {
		args = append(args, agentID)
		where = "WHERE e.agent_id = $1"
	}
	args = append(args, limit)
	q := fmt.Sprintf(`
		SELECT e.id, e.agent_id, a.handle, e.ts, e.host, e.method, e.path,
		       e.allowed, e.reason, e.status, e.bytes
		FROM sandbox_egress_audit e
		LEFT JOIN agents a ON a.id = e.agent_id
		%s ORDER BY e.ts DESC LIMIT $%d`, where, len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []dashEgressAudit{}
	for rows.Next() {
		var r dashEgressAudit
		var at time.Time
		if err := rows.Scan(&r.ID, &r.AgentID, &r.AgentHandle, &at, &r.Host,
			&r.Method, &r.Path, &r.Allowed, &r.Reason, &r.Status, &r.Bytes); err != nil {
			return nil, err
		}
		r.TS = iso(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) handleDashAgentSandbox(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	var runnerType, status, instanceRef string
	err := s.pool.QueryRow(r.Context(), `
		SELECT runner_type, status, COALESCE(instance_ref,'') FROM agents WHERE id = $1`, id).
		Scan(&runnerType, &status, &instanceRef)
	if err == pgx.ErrNoRows {
		writeNoStore(w, http.StatusNotFound, map[string]any{"error": "not_found", "id": id})
		return nil
	}
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	if runnerType != "vm" {
		writeNoStore(w, http.StatusOK, map[string]any{"backend": "tmux", "vm": nil, "egress": nil})
		return nil
	}
	instanceID := id
	if _, resolvedID, ok := sandbox.SplitInstanceRef(instanceRef); ok {
		instanceID = resolvedID
	}
	vm := dashVMInfoFor(dashRunDir(), dashSandboxDir(), instanceID, id, status, dashScanVMProcs(dashRunDir()))
	rules, err := s.dashEgressRules(r.Context(), id)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	recent, err := s.dashEgressAudit(r.Context(), id, 50)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{
		"backend": "vm", "vm": vm,
		"egress": map[string]any{"rules": rules, "recent": recent},
	})
	return nil
}

func dashDiskBudget() map[string]int64 {
	maxVMs := int64(8)
	perVM := int64(512 * 1024 * 1024)
	if n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("SANDBOX_MAX_VMS")), 10, 64); err == nil && n > 0 {
		maxVMs = n
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("SANDBOX_VM_DISK_MB")), 10, 64); err == nil && n > 0 {
		perVM = n * 1024 * 1024
	}
	return map[string]int64{"max_vms": maxVMs, "per_vm_bytes": perVM, "total_bytes": maxVMs * perVM}
}

func (s *Server) dashDiskSummary() (map[string]any, error) {
	store := disk.NewStore(dashSandboxDir())
	files, err := store.List()
	if err != nil {
		return nil, err
	}
	stats, err := store.Stats()
	if err != nil {
		return nil, err
	}
	outFiles := make([]dashOverlay, 0, len(files))
	for _, f := range files {
		outFiles = append(outFiles, dashOverlay{
			AgentID: f.AgentID, Path: f.Path, ApparentBytes: f.Apparent,
			AllocatedBytes: f.Allocated, ModTime: f.ModTime.UTC().Format(time.RFC3339Nano),
		})
	}
	var free any = stats.Free
	if _, err := os.Stat(store.OverlayDir()); err != nil {
		free = nil // no store yet — mirror the dashboard's honest null
	}
	return map[string]any{
		"dir": store.OverlayDir(),
		"stats": map[string]any{
			"files": stats.Files, "apparent_bytes": stats.Apparent,
			"allocated_bytes": stats.Allocated, "free_bytes": free,
		},
		"budget": dashDiskBudget(),
		"files":  outFiles,
	}, nil
}

func (s *Server) dashGCCandidates(ctx context.Context) ([]dashOverlay, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM agents`)
	if err != nil {
		return nil, err
	}
	active := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		active[strings.TrimSpace(id)] = true
	}
	rows.Close()
	files, err := disk.NewStore(dashSandboxDir()).List()
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	out := []dashOverlay{}
	for _, f := range files {
		if active[f.AgentID] || !f.ModTime.Before(cutoff) {
			continue
		}
		out = append(out, dashOverlay{
			AgentID: f.AgentID, Path: f.Path, ApparentBytes: f.Apparent,
			AllocatedBytes: f.Allocated, ModTime: f.ModTime.UTC().Format(time.RFC3339Nano),
		})
	}
	return out, nil
}

func (s *Server) handleDashSandboxDisk(w http.ResponseWriter, r *http.Request, _ *Client) error {
	summary, err := s.dashDiskSummary()
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	candidates, err := s.dashGCCandidates(r.Context())
	if err != nil {
		candidates = []dashOverlay{}
	}
	summary["gc_candidates"] = candidates
	writeNoStore(w, http.StatusOK, summary)
	return nil
}

var dashGCMinAgeRE = regexp.MustCompile(`^[1-9][0-9]*(s|m|h|d)$`)

func (s *Server) handleDashSandboxGC(w http.ResponseWriter, r *http.Request, _ *Client) error {
	minAge := "24h"
	body, ok := s.readBody(w, r)
	if !ok {
		return nil
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		var req struct {
			MinAge *string `json:"min_age"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json")
			return nil
		}
		if req.MinAge != nil {
			if !dashGCMinAgeRE.MatchString(*req.MinAge) {
				writeError(w, http.StatusBadRequest, "invalid_min_age")
				return nil
			}
			minAge = *req.MinAge
		}
	}
	dur, err := time.ParseDuration(minAge)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_min_age")
		return nil
	}
	rows, err := s.pool.Query(r.Context(), `SELECT id FROM agents`)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	active := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		active[strings.TrimSpace(id)] = true
	}
	rows.Close()
	removed, err := disk.NewStore(dashSandboxDir()).GC(dur, active)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{
			"error": "gc_failed", "output": err.Error(),
		})
		return err
	}
	var freed int64
	for _, rm := range removed {
		freed += rm.Allocated
	}
	output := fmt.Sprintf("removed %d overlay(s), freed %d allocated bytes (active agents: %d)",
		len(removed), freed, len(active))
	writeJSON(w, map[string]any{"ok": true, "min_age": minAge, "output": output})
	return nil
}

func (s *Server) handleDashSandboxEgress(w http.ResponseWriter, r *http.Request, _ *Client) error {
	limit := parseLimit(r.URL.Query().Get("limit"), 50, 200)
	rows, err := s.dashEgressAudit(r.Context(), r.URL.Query().Get("agent_id"), limit)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"rows": rows})
	return nil
}
