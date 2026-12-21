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
	return `{"type":"message","id":"` + id + `","parentId":"p","timestamp":"` + teRFC(at) +
		`","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"Connection error.","usage":{"inputTokens":0,"outputTokens":0}}}`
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
