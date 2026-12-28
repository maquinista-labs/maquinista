package monitor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/state"
)

// stubConnErrorSource is a TranscriptSource exposing only the MAQ-357 tail
// inspector; the DB/attribution path stays the real one.
type stubConnErrorSource struct {
	TranscriptSource
	count  int
	lastID string
	at     time.Time
}

func (stubConnErrorSource) Name() string { return "stub-conn" }
func (s stubConnErrorSource) TailConnectionErrors(ActiveSession) (int, string, time.Time) {
	return s.count, s.lastID, s.at
}

// errLine is one pi assistant entry with the observed MAQ-357 shape:
// stopReason "error", errorMessage "Connection error.", content empty.
func errLine(id string, at time.Time) string {
	return agentErrLine(id, at, "Connection error.")
}

// agentErrLine is the same terminal shape with any error message (MAQ-447):
// a 429 quota failure, provider rejection, or empty message.
func agentErrLine(id string, at time.Time, message string) string {
	return `{"type":"message","id":"` + id + `","parentId":"p","timestamp":"` + teRFC(at) +
		`","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"` + message + `","usage":{"inputTokens":0,"outputTokens":0}}}`
}

// stubAgentErrorSource exposes the MAQ-447 generic inspector.
type stubAgentErrorSource struct {
	TranscriptSource
	count         int
	lastID        string
	at            time.Time
	message       string
	allConnection bool
}

func (stubAgentErrorSource) Name() string { return "stub-agent-error" }
func (s stubAgentErrorSource) TailAgentErrors(ActiveSession) (int, string, time.Time, string, bool) {
	return s.count, s.lastID, s.at, s.message, s.allConnection
}

func okLine(id string, at time.Time) string {
	return `{"type":"message","id":"` + id + `","parentId":"p","timestamp":"` + teRFC(at) +
		`","message":{"role":"assistant","content":[{"type":"text","text":"recovered"}],"stopReason":"stop"}}`
}

func userLine(id string, at time.Time) string {
	return `{"type":"message","id":"` + id + `","parentId":"p","timestamp":"` + teRFC(at) +
		`","message":{"role":"user","content":[{"type":"text","text":"continue"}]}}`
}

