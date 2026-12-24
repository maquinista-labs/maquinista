package transcriptcapture

// ADR-0032 transcript persistence: the monitor already owns the host-side
// runner transcript paths (VMSource mirrors under <RunDir>/<agentID>/transcript,
// plus the native claude/pi/bridge session stores). At every terminal
// transition (leg end, stop, freeze, archive) this package copies the complete
// session JSONL into Postgres. It is host-side only and no-ops unless
// MAQUINISTA_TRANSCRIPT_PERSIST=on.
//
// Capture is idempotent per (agent_id, path, sha256). The table stores the
// whole file per row; compaction/retention is deliberately deferred. A file
// that has not grown since the last captured row is skipped without a read.
//
// The package is deliberately independent of internal/monitor so terminal
// transitions in the pipeline, gateway, bot, sidecar and cmd layers can call
// the same capture path without an import cycle. The monitor's throttled
// sweep remains the backstop; transition hooks narrow the VM-destroy race.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
)

// Agent is the agents-row projection needed to locate its transcript files.
type Agent struct {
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

// Capturer performs host-side transcript capture against one config + pool.
type Capturer struct {
	Config *config.Config
	Pool   *pgxpool.Pool
}

// Enabled reports whether the ADR-0032 capture flag is on.
func Enabled(cfg *config.Config) bool {
	return cfg != nil && cfg.TranscriptPersist
}

// CaptureAgent is the transition-hook entry point: capture every known
// transcript file for one agent with an explicit reason. It is a no-op when
// the flag is off or the agent row has vanished.
func CaptureAgent(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, agentID, reason string) error {
	c := &Capturer{Config: cfg, Pool: pool}
	return c.CaptureAgent(ctx, agentID, reason)
}

// CaptureAgent implements the transition hook on a Capturer.
func (c *Capturer) CaptureAgent(ctx context.Context, agentID, reason string) error {
	if c == nil || c.Pool == nil || !Enabled(c.Config) || agentID == "" {
		return nil
	}
	a, err := c.agentByID(ctx, agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		// The row may already be gone (reconcile-destroy / hard delete).
		// The VM mirror is keyed by agent id, so capture what is still on
		// disk without needing the row's runner metadata.
		if reason == "" {
			reason = "archive"
		}
		c.captureAgent(ctx, Agent{ID: agentID}, reason)
		return nil
	}
	if err != nil {
		return err
	}
	if reason == "" {
		reason = Reason(a)
	}
	c.captureAgent(ctx, a, reason)
	return nil
}

// CaptureTerminal copies every terminal agent's transcript files into the
// transcripts table. A no-op when the feature flag is off or the pool is
// unavailable. Errors are per-file best-effort: one unreadable file never
// blocks the rest of the sweep.
func (c *Capturer) CaptureTerminal(ctx context.Context) error {
	if c == nil || c.Pool == nil || !Enabled(c.Config) {
		return nil
	}
	rows, err := c.Pool.Query(ctx, `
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

	var agents []Agent
	for rows.Next() {
		var a Agent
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
		c.captureAgent(ctx, a, Reason(a))
	}
	return nil
}

func (c *Capturer) agentByID(ctx context.Context, agentID string) (Agent, error) {
	var a Agent
	err := c.Pool.QueryRow(ctx, `
		SELECT id, COALESCE(task_id, last_task_id, ''), COALESCE(runner_type, ''), spawned_round,
		       COALESCE(status, ''), COALESCE(tmux_window, ''),
		       COALESCE(session_id, ''), COALESCE(cwd, ''), COALESCE(window_name, ''),
		       started_at, stop_requested
		FROM agents WHERE id = $1
	`, agentID).Scan(&a.ID, &a.TaskID, &a.Runner, &a.Round, &a.Status,
		&a.TmuxWindow, &a.SessionID, &a.CWD, &a.WindowName, &a.StartedAt, &a.StopRequested)
	return a, err
}

func (c *Capturer) captureAgent(ctx context.Context, a Agent, reason string) {
	for _, path := range c.transcriptFilesFor(a) {
		if err := c.captureFile(ctx, a, path, reason); err != nil {
			log.Printf("transcriptcapture: agent=%s path=%s: %v", a.ID, path, err)
		}
	}
}

// Reason derives the capture_reason from an agent row when a transition did
// not supply one explicitly.
func Reason(a Agent) string {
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

// TranscriptFilesFor resolves every known session file for the agent. VM
// mirrors are discovered by agent id and by the handle (the provider's run
// dir is keyed by the instance id; on normal rows those are the same). The
// native tmux path supplies the runner-specific session store.
func (c *Capturer) transcriptFilesFor(a Agent) []string {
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
	if c.Config != nil && c.Config.SandboxRunDir != "" {
		for _, id := range []string{a.ID, a.TmuxWindow} {
			if id == "" || strings.ContainsAny(id, `/\`) {
				continue
			}
			addMatches(filepath.Join(c.Config.SandboxRunDir, id, "transcript", "*.jsonl"))
		}
	}

	switch a.Runner {
	case "claude", "openclaude":
		add(ClaudeFile(a.SessionID))
	case "pi":
		add(PiFile(a.SessionID, a.CWD))
	case "brisar-bridge":
		root := BridgeTranscriptRoot()
		name := a.WindowName
		if name == "" {
			name = a.ID
		}
		add(filepath.Join(root, name+".jsonl"))
		add(filepath.Join(root, name+".prev.jsonl"))
	}
	return out
}

// ClaudeFile scans ~/.claude/projects for the session id (same layout as
// ClaudeSource.findJSONLFile, without the monitor-state cache).
func ClaudeFile(sessionID string) string {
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
		if path := searchClaudeIndex(indexPath, sessionID, projectDir); path != "" {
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

func searchClaudeIndex(indexPath, sessionID, projectDir string) string {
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

// PiFile resolves the pi session file from the agent row's session id and
// cwd. Pi names files <timestamp>_<uuid>.jsonl under the cwd slug.
func PiFile(sessionID, cwd string) string {
	if sessionID == "" || cwd == "" {
		return ""
	}
	root := PiSessionsRoot()
	dir := filepath.Join(root, SlugifyCWD(cwd))
	names, err := ListSessionFiles(dir)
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

// PiSessionsRoot resolves the session-store root: PI_CODING_AGENT_DIR
// rebases the whole store (/<dir>/sessions); default ~/.pi/agent/sessions.
func PiSessionsRoot() string {
	if dir := os.Getenv("PI_CODING_AGENT_DIR"); dir != "" {
		return filepath.Join(dir, "sessions")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".pi", "agent", "sessions")
}

// SlugifyCWD reproduces pi 0.73.1's session directory slug.
func SlugifyCWD(cwd string) string {
	s := strings.TrimPrefix(cwd, "/")
	s = strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(s)
	return "--" + s + "--"
}

// ListSessionFiles returns the .jsonl file names in dir sorted ascending
// (pi's <timestamp>_ prefix makes lexicographic order chronological).
func ListSessionFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// BridgeTranscriptRoot resolves the transcript root: BRISAR_TRANSCRIPT_DIR
// rebases the store; default ~/.brisar-bridge/transcripts.
func BridgeTranscriptRoot() string {
	if dir := os.Getenv("BRISAR_TRANSCRIPT_DIR"); dir != "" {
		return expandHome(dir)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".brisar-bridge", "transcripts")
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// captureFile inserts one file version. A file that has not grown since the
// newest captured row AND whose mtime predates that capture is skipped
// without reading. A same-size rewrite still re-reads/hashes, so the
// (agent_id, path, sha256) key — not the size — remains the idempotency
// truth. Rotations create a new path.
func (c *Capturer) captureFile(ctx context.Context, a Agent, path, reason string) error {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil
	}
	var maxSize int64
	var lastCaptured *time.Time
	if err := c.Pool.QueryRow(ctx, `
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
	_, err = c.Pool.Exec(ctx, `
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
