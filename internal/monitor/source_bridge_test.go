package monitor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// migratedPool mirrors cost_test.go: container + fresh migrations.
func bridgeMigratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	return pool
}

// --- line parsing ---

func bridgeLine(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseBridgeLine_SystemIsMetadata(t *testing.T) {
	if got := parseBridgeLine(bridgeLine(t, bridgeMessage{Type: "message", Seq: 1, Role: "system", Text: "persona"})); got != nil {
		t.Errorf("system entries are audit-only, got %v", got)
	}
	if got := parseBridgeLine(bridgeLine(t, bridgeSessionHeader{Type: "session", SessionID: "s"})); got != nil {
		t.Errorf("session headers are metadata, got %v", got)
	}
	if got := parseBridgeLine([]byte(`{not json`)); got != nil {
		t.Errorf("garbage must parse to nil, got %v", got)
	}
}

func TestParseBridgeLine_User(t *testing.T) {
	got := parseBridgeLine(bridgeLine(t, bridgeMessage{Type: "message", Seq: 2, Role: "user", Text: "  oi  ", Timestamp: "2026-12-06T20:00:00Z"}))
	if len(got) != 1 {
		t.Fatalf("entries = %d", len(got))
	}
	pe := got[0]
	if pe.Role != "user" || pe.ContentType != "text" || pe.Text != "oi" {
		t.Errorf("entry = %+v", pe)
	}
	if pe.Timestamp.IsZero() {
		t.Error("timestamp must ride through (staleness gate)")
	}
}

func TestParseBridgeLine_AssistantWithUsage(t *testing.T) {
	got := parseBridgeLine(bridgeLine(t, bridgeMessage{
		Type: "message", Seq: 3, Role: "assistant", Text: "reply", Model: "brisar-x",
		Usage: &bridgeUsage{InputTokens: 10, OutputTokens: 4}, Timestamp: "2026-12-06T20:00:01Z",
	}))
	if len(got) != 2 {
		t.Fatalf("entries = %d, want usage + text", len(got))
	}
	if got[0].ContentType != "usage" || got[0].Usage.Model != "brisar-x" || got[0].Usage.InputTokens != 10 {
		t.Errorf("usage entry = %+v", got[0])
	}
	if got[1].ContentType != "text" || got[1].Text != "reply" {
		t.Errorf("text entry = %+v", got[1])
	}
}

func TestParseBridgeLine_AssistantError(t *testing.T) {
	got := parseBridgeLine(bridgeLine(t, bridgeMessage{Type: "message", Seq: 4, Role: "assistant", Text: "[brisar-bridge] brain call failed: x", Error: true}))
	if len(got) != 1 || !got[0].IsError {
		t.Errorf("refusal entry = %+v, want IsError", got)
	}
}

func TestParseBridgeLine_EmptyAssistantText(t *testing.T) {
	if got := parseBridgeLine(bridgeLine(t, bridgeMessage{Type: "message", Seq: 5, Role: "assistant", Text: "  "})); got != nil {
		t.Errorf("empty text must not emit, got %v", got)
	}
}

// --- fixture source ---

func newBridgeFixture(t *testing.T) (*BridgeSource, string, string) {
	t.Helper()
	dir := t.TempDir()
	src := NewBridgeSource(nil, nil, state.NewState(), state.NewMonitorState())
	src.root = dir
	key := "maquinista:@42"
	src.lastSessionMap[key] = state.SessionMapEntry{
		SessionID:  "",
		CWD:        "/tmp",
		WindowName: "brisar-agent-1",
	}
	return src, key, filepath.Join(dir, "brisar-agent-1.jsonl")
}

func writeBridgeTurn(t *testing.T, path, prompt, reply string, seq int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, m := range []bridgeMessage{
		{Type: "message", Seq: seq, Role: "system", Text: "sys", Timestamp: now},
		{Type: "message", Seq: seq + 1, Role: "user", Text: prompt, Timestamp: now},
		{Type: "message", Seq: seq + 2, Role: "assistant", Text: reply, Timestamp: now},
	} {
		b, _ := json.Marshal(m)
		f.Write(append(b, '\n'))
	}
}

func TestBridgeSource_ReadNewEntries(t *testing.T) {
	src, key, path := newBridgeFixture(t)
	writeBridgeTurn(t, path, "pergunta 1", "resposta 1", 1)

	sess := ActiveSession{Key: key, WindowID: "@42"}
	parsed, off, err := src.ReadNewEntries(sess, 0)
	if err != nil {
		t.Fatalf("ReadNewEntries: %v", err)
	}
	// system is skipped: user + assistant only.
	if len(parsed) != 2 || parsed[0].Text != "pergunta 1" || parsed[1].Text != "resposta 1" {
		t.Errorf("parsed = %+v", parsed)
	}
	if off == 0 {
		t.Error("offset must advance")
	}

	// No growth: no re-emission (offset is self-tracked).
	parsed, _, err = src.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 0 {
		t.Errorf("re-read at same offset emitted %v", parsed)
	}

	// A second turn appends; only the delta is parsed.
	writeBridgeTurn(t, path, "pergunta 2", "resposta 2", 4)
	parsed, _, err = src.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 || parsed[0].Text != "pergunta 2" {
		t.Errorf("delta = %+v", parsed)
	}
}

func TestBridgeSource_TruncationResets(t *testing.T) {
	src, key, path := newBridgeFixture(t)
	writeBridgeTurn(t, path, "p", "r", 1)
	sess := ActiveSession{Key: key, WindowID: "@42"}
	_, off, _ := src.ReadNewEntries(sess, 0)

	// Rewrite the file smaller (rotation glitch / manual truncate).
	if err := os.WriteFile(path, []byte("{\"type\":\"session\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	parsed, _, err := src.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 0 {
		t.Errorf("after truncation parsed = %v", parsed)
	}
}

// Torn-tail hold-back with a multi-entry line: an assistant line carrying
// a usage block yields TWO entries (usage + text). When its trailing
// newline has not landed yet, hold-back must drop BOTH — the offset rolls
// back to the line start, so any survivor is re-emitted on the next poll
// and CaptureTurn (plain INSERT, no dedup) double-counts tokens/cost.
func TestBridgeSource_TornTailDropsAllEntriesOfLine(t *testing.T) {
	src, key, path := newBridgeFixture(t)
	sess := ActiveSession{Key: key, WindowID: "@42"}

	// Header + user line complete; assistant line torn (no trailing \n).
	now := time.Now().UTC().Format(time.RFC3339Nano)
	header, _ := json.Marshal(bridgeSessionHeader{Type: "session", SessionID: "s", Timestamp: now})
	user, _ := json.Marshal(bridgeMessage{Type: "message", Seq: 1, Role: "user", Text: "pergunta", Timestamp: now})
	assistant, _ := json.Marshal(bridgeMessage{
		Type: "message", Seq: 2, Role: "assistant", Text: "resposta", Model: "brisar-x",
		Usage: &bridgeUsage{InputTokens: 10, OutputTokens: 4}, Timestamp: now,
	})
	buf := append(append(append([]byte{}, header...), '\n'), user...)
	buf = append(append(buf, '\n'), assistant...) // no trailing newline: torn tail
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}

	parsed, off, err := src.ReadNewEntries(sess, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 1 || parsed[0].ContentType != "text" || parsed[0].Text != "pergunta" {
		t.Fatalf("poll 1 must hold back every entry of the torn line, got %+v", parsed)
	}

	// The newline lands (the bridge's single Write completes).
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("\n")
	f.Close()

	parsed, off2, err := src.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 2 || parsed[0].ContentType != "usage" || parsed[1].ContentType != "text" {
		t.Fatalf("poll 2 must re-emit the completed line exactly once as [usage, text], got %+v", parsed)
	}
	if parsed[0].Usage.InputTokens != 10 || parsed[0].Usage.OutputTokens != 4 {
		t.Errorf("usage entry = %+v", parsed[0].Usage)
	}
	if off2 <= off {
		t.Errorf("offset must advance past the completed line: %d -> %d", off, off2)
	}

	// Settled: no further emission (usage counted once, not twice).
	parsed, _, err = src.ReadNewEntries(sess, off2)
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed) != 0 {
		t.Errorf("poll 3 must be empty, got %+v", parsed)
	}
}

// Epoch seeding: a transcript whose header predates the pane start seeds
// at current size (backlog must not relay); a same-epoch transcript seeds
// at 0.
func TestBridgeSource_EpochSeeding(t *testing.T) {
	dir := t.TempDir()
	src := NewBridgeSource(nil, nil, state.NewState(), state.NewMonitorState())
	src.root = dir

	stale := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	fresh := time.Now().UTC().Format(time.RFC3339Nano)

	path := filepath.Join(dir, "ag-old.jsonl")
	os.WriteFile(path, []byte(`{"type":"session","session_id":"old-1","agent_id":"ag-old","timestamp":"`+stale+`"}`+"\n"), 0o644)

	entry := state.SessionMapEntry{WindowName: "ag-old", WindowCreatedAt: time.Now().Add(-time.Minute).UnixMilli()}
	src.ensureBinding(context.Background(), "s:@1", entry, path)

	if tracked, ok := src.monitorState.GetTracked("s:@1"); !ok || tracked.LastByteOffset == 0 {
		t.Errorf("stale transcript must seed at size, got %+v (tracked=%v)", tracked, ok)
	}

	path2 := filepath.Join(dir, "ag-new.jsonl")
	os.WriteFile(path2, []byte(`{"type":"session","session_id":"new-1","agent_id":"ag-new","timestamp":"`+fresh+`"}`+"\n"), 0o644)
	entry2 := state.SessionMapEntry{WindowName: "ag-new", WindowCreatedAt: time.Now().UnixMilli()}
	src.ensureBinding(context.Background(), "s:@2", entry2, path2)

	if tracked, ok := src.monitorState.GetTracked("s:@2"); !ok || tracked.LastByteOffset != 0 {
		t.Errorf("same-epoch transcript must seed at 0, got %+v (tracked=%v)", tracked, ok)
	}
}

// TailTurnEnd: assistant trailing = close; user trailing = open.
func TestBridgeSource_TailTurnEnd(t *testing.T) {
	src, key, path := newBridgeFixture(t)
	writeBridgeTurn(t, path, "p", "r", 1)

	sess := ActiveSession{Key: key, WindowID: "@42"}
	id, at, ended := src.TailTurnEnd(sess)
	if !ended {
		t.Fatal("assistant-trailing tail must report a close")
	}
	if at.IsZero() || !strings.Contains(id, ":") {
		t.Errorf("close id=%q at=%v — need stable dedup key + timestamp", id, at)
	}

	// Append a user line (mid-turn, brain still thinking): tail opens.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	b, _ := json.Marshal(bridgeMessage{Type: "message", Seq: 4, Role: "user", Text: "next", Timestamp: time.Now().UTC().Format(time.RFC3339Nano)})
	f.Write(append(b, '\n'))
	f.Close()
	if _, _, ended := src.TailTurnEnd(sess); ended {
		t.Error("user-trailing tail must NOT report a close")
	}
}

// DiscoverSessions: pool nil → empty (no registry, nothing to tail); with
// a transcript missing, not discovered (lazy creation).
func TestBridgeSource_DiscoverSessions_NoPool(t *testing.T) {
	src := NewBridgeSource(nil, nil, state.NewState(), state.NewMonitorState())
	if got := src.DiscoverSessions(); len(got) != 0 {
		t.Errorf("sessions = %v, want empty", got)
	}
}

// --- DB-backed discovery (real Postgres) ---

func TestBridgeSource_DiscoverSessions_DB(t *testing.T) {
	pool := bridgeMigratedPool(t)
	defer pool.Close()

	ctx := context.Background()
	st := state.NewState()
	ms := state.NewMonitorState()

	// Mint a live brisar-bridge agent row with a transcript on disk.
	dir := t.TempDir()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, status, runner_type, cwd, window_name, started_at, last_seen)
		VALUES ('brisar-ag-1', 'maquinista', '@77', 'user', 'running', 'brisar-bridge', '/tmp', 'brisar-ag-1', NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`); err != nil {
		t.Fatal(err)
	}
	st.SetWindowRunner("@77", "brisar-bridge")

	src := NewBridgeSource(nil, pool, st, ms)
	src.root = dir

	// No transcript yet → not discovered (lazy creation rule).
	if got := src.DiscoverSessions(); len(got) != 0 {
		t.Fatalf("pre-transcript sessions = %v, want empty", got)
	}

	path := filepath.Join(dir, "brisar-ag-1.jsonl")
	os.WriteFile(path, []byte(`{"type":"session","session_id":"sess-77","agent_id":"brisar-ag-1","timestamp":"`+time.Now().UTC().Format(time.RFC3339Nano)+`"}`+"\n"), 0o644)

	sessions := src.DiscoverSessions()
	if len(sessions) != 1 || sessions[0].WindowID != "@77" {
		t.Fatalf("sessions = %+v", sessions)
	}

	// The header backfills agents.session_id (hookless path).
	var sid string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(session_id,'') FROM agents WHERE id='brisar-ag-1'`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	if sid != "sess-77" {
		t.Errorf("session_id = %q, want sess-77", sid)
	}
}

// The shared session-map query must pick up the brisar runner type.
func TestLoadRunnerSessionMap_Brisar(t *testing.T) {
	pool := bridgeMigratedPool(t)
	defer pool.Close()

	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, role, status, runner_type, cwd, window_name, started_at, last_seen)
		VALUES ('brisar-ag-2', 'maquinista', '@78', 'user', 'running', 'brisar-bridge', '/tmp', 'brisar-ag-2', NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`); err != nil {
		t.Fatal(err)
	}
	sm, err := loadRunnerSessionMap(ctx, pool, "brisar-bridge")
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := sm["maquinista:@78"]
	if !ok {
		t.Fatalf("session map = %v, want maquinista:@78", sm)
	}
	if entry.WindowName != "brisar-ag-2" {
		t.Errorf("WindowName = %q", entry.WindowName)
	}
}
