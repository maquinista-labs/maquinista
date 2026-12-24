package monitor

// ADR-0032 transcript persistence: the monitor already owns the host-side
// runner transcript paths (VMSource mirrors under <RunDir>/<agentID>/transcript,
// plus the native claude/pi/bridge session stores). At every terminal
// transition (leg end, stop, freeze, archive) this sweep copies the complete
// session JSONL into Postgres. It is host-side only and no-ops unless
// MAQUINISTA_TRANSCRIPT_PERSIST=on.
//
// Capture is idempotent per (agent_id, path, sha256). The table stores the
// whole file per row; compaction/retention is deliberately deferred. A file
// that has not grown since the last captured row is skipped without a read.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const transcriptCaptureSweepInterval = 10 * time.Second

// captureAgent is the agents-row projection needed to locate its transcript
// files. Kept local so the capture hook has no dependency on gateway DTOs.
type captureAgent struct {
	ID            string
	TaskID        string
	Runner        string
	Round         *int
	Status        string
	TmuxWindow    string
	SessionID     string
	CWD           string
	WindowName    string
	StartedAt     time.Time
	StopRequested bool
}

// captureTerminalTranscripts is the poll-loop entry point. It throttles the
// sweep; exported CaptureTerminalTranscripts is the direct/test entry.
func (m *Monitor) captureTerminalTranscripts(ctx context.Context) {
	if m == nil || m.pool == nil || m.config == nil || !m.config.TranscriptPersist {
		return
	}
	if !m.lastCaptureSweep.IsZero() && time.Since(m.lastCaptureSweep) < transcriptCaptureSweepInterval {
		return
	}
	m.lastCaptureSweep = time.Now()
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		log.Printf("monitor: transcript capture: %v", err)
	}
}

