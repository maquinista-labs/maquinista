package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// BridgeSource implements TranscriptSource for the brisar-bridge runner
// (ADR-0014 P1). The bridge writes a synthetic system/user/assistant
// transcript per turn (internal/brisar/transcript.go), so this source is
// deliberately thin: the file is bound deterministically by agents.id —
// <BRISAR_TRANSCRIPT_DIR>/<agentID>.jsonl — with none of the mtime-race
// binding the TUI runners need (pi lesson: resolvePiBindings exists
// because pi names transcripts after cwd+timestamp; the bridge names
// them after the agent row).
//
// Session discovery rides the shared loadRunnerSessionMap("brisar-bridge")
// query; the transcript's session header backfills agents.session_id the
// same hookless way PiSource does, but from a path that cannot be
// ambiguous. Assistant text entries become the only conversation payload;
// an optional usage block rides the assistant line into the existing cost
// capture (captureAndStripUsage) unmodified.

// bridgeTranscriptRoot resolves the transcript root: BRISAR_TRANSCRIPT_DIR
// rebases the store; default ~/.brisar-bridge/transcripts (the bridge's
// DefaultTranscriptDir).
func bridgeTranscriptRoot() string {
	if dir := os.Getenv("BRISAR_TRANSCRIPT_DIR"); dir != "" {
		return expandBridgeRoot(dir)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".brisar-bridge", "transcripts")
}