func TestPiTailConnectionErrors_CountsConsecutiveRun(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	body := strings.Join([]string{
		`{"type":"session","version":3,"id":"s","cwd":"/work"}`,
		userLine("m1", now.Add(-40*time.Second)),
		errLine("m2", now.Add(-30*time.Second)),
		`{"type":"model_change","id":"d1","parentId":"m2","timestamp":"t"}`,
		errLine("m3", now.Add(-20*time.Second)),
		errLine("m4", now.Add(-10*time.Second)),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	count, lastID, at := piTailConnectionErrors(path)
	if count != 3 {
		t.Fatalf("count = %d, want 3 consecutive errors (metadata skipped)", count)
	}
	if lastID != "m4" {
		t.Fatalf("lastID = %q, want m4", lastID)
	}
	if at.IsZero() || time.Since(at) > time.Minute {
		t.Fatalf("last timestamp = %v, want the m4 entry time", at)
	}

	// A successful assistant message closes the run: next poll sees zero.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(okLine("m5", now) + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if count, _, _ := piTailConnectionErrors(path); count != 0 {
		t.Fatalf("count after recovery = %d, want 0 (run reset)", count)
	}
}

func TestVMSource_TailConnectionErrors(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	writeMirror(t, dir, "vm-conn", []string{
		`{"type":"session","version":3,"id":"s1","cwd":"/work"}`,
		errLine("e1", now.Add(-20*time.Second)),
		errLine("e2", now.Add(-10*time.Second)),
	}, true)

	vms := NewVMSource(dir, state.NewMonitorState())
	count, lastID, _ := vms.TailConnectionErrors(ActiveSession{Key: "vm:vm-conn", WindowID: "vm-conn"})
	if count != 2 || lastID != "e2" {
		t.Fatalf("TailConnectionErrors = (%d, %q), want (2, e2)", count, lastID)
	}
}

func TestDetectConnectionErrors_FiresOncePerRun(t *testing.T) {
	pool := migratedPool(t)
	seedTurnEndTask(t, pool, "task-conn-1")
	seedTurnEndAgent(t, pool, "fix-conn-1", "@conn1", "fixer", "task-conn-1", "running")
	m := newTurnEndMonitor(pool)
	sess := ActiveSession{Key: "vm:fix-conn-1", WindowID: "@conn1"}
	fresh := time.Now().Add(-10 * time.Millisecond)
	src := stubConnErrorSource{count: 3, lastID: "e3", at: fresh}

	out := captureLog(t, func() { m.detectConnectionErrors(src, sess) })
	for _, want := range []string{"LLM connection-error run detected", "window=@conn1", "agent=fix-conn-1", "task=task-conn-1", "count=3", "last=e3"} {
		if !strings.Contains(out, want) {
			t.Errorf("journal missing %q; got: %s", want, out)
		}
	}

	var journal, outbox int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM task_context
		WHERE task_id='task-conn-1' AND content LIKE 'connection-error:%'`).Scan(&journal); err != nil {
		t.Fatalf("count journal: %v", err)
	}
	if journal != 1 {
		t.Fatalf("task_context connection-error rows = %d, want 1", journal)
	}
	var cause string
	if err := pool.QueryRow(context.Background(), `
		SELECT cause FROM task_context
		WHERE task_id='task-conn-1' AND content LIKE 'connection-error:%'`).Scan(&cause); err != nil {
		t.Fatalf("read journal cause: %v", err)
	}
	if cause != "egress_loss" {
		t.Fatalf("connection-error cause = %q, want egress_loss (MAQ-427 hand-off)", cause)
	}
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_outbox WHERE agent_id='pipeline' AND content->>'text' LIKE '%Connection error%'`).Scan(&outbox); err != nil {
		t.Fatalf("count pipeline outbox: %v", err)
	}
	if outbox != 1 {
		t.Fatalf("pipeline warning rows = %d, want 1 (early outbox signal)", outbox)
	}

	// Same continuous run, still growing: no second alert.
	out = captureLog(t, func() {
		m.detectConnectionErrors(stubConnErrorSource{count: 8, lastID: "e8", at: time.Now()}, sess)
	})
	if strings.Contains(out, "LLM connection-error run detected") {
		t.Fatalf("duplicate alert inside the same run: %s", out)
	}

	// Recovery clears the episode; a new run fires again.
	m.detectConnectionErrors(stubConnErrorSource{count: 0}, sess)
	out = captureLog(t, func() {
		m.detectConnectionErrors(stubConnErrorSource{count: 3, lastID: "n3", at: time.Now()}, sess)
	})
	if !strings.Contains(out, "LLM connection-error run detected") {
		t.Fatalf("new run after recovery did not fire: %s", out)
	}
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM task_context
		WHERE task_id='task-conn-1' AND content LIKE 'connection-error:%'`).Scan(&journal); err != nil {
		t.Fatalf("count journal again: %v", err)
	}
	if journal != 2 {
		t.Fatalf("task_context connection-error rows = %d, want 2 (one per episode)", journal)
	}
}

func TestDetectConnectionErrors_BelowThresholdAndStaleAreSilent(t *testing.T) {
	pool := migratedPool(t)
	seedTurnEndTask(t, pool, "task-conn-2")
	seedTurnEndAgent(t, pool, "fix-conn-2", "@conn2", "fixer", "task-conn-2", "running")
	m := newTurnEndMonitor(pool)
	sess := ActiveSession{Key: "vm:fix-conn-2", WindowID: "@conn2"}

	if out := captureLog(t, func() {
		m.detectConnectionErrors(stubConnErrorSource{count: 2, lastID: "e2", at: time.Now()}, sess)
	}); strings.Contains(out, "LLM connection-error run detected") {
		t.Fatalf("fired below threshold: %s", out)
	}

	// Backlog replay: three old error entries are not a live outage.
	if out := captureLog(t, func() {
		m.detectConnectionErrors(stubConnErrorSource{count: 3, lastID: "old", at: time.Now().Add(-time.Hour)}, sess)
	}); strings.Contains(out, "LLM connection-error run detected") {
		t.Fatalf("fired on stale backlog: %s", out)
	}
}

// TestPiTailAgentErrors_CountsNonConnectionRun pins the MAQ-447 broadening:
// a run of terminal 429/provider errors is a terminal error run even though
// it is not an egress (connection) loss. The connection-only helper stays
// silent for it so the ledger keeps the two classes distinct.
func TestPiTailAgentErrors_CountsNonConnectionRun(t *testing.T) {
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	body := strings.Join([]string{
		`{"type":"session","version":3,"id":"s","cwd":"/work"}`,
		userLine("m1", now.Add(-40*time.Second)),
		agentErrLine("m2", now.Add(-30*time.Second), "429 Rate limit exceeded: free-models-per-day-high-balance"),
		`{"type":"model_change","id":"d1","parentId":"m2","timestamp":"t"}`,
		agentErrLine("m3", now.Add(-20*time.Second), "429 Rate limit exceeded: free-models-per-day-high-balance"),
		agentErrLine("m4", now.Add(-10*time.Second), "Provider returned an empty response"),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	count, lastID, at, message, allConnection := piTailAgentErrors(path)
	if count != 3 || lastID != "m4" || allConnection {
		t.Fatalf("piTailAgentErrors = (%d, %q, %q, %v), want (3, m4, non-connection, false)",
			count, lastID, message, allConnection)
	}
	if !strings.Contains(message, "empty response") {
		t.Fatalf("last error message = %q, want the newest terminal error", message)
	}
	if at.IsZero() || time.Since(at) > time.Minute {
		t.Fatalf("last timestamp = %v, want the m4 entry time", at)
	}
	if count, _, _ := piTailConnectionErrors(path); count != 0 {
		t.Fatalf("connection-only count = %d, want 0 (a 429 is not an egress loss)", count)
	}

	// A successful assistant message closes the run.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(okLine("m5", now) + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if count, _, _, _, _ := piTailAgentErrors(path); count != 0 {
		t.Fatalf("count after recovery = %d, want 0 (run reset)", count)
	}
}

// TestDetectAgentErrors_NonConnectionUsesLLMErrorCause pins the pipeline
// hand-off: a generic terminal-error run writes cause=llm_error (never
// egress_loss), one observation + notification per run, before the freeze.
func TestDetectAgentErrors_NonConnectionUsesLLMErrorCause(t *testing.T) {
	pool := migratedPool(t)
	seedTurnEndTask(t, pool, "task-llm-1")
	seedTurnEndAgent(t, pool, "fix-llm-1", "@llm1", "fixer", "task-llm-1", "running")
	m := newTurnEndMonitor(pool)
	sess := ActiveSession{Key: "vm:fix-llm-1", WindowID: "@llm1"}
	src := stubAgentErrorSource{
		count: 3, lastID: "e3", at: time.Now().Add(-10 * time.Millisecond),
		message: "429 Rate limit exceeded", allConnection: false,
	}

	out := captureLog(t, func() { m.detectAgentErrors(src, sess) })
	for _, want := range []string{"LLM terminal-error run detected", "window=@llm1", "agent=fix-llm-1", "task=task-llm-1", "count=3", "429 Rate limit exceeded"} {
		if !strings.Contains(out, want) {
			t.Errorf("journal missing %q; got: %s", want, out)
		}
	}

	var journal int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM task_context
		WHERE task_id='task-llm-1' AND content LIKE 'agent-error:%' AND cause='llm_error'`).Scan(&journal); err != nil {
		t.Fatalf("count journal: %v", err)
	}
	if journal != 1 {
		t.Fatalf("task_context llm_error rows = %d, want 1", journal)
	}
	var outbox int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_outbox WHERE agent_id='pipeline' AND content->>'text' LIKE '%LLM error%'`).Scan(&outbox); err != nil {
		t.Fatalf("count pipeline outbox: %v", err)
	}
	if outbox != 1 {
		t.Fatalf("pipeline LLM-error notification rows = %d, want 1", outbox)
	}

	// Same continuous run: no second alert. Recovery opens a fresh episode.
	out = captureLog(t, func() {
		m.detectAgentErrors(stubAgentErrorSource{count: 9, lastID: "e9", at: time.Now(), message: "429", allConnection: false}, sess)
	})
	if strings.Contains(out, "LLM terminal-error run detected") {
		t.Fatalf("duplicate alert inside the same run: %s", out)
	}
	m.detectAgentErrors(stubAgentErrorSource{count: 0}, sess)
	out = captureLog(t, func() {
		m.detectAgentErrors(stubAgentErrorSource{count: 3, lastID: "n3", at: time.Now(), message: "429", allConnection: false}, sess)
	})
	if !strings.Contains(out, "LLM terminal-error run detected") {
		t.Fatalf("new run after recovery did not fire: %s", out)
	}
}

// TestDetectAgentErrors_SurfacesTurnErrorBubbleWithoutOutbox pins MAQ-517:
// a single terminal error (even a connection error below the N-consecutive
// pipeline threshold) emits a dashboard bubble naming the error, while the
// agent_outbox stays untouched so the watchdog contract is unchanged.
func TestDetectAgentErrors_SurfacesTurnErrorBubbleWithoutOutbox(t *testing.T) {
	pool := migratedPool(t)
	seedTurnEndTask(t, pool, "task-bubble-1")
	seedTurnEndAgent(t, pool, "fix-bubble-1", "@bubble1", "fixer", "task-bubble-1", "running")

	outbox := NewOutboxSink(pool, nil)
	tool := NewToolEventSink(pool)
	sink := NewMultiSink()
	sink.Add(outbox)
	sink.Add(tool)
	m := newTurnEndMonitor(pool)
	m.sink = sink

	done := make(chan []map[string]any, 1)
	go func() { done <- collectNotifications(t, tool, 1, 5*time.Second) }()
	time.Sleep(50 * time.Millisecond) // let LISTEN attach before the notify

	sess := ActiveSession{Key: "vm:fix-bubble-1", WindowID: "@bubble1"}
	message := "Connection reset by peer"
	src := stubAgentErrorSource{
		count: 1, lastID: "e-bubble-1", at: time.Now().Add(-10 * time.Millisecond),
		message: message, allConnection: true,
	}
	out := captureLog(t, func() { m.detectAgentErrors(src, sess) })
	for _, want := range []string{"turn-error bubble", "agent=fix-bubble-1", "e-bubble-1", message} {
		if !strings.Contains(out, want) {
			t.Errorf("bubble log missing %q; got: %s", want, out)
		}
	}

	notifs := <-done
	if len(notifs) != 1 {
		t.Fatalf("got %d notifications, want 1 turn-error bubble", len(notifs))
	}
	if notifs[0]["type"] != "turn_error" {
		t.Errorf("type = %v, want turn_error", notifs[0]["type"])
	}
	if got, _ := notifs[0]["message"].(string); !strings.Contains(got, message) {
		t.Errorf("bubble message = %q, want it to contain %q", got, message)
	}
	if notifs[0]["agent_id"] != "fix-bubble-1" {
		t.Errorf("agent_id = %v, want fix-bubble-1", notifs[0]["agent_id"])
	}

	// The event reached OutboxSink too, but its formatter drops turn errors.
	m.sink.FlushSession(sess.WindowID)
	var targetOutbox int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM agent_outbox WHERE agent_id='fix-bubble-1'`).Scan(&targetOutbox); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if targetOutbox != 0 {
		t.Fatalf("agent_outbox rows = %d, want 0 (watchdog semantics unchanged)", targetOutbox)
	}

	// Same error entry on the next poll is deduped: no duplicate bubble.
	out = captureLog(t, func() { m.detectAgentErrors(src, sess) })
	if strings.Contains(out, "turn-error bubble") {
		t.Fatalf("duplicate bubble for the same error entry: %s", out)
	}
}