// CaptureTerminalTranscripts copies every terminal agent's transcript files
// into the transcripts table. A no-op when the feature flag is off or the
// pool is unavailable. Errors are per-file best-effort: one unreadable file
// never blocks the rest of the sweep.
func (m *Monitor) CaptureTerminalTranscripts(ctx context.Context) error {
	if m == nil || m.pool == nil || m.config == nil || !m.config.TranscriptPersist {
		return nil
	}
	rows, err := m.pool.Query(ctx, `
		SELECT id, COALESCE(task_id, last_task_id, ''), COALESCE(runner_type, ''), spawned_round,
		       COALESCE(status, ''), COALESCE(tmux_window, ''),
		       COALESCE(session_id, ''), COALESCE(cwd, ''), COALESCE(window_name, ''),
		       started_at, stop_requested
		FROM agents
		WHERE status IN ('stopped','archived','dead','failed','frozen')
		   -- A task leg that completed via the done verb is released to idle
		   -- (db.MarkDone/RecordFailure): last_task_id snapshots the association
		   -- before task_id is cleared, and that IS a leg end. Ordinary
		   -- executor rows are covered by the same condition. Persistent user
		   -- agents idle between turns have no last_task_id and are only
		   -- captured when they stop/archive.
		   OR (status = 'idle' AND
		       (last_task_id IS NOT NULL OR role IN
		        ('reviewer','fixer','merger','implementor','implementer','healer')))
		   -- A stop request may race the pane teardown; capture here as well
		   -- as on the later stopped transition (a grown file adds one row).
		   OR stop_requested = TRUE
		ORDER BY last_seen DESC NULLS LAST
	`)
	if err != nil {
		return fmt.Errorf("list terminal agents: %w", err)
	}
	defer rows.Close()

	var agents []captureAgent
	for rows.Next() {
		var a captureAgent
		if err := rows.Scan(&a.ID, &a.TaskID, &a.Runner, &a.Round, &a.Status,
			&a.TmuxWindow, &a.SessionID, &a.CWD, &a.WindowName, &a.StartedAt, &a.StopRequested); err != nil {
			return fmt.Errorf("scan terminal agent: %w", err)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, a := range agents {
		reason := captureReason(a)
		for _, path := range m.transcriptFilesFor(a) {
			if err := m.captureTranscriptFile(ctx, a, path, reason); err != nil {
				log.Printf("monitor: transcript capture agent=%s path=%s: %v", a.ID, path, err)
			}
		}
	}
	return nil
}

func captureReason(a captureAgent) string {
	switch a.Status {
	case "archived":
		return "archive"
	case "stopped":
		return "stop"
	case "frozen":
		return "freeze"
	}
	if a.StopRequested {
		return "stop"
	}
	return "leg-end"
}

// transcriptFilesFor resolves every known session file for the agent. VM
// mirrors are discovered by agent id and by the handle (the provider's run
// dir is keyed by the instance id; on normal rows those are the same). The
// native tmux path supplies the runner-specific session store.
func (m *Monitor) transcriptFilesFor(a captureAgent) []string {
	seen := map[string]bool{}
	var out []string
	add := func(path string) {
		if path == "" || seen[path] {
			return
		}
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			return
		}
		seen[path] = true
		out = append(out, path)
	}
	addMatches := func(pattern string) {
		matches, _ := filepath.Glob(pattern)
		for _, path := range matches {
			add(path)
		}
	}

	// Firecracker mirror: <RunDir>/<agentID>/transcript/*.jsonl. Do not gate
	// on runner_type — a VM row records the guest runner (pi/claude), not the
	// substrate.
	if m.config.SandboxRunDir != "" {
		for _, id := range []string{a.ID, a.TmuxWindow} {
			if id == "" || strings.ContainsAny(id, `/\`) {
				continue
			}
			addMatches(filepath.Join(m.config.SandboxRunDir, id, "transcript", "*.jsonl"))
		}
	}

	switch a.Runner {
	case "claude", "openclaude":
		add(captureClaudeFile(a.SessionID))
	case "pi":
		add(capturePiFile(a.SessionID, a.CWD))
	case "brisar-bridge":
		root := bridgeTranscriptRoot()
		name := a.WindowName
		if name == "" {
			name = a.ID
		}
		add(filepath.Join(root, name+".jsonl"))
		add(filepath.Join(root, name+".prev.jsonl"))
	}
	return out
}

// captureClaudeFile scans ~/.claude/projects for the session id (same layout
// as ClaudeSource.findJSONLFile, without the monitor-state cache).
func captureClaudeFile(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	home, _ := os.UserHomeDir()
	claudeDir := filepath.Join(home, ".claude", "projects")
	entries, err := os.ReadDir(claudeDir)
	if err != nil {
		return ""
	}
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		projectDir := filepath.Join(claudeDir, dir.Name())
		indexPath := filepath.Join(projectDir, "sessions-index.json")
		if path := captureSearchClaudeIndex(indexPath, sessionID, projectDir); path != "" {
			return path
		}
		matches, _ := filepath.Glob(filepath.Join(projectDir, "*.jsonl"))
		for _, match := range matches {
			if strings.TrimSuffix(filepath.Base(match), ".jsonl") == sessionID {
				return match
			}
		}
	}
	return ""
}

func captureSearchClaudeIndex(indexPath, sessionID, projectDir string) string {
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return ""
	}
	var index map[string]json.RawMessage
	if err := json.Unmarshal(data, &index); err != nil {
		return ""
	}
	if _, ok := index[sessionID]; !ok {
		return ""
	}
	path := filepath.Join(projectDir, sessionID+".jsonl")
	if _, err := os.Stat(path); err == nil {
		return path
	}
	return ""
}

// capturePiFile resolves the pi session file from the agent row's session id
// and cwd. Pi names files <timestamp>_<uuid>.jsonl under the cwd slug.
func capturePiFile(sessionID, cwd string) string {
	if sessionID == "" || cwd == "" {
		return ""
	}
	home, _ := os.UserHomeDir()
	root := filepath.Join(home, ".pi", "agent", "sessions")
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		root = filepath.Join(dir, "sessions")
	}
	dir := filepath.Join(root, SlugifyCWD(cwd))
	names, err := listSessionFiles(dir)
	if err != nil {
		return ""
	}
	suffix := "_" + sessionID + ".jsonl"
	newest := ""
	for _, name := range names {
		if strings.HasSuffix(name, suffix) && name > newest {
			newest = name
		}
	}
	if newest == "" {
		return ""
	}
	return filepath.Join(dir, newest)
}

// captureTranscriptFile inserts one file version. A file that has not grown
// since the newest captured row AND whose mtime predates that capture is
// skipped without reading. A same-size rewrite still re-reads/hashes, so the
// (agent_id, path, sha256) key — not the size — remains the idempotency
// truth. Rotations create a new path.
func (m *Monitor) captureTranscriptFile(ctx context.Context, a captureAgent, path, reason string) error {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil
	}
	var maxSize int64
	var lastCaptured *time.Time
	if err := m.pool.QueryRow(ctx, `
		SELECT COALESCE(MAX(byte_size), -1), MAX(captured_at)
		FROM transcripts WHERE agent_id = $1 AND path = $2
	`, a.ID, path).Scan(&maxSize, &lastCaptured); err != nil {
		return fmt.Errorf("read captured size: %w", err)
	}
	if info.Size() <= maxSize && lastCaptured != nil && !info.ModTime().After(*lastCaptured) {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read transcript: %w", err)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	_, err = m.pool.Exec(ctx, `
		INSERT INTO transcripts
			(agent_id, task_id, runner, round, path, byte_size, sha256, content, capture_reason)
		VALUES ($1, NULLIF($2,''), $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (agent_id, path, sha256) DO NOTHING
	`, a.ID, a.TaskID, a.Runner, a.Round, path, int64(len(data)), sha, data, reason)
	if err != nil {
		return fmt.Errorf("insert transcript: %w", err)
	}
	return nil
}