// expandBridgeRoot expands a leading ~ (the bridge's expandHome twin).
func expandBridgeRoot(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// bridgeSessionHeader is the first line of a bridge transcript — one per
// pane epoch (the bridge rotates the live file to .prev.jsonl on boot).
type bridgeSessionHeader struct {
	Type      string `json:"type"` // "session"
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
	TenantID  string `json:"tenant_id,omitempty"`
	Timestamp string `json:"timestamp"`
}

// bridgeMessage is one synthetic message line.
type bridgeMessage struct {
	Type      string       `json:"type"` // "message"
	Seq       int64        `json:"seq"`
	Role      string       `json:"role"` // system | user | assistant
	Text      string       `json:"text"`
	Model     string       `json:"model,omitempty"`
	Usage     *bridgeUsage `json:"usage,omitempty"`
	Error     bool         `json:"error,omitempty"`
	BrainMS   int64        `json:"brain_ms,omitempty"`
	Timestamp string       `json:"timestamp"`
}

type bridgeUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// BridgeSource polls brisar-bridge transcripts.
type BridgeSource struct {
	config         *config.Config
	pool           *pgxpool.Pool
	appState       *state.State
	monitorState   *state.MonitorState
	root           string // transcript root (overridable in tests)
	lastSessionMap map[string]state.SessionMapEntry
}

// NewBridgeSource creates the source wired to the daemon config/pool.
func NewBridgeSource(cfg *config.Config, pool *pgxpool.Pool, st *state.State, ms *state.MonitorState) *BridgeSource {
	return &BridgeSource{
		config:         cfg,
		pool:           pool,
		appState:       st,
		monitorState:   ms,
		root:           bridgeTranscriptRoot(),
		lastSessionMap: make(map[string]state.SessionMapEntry),
	}
}

func (s *BridgeSource) Name() string { return "brisar-bridge" }

// DiscoverSessions reports every live brisar-bridge agent whose
// transcript exists. Windows whose runner mapping disagrees are skipped —
// the monitor's own poll loop enforces the same predicate; here it only
// trims work.
func (s *BridgeSource) DiscoverSessions() []ActiveSession {
	var sm map[string]state.SessionMapEntry
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if s.pool != nil {
		loaded, err := loadRunnerSessionMap(ctx, s.pool, "brisar-bridge")
		if err != nil {
			log.Printf("brisar-bridge source: session discovery: %v", err)
			return nil
		}
		sm = loaded
	} else {
		sm = map[string]state.SessionMapEntry{}
	}

	// Clean up stale sessions (agent stopped / window gone).
	for key := range s.lastSessionMap {
		if _, ok := sm[key]; !ok {
			s.monitorState.RemoveSession(key)
		}
	}

	var sessions []ActiveSession
	for key, entry := range sm {
		windowID := windowIDFromSessionKey(key)
		if windowID == "" {
			continue
		}
		if s.appState.GetWindowRunner(windowID) != "brisar-bridge" {
			continue
		}
		path := s.transcriptPath(entry)
		if path == "" {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			// The bridge creates the transcript lazily on the first turn;
			// a pane that has not served yet is simply not discovered.
			continue
		}
		s.ensureBinding(ctx, key, entry, path)
		sessions = append(sessions, ActiveSession{Key: key, WindowID: windowID})
	}
	s.lastSessionMap = sm
	return sessions
}

// transcriptPath binds the live transcript for a session-map entry:
// <root>/<agents.id>.jsonl (the spawner writes window_name = agents.id).
func (s *BridgeSource) transcriptPath(entry state.SessionMapEntry) string {
	if entry.WindowName == "" {
		return ""
	}
	return filepath.Join(s.root, entry.WindowName+".jsonl")
}

// bridgeEpochSlack mirrors piBindingSlack: filename/header clocks and the
// DB clock may drift slightly across a pane boot.
const bridgeEpochSlack = 90 * time.Second

// readBridgeHeader parses a transcript's first line into its session
// header. Zero-value header when the file is missing or malformed.
func readBridgeHeader(path string) bridgeSessionHeader {
	var h bridgeSessionHeader
	f, err := os.Open(path)
	if err != nil {
		return h
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if sc.Scan() {
		_ = json.Unmarshal(sc.Bytes(), &h)
	}
	return h
}

// ensureBinding backfills agents.session_id from the transcript header and
// seeds the tracked offset on first sight. Seeding rule (same shape as
// pi's): a transcript of the pane's own epoch (header timestamp within
// slack of the pane start) seeds at 0 so a first turn that completed
// before discovery still relays; an older transcript (should not exist —
// the bridge rotates per epoch) seeds at current size so backlog cannot
// relay as fresh.
func (s *BridgeSource) ensureBinding(ctx context.Context, key string, entry state.SessionMapEntry, path string) {
	h := readBridgeHeader(path)
	if h.Type != "session" || h.SessionID == "" {
		return
	}
	if entry.SessionID != h.SessionID && s.pool != nil {
		if _, err := s.pool.Exec(ctx, `
			UPDATE agents SET session_id=$1, last_seen=NOW()
			WHERE tmux_session=$2 AND tmux_window=$3
		`, h.SessionID, strings.SplitN(key, ":", 2)[0], strings.SplitN(key, ":", 2)[1]); err != nil {
			log.Printf("brisar-bridge: persist session_id: %v", err)
		}
		entry.SessionID = h.SessionID
		s.lastSessionMap[key] = entry
	}
	if _, tracked := s.monitorState.GetTracked(key); tracked {
		return
	}
	off := int64(0)
	if fi, err := os.Stat(path); err == nil {
		off = fi.Size()
	}
	if start := time.UnixMilli(entry.WindowCreatedAt); !start.IsZero() {
		if ts, err := time.Parse(time.RFC3339Nano, h.Timestamp); err == nil && ts.Before(start.Add(-bridgeEpochSlack)) {
			log.Printf("brisar-bridge: %s transcript predates pane start; seeding at size", key)
		} else {
			off = 0
		}
	}
	s.monitorState.UpdateOffset(key, h.SessionID, path, off)
}

// parseBridgeLine converts one transcript line into zero or more
// ParsedEntries. Session headers and system entries are metadata (the
// audit trail keeps them; nothing upstream displays them). User entries
// echo the prompt — they never reach the outbox sink, so the drive text
// cannot loop back as an outbox row. Assistant entries carry the reply;
// one with a usage block additionally emits the synthetic usage entry the
// cost capture consumes (emitted first, mirroring ParseEntries order).
func parseBridgeLine(line []byte) []ParsedEntry {
	var m bridgeMessage
	if err := json.Unmarshal(line, &m); err != nil || m.Type != "message" {
		return nil
	}
	ts, _ := time.Parse(time.RFC3339Nano, m.Timestamp)
	id := m.Timestamp + ":" + fmt.Sprintf("%d", m.Seq)
	switch m.Role {
	case "assistant":
		var out []ParsedEntry
		if m.Usage != nil && (m.Usage.InputTokens > 0 || m.Usage.OutputTokens > 0) {
			out = append(out, ParsedEntry{
				Role:        "assistant",
				ContentType: "usage",
				MessageID:   id,
				Usage: &UsageData{
					Model:        firstNonZero(m.Model, "brisar-brain"),
					InputTokens:  m.Usage.InputTokens,
					OutputTokens: m.Usage.OutputTokens,
					Timestamp:    ts,
				},
			})
		}
		text := strings.TrimSpace(m.Text)
		if text != "" {
			out = append(out, ParsedEntry{
				Role:        "assistant",
				ContentType: "text",
				MessageID:   id,
				Text:        text,
				IsError:     m.Error,
				Timestamp:   ts,
			})
		}
		return out
	case "user":
		text := strings.TrimSpace(m.Text)
		if text == "" {
			return nil
		}
		return []ParsedEntry{{
			Role:        "user",
			ContentType: "text",
			MessageID:   id,
			Text:        text,
			Timestamp:   ts,
		}}
	default: // system and anything unknown: audit-only
		return nil
	}
}

func firstNonZero(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *BridgeSource) ReadNewEntries(session ActiveSession, lastOffset int64) ([]ParsedEntry, int64, error) {
	entry, ok := s.lastSessionMap[session.Key]
	if !ok {
		return nil, lastOffset, nil
	}
	path := s.transcriptPath(entry)
	if path == "" {
		return nil, lastOffset, nil
	}

	info, err := os.Stat(path)
	if err != nil {
		return nil, lastOffset, nil
	}
	offset := lastOffset
	if offset > info.Size() {
		offset = 0 // rotated / truncated between polls
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, lastOffset, nil
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, 0); err != nil {
			return nil, lastOffset, nil
		}
	}

	var entries []ParsedEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	var bytesRead int64
	var lastLineLen int
	var lastLineYielded bool
	var entriesBeforeLastLine int
	for scanner.Scan() {
		line := scanner.Bytes()
		lastLineLen = len(line)
		bytesRead += int64(len(line)) + 1
		entriesBeforeLastLine = len(entries)
		parsed := parseBridgeLine(line)
		if len(parsed) > 0 {
			entries = append(entries, parsed...)
			lastLineYielded = true
		} else {
			lastLineYielded = false
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("brisar-bridge: JSONL read error for %s at %d: %v (not advancing offset)", path, offset, err)
		return nil, lastOffset, nil
	}

	newOffset := offset + bytesRead
	// Mid-append hold-back (pi/VM semantics): the bridge writes a line in
	// a single Write including the newline, but a torn tail must be
	// re-read whole rather than resumed mid-line. The last line can yield
	// more than one entry (usage + text), so hold-back truncates to the
	// pre-line snapshot instead of popping a single entry — otherwise the
	// surviving entries are re-emitted on the next poll and CaptureTurn
	// (a plain INSERT) double-counts the turn's tokens/cost.
	if bytesRead > 0 && !endsWithNewline(f, newOffset) && lastLineLen > 0 {
		newOffset -= int64(lastLineLen) + 1
		if lastLineYielded {
			entries = entries[:entriesBeforeLastLine]
		}
	}
	if newOffset == lastOffset {
		return nil, lastOffset, nil
	}
	s.monitorState.UpdateOffset(session.Key, entry.SessionID, path, newOffset)
	return entries, newOffset, nil
}

// TailTurnEnd implements TurnEndInspector for the bridge transcript: the
// last complete message line is an assistant entry ⇒ the turn closed.
// Metadata lines (session header rotation markers) are skipped walking
// backwards, pi-style. The seq is the dedup key.
func (s *BridgeSource) TailTurnEnd(session ActiveSession) (string, time.Time, bool) {
	entry, ok := s.lastSessionMap[session.Key]
	if !ok {
		return "", time.Time{}, false
	}
	path := s.transcriptPath(entry)
	if path == "" {
		return "", time.Time{}, false
	}
	return bridgeTailTurnEnd(path)
}

// bridgeTailTurnEnd scans the transcript tail backwards for the last
// complete message line.
func bridgeTailTurnEnd(path string) (string, time.Time, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", time.Time{}, false
	}
	defer f.Close()

	const tailSize = 64 << 10
	fi, err := f.Stat()
	if err != nil {
		return "", time.Time{}, false
	}
	size := fi.Size()
	if size > tailSize {
		size = tailSize
	}
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, fi.Size()-int64(len(buf)))
	if err != nil && n == 0 {
		return "", time.Time{}, false
	}
	buf = buf[:n]

	if i := lastNL(buf); i >= 0 {
		buf = buf[:i] // drop trailing partial line
	} else {
		return "", time.Time{}, false
	}
	for len(buf) > 0 {
		start := lastNL(buf) + 1
		line := buf[start:]
		buf = buf[:start]
		if start > 0 {
			buf = buf[:start-1]
		}
		var m bridgeMessage
		if err := json.Unmarshal(line, &m); err != nil || m.Type != "message" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, m.Timestamp)
		if m.Role == "assistant" {
			id := fmt.Sprintf("%d", m.Seq)
			if ts := m.Timestamp; ts != "" {
				id = ts + ":" + id // stable across .prev re-serves
			}
			return id, at, true
		}
		return "", time.Time{}, false // user line trailing = turn still open
	}
	return "", time.Time{}, false
}

// lastNL returns the index of the last newline byte, or -1.
func lastNL(b []byte) int {
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] == '\n' {
			return i
		}
	}
	return -1
}

// ExtractStatusLine and IsInteractiveUI: the bridge pane is plain REPL
// text — no chrome to parse (empty profile, never matches).
func (s *BridgeSource) ExtractStatusLine(paneText string) (string, bool) {
	return ExtractStatusLineFor(paneText, MonitorProfile{})
}

func (s *BridgeSource) IsInteractiveUI(paneText string) bool {
	return IsInteractiveUIFor(paneText, MonitorProfile{})
}
