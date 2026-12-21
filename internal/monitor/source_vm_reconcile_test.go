package monitor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// writeNamedMirror lays down one mirror file under the agent's transcript dir,
// with every line newline-terminated and an optional modification time (used
// to make rotation/newest-mirror ordering deterministic).
func writeNamedMirror(t *testing.T, dir, agentID, name string, lines []string, modTime time.Time) string {
	t.Helper()
	mdir := filepath.Join(dir, agentID, "transcript")
	if err := os.MkdirAll(mdir, 0o755); err != nil {
		t.Fatalf("mkdir mirror: %v", err)
	}
	p := filepath.Join(mdir, name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("write mirror: %v", err)
	}
	if !modTime.IsZero() {
		if err := os.Chtimes(p, modTime, modTime); err != nil {
			t.Fatalf("chtimes mirror: %v", err)
		}
	}
	return p
}

func TestCountDelimitedOccurrences(t *testing.T) {
	cases := []struct {
		haystack, needle string
		want             int
	}{
		{"resposta 1\n\nresposta 10", "resposta 1", 1},
		{"resposta 10", "resposta 1", 0},
		{"ok\n\nokay", "ok", 1},
		{"ok\n\nok", "ok", 2},
		{"prefix resposta 1", "resposta 1", 0},
		{"resposta 1\n\nsuffix", "resposta 1", 1},
	}
	for _, tc := range cases {
		if got := countDelimitedOccurrences(tc.haystack, tc.needle); got != tc.want {
			t.Errorf("countDelimitedOccurrences(%q, %q) = %d, want %d", tc.haystack, tc.needle, got, tc.want)
		}
	}
}

// TestVMSource_DefersWatermarkUntilCommit pins the persist-before-advance
// invariant: reading a mirror never moves the watermark; only the monitor's
// post-outbox CommitOffset does.
func TestVMSource_DefersWatermarkUntilCommit(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	user := `{"type":"message","id":"m1","parentId":null,"timestamp":"t","message":{"role":"user","content":[{"type":"text","text":"oi"}]}}`
	asst := `{"type":"message","id":"m2","parentId":"m1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"ola"}]}}`
	writeMirror(t, dir, "defer-agent", []string{header, user, asst}, true)

	ms := state.NewMonitorState()
	src := NewVMSource(dir, ms)
	sess := ActiveSession{Key: "vm:defer-agent", WindowID: "defer-agent"}

	entries, off, err := src.ReadNewEntries(sess, 0)
	if err != nil {
		t.Fatalf("ReadNewEntries: %v", err)
	}
	if len(entries) != 2 || off == 0 {
		t.Fatalf("entries=%d offset=%d, want a non-empty read", len(entries), off)
	}
	if tr, ok := ms.GetTracked(sess.Key); ok && tr.LastByteOffset != 0 {
		t.Fatalf("watermark advanced on read to %d, want unmoved", tr.LastByteOffset)
	}

	src.CommitOffset(sess, off)
	tr, ok := ms.GetTracked(sess.Key)
	if !ok || tr.LastByteOffset != off {
		t.Fatalf("tracked=%+v ok=%v, want committed offset %d", tr, ok, off)
	}
}

// TestVMSource_DiscoverIncludesStoppedMirror: the freshness TTL may not gate
// indexing. A stale mirror (VM stopped mid-turn) stays discovered so its
// history can be replayed.
func TestVMSource_DiscoverIncludesStoppedMirror(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	path := writeMirror(t, dir, "stopped-agent", []string{header}, true)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	src := NewVMSource(dir, state.NewMonitorState())
	sessions := src.DiscoverSessions()
	if len(sessions) != 1 || sessions[0].Key != "vm:stopped-agent" {
		t.Fatalf("sessions=%+v, want the stale mirror indexed", sessions)
	}
}

// TestReconcileVMHistory_ReplaysLostMirrorWithoutDuplicates is the MAQ-443
// regression: the monitor previously consumed a VM mirror to EOF, persisted
// nothing, and a restart had no bytes left to read. Reconciliation resets the
// watermark, the poll writes the full conversation, and a second poll (or any
// later replay) produces zero duplicates.
func TestReconcileVMHistory_ReplaysLostMirrorWithoutDuplicates(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	const agentID = "vm-lost-agent"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, runner_type, role)
		VALUES ($1, 's', $1, 'stopped', 'vm', 'implementor')
	`, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	lines := []string{
		header,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"t","message":{"role":"user","content":[{"type":"text","text":"pergunta 1"}]}}`,
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 1"}]}}`,
		`{"type":"message","id":"u2","parentId":"a1","timestamp":"t","message":{"role":"user","content":[{"type":"text","text":"pergunta 2"}]}}`,
		`{"type":"message","id":"a2","parentId":"u2","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 2"}]}}`,
		`{"type":"message","id":"a3","parentId":"a2","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 3"}]}}`,
	}
	path := writeMirror(t, dir, agentID, lines, true)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// The lost state: watermark at exact EOF, zero rows persisted.
	ms := state.NewMonitorState()
	ms.UpdateOffset("vm:"+agentID, "", path, fi.Size())

	if err := ReconcileVMHistory(ctx, pool, dir, ms); err != nil {
		t.Fatalf("ReconcileVMHistory: %v", err)
	}
	tr, _ := ms.GetTracked("vm:" + agentID)
	if tr.LastByteOffset != 0 {
		t.Fatalf("reconciled watermark=%d, want 0 to replay the lost mirror", tr.LastByteOffset)
	}

	st := state.NewState()
	st.SetPool(pool)
	sink := NewMultiSink()
	sink.Add(NewOutboxSink(pool, nil))
	cfg := &config.Config{MaquinistaDir: t.TempDir(), MonitorPollInterval: 0.01}
	mon := New(cfg, st, ms, sink, pool)
	mon.AddSource(NewVMSource(dir, ms))

	mon.poll() // replay the lost history

	var count int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_outbox WHERE agent_id=$1`, agentID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	// OutboxSink batches one poll's entries into a single outbox row.
	if count != 1 {
		t.Fatalf("outbox rows after replay = %d, want 1 batched row", count)
	}

	// A second pass (the daemon restarting again) must not duplicate anything.
	mon.poll()
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_outbox WHERE agent_id=$1`, agentID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("outbox rows after second poll = %d, want 1 (replay not idempotent)", count)
	}

	var ledger int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM monitor_persisted_messages WHERE source_key=$1`, "vm:"+agentID).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if ledger != 3 {
		t.Fatalf("ledger rows = %d, want one per assistant message", ledger)
	}

	tr, _ = ms.GetTracked("vm:" + agentID)
	if tr.LastByteOffset != fi.Size() {
		t.Fatalf("watermark after replay=%d, want persisted EOF %d", tr.LastByteOffset, fi.Size())
	}

	// The recovered history is visible as text, not just row count.
	text, err := existingOutboxText(ctx, pool, agentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"resposta 1", "resposta 2", "resposta 3"} {
		if !strings.Contains(text, want) {
			t.Errorf("recovered history missing %q: %s", want, text)
		}
	}
}

// TestReconcileVMHistory_PartialLegacyRowsAreAdopted covers the r2 case from
// MAQ-443: a restart persisted only a tail row, then consumed the mirror to
// EOF. Reconciliation drops that partial row and replays the whole mirror so
// the recovered history is chronological and each message appears once.
func TestReconcileVMHistory_PartialLegacyRowsAreAdopted(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	const agentID = "vm-partial-agent"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, runner_type, role)
		VALUES ($1, 's', $1, 'stopped', 'vm', 'fixer')
	`, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	dir := t.TempDir()
	lines := []string{
		`{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`,
		`{"type":"message","id":"a1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 1"}]}}`,
		`{"type":"message","id":"a2","parentId":"a1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 2"}]}}`,
		`{"type":"message","id":"a3","parentId":"a2","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 3"}]}}`,
		`{"type":"message","id":"a4","parentId":"a3","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 4"}]}}`,
	}
	path := writeMirror(t, dir, agentID, lines, true)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-ledger row: the only content that survived the old buggy restart.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_outbox (agent_id, content)
		VALUES ($1, $2)
	`, agentID, []byte(`{"type":"text","text":"resposta 2","role":"assistant"}`)); err != nil {
		t.Fatalf("seed legacy outbox: %v", err)
	}

	ms := state.NewMonitorState()
	ms.UpdateOffset("vm:"+agentID, "", path, fi.Size())
	if err := ReconcileVMHistory(ctx, pool, dir, ms); err != nil {
		t.Fatalf("ReconcileVMHistory: %v", err)
	}
	if tr, _ := ms.GetTracked("vm:" + agentID); tr.LastByteOffset != 0 {
		t.Fatalf("watermark=%d, want 0 after detecting the gap", tr.LastByteOffset)
	}

	st := state.NewState()
	st.SetPool(pool)
	sink := NewMultiSink()
	sink.Add(NewOutboxSink(pool, nil))
	cfg := &config.Config{MaquinistaDir: t.TempDir(), MonitorPollInterval: 0.01}
	mon := New(cfg, st, ms, sink, pool)
	mon.AddSource(NewVMSource(dir, ms))
	mon.poll()

	var count int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_outbox WHERE agent_id=$1`, agentID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	// The legacy tail row is dropped and the whole mirror is replayed as one
	// chronological batch, so no message is duplicated or reordered.
	if count != 1 {
		t.Fatalf("outbox rows = %d, want 1 (full chronological replay)", count)
	}
	var ledger int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM monitor_persisted_messages WHERE source_key=$1`, "vm:"+agentID).Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if ledger != 4 {
		t.Fatalf("ledger rows = %d, want one per assistant message", ledger)
	}
	text, err := existingOutboxText(ctx, pool, agentID)
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, want := range []string{"resposta 1", "resposta 2", "resposta 3", "resposta 4"} {
		if strings.Count(text, want) != 1 {
			t.Errorf("history entry %q count=%d, want exactly once: %q", want, strings.Count(text, want), text)
		}
		idx := strings.Index(text, want)
		if idx <= last {
			t.Errorf("history entry %q at %d, want after %d (chronological order): %q", want, idx, last, text)
		}
		last = idx
	}
}

// TestReconcileVMHistory_SubstringTextIsNotAdopted guards the legacy-adoption
// matcher: "resposta 1" must not count as present because a row contains
// "resposta 10". The missing prefix is replayed and the history is ordered.
func TestReconcileVMHistory_SubstringTextIsNotAdopted(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	const agentID = "vm-substring-agent"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, runner_type, role)
		VALUES ($1, 's', $1, 'stopped', 'vm', 'implementor')
	`, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	dir := t.TempDir()
	lines := []string{
		`{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`,
		`{"type":"message","id":"a1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 1"}]}}`,
		`{"type":"message","id":"a2","parentId":"a1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"resposta 10"}]}}`,
	}
	path := writeMirror(t, dir, agentID, lines, true)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Only the longer message survived the old buggy restart. The shorter one
	// is a substring of it and must still be detected as missing.
	if _, err := pool.Exec(ctx, `
		INSERT INTO agent_outbox (agent_id, content)
		VALUES ($1, $2)
	`, agentID, []byte(`{"type":"text","text":"resposta 10","role":"assistant"}`)); err != nil {
		t.Fatalf("seed legacy outbox: %v", err)
	}

	ms := state.NewMonitorState()
	ms.UpdateOffset("vm:"+agentID, "", path, fi.Size())
	if err := ReconcileVMHistory(ctx, pool, dir, ms); err != nil {
		t.Fatalf("ReconcileVMHistory: %v", err)
	}
	if tr, _ := ms.GetTracked("vm:" + agentID); tr.LastByteOffset != 0 {
		t.Fatalf("watermark=%d, want 0 after detecting the substring gap", tr.LastByteOffset)
	}

	st := state.NewState()
	st.SetPool(pool)
	sink := NewMultiSink()
	sink.Add(NewOutboxSink(pool, nil))
	cfg := &config.Config{MaquinistaDir: t.TempDir(), MonitorPollInterval: 0.01}
	mon := New(cfg, st, ms, sink, pool)
	mon.AddSource(NewVMSource(dir, ms))
	mon.poll()

	text, err := existingOutboxText(ctx, pool, agentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"resposta 1", "resposta 10"} {
		if got := countDelimitedOccurrences(text, want); got != 1 {
			t.Errorf("history entry %q count=%d, want exactly once: %q", want, got, text)
		}
	}
	if strings.Index(text, "resposta 1") >= strings.Index(text, "resposta 10") {
		t.Fatalf("history is not chronological: %q", text)
	}
}

// TestVMSource_RotationDrainsTrackedOldTail pins explicit recovery of the
// tracked old mirror: when the newest file changes, uncommitted bytes in the
// old file are read (and committed) before the source switches to the new one.
func TestVMSource_RotationDrainsTrackedOldTail(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	a1 := `{"type":"message","id":"a1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"old committed"}]}}`
	a2 := `{"type":"message","id":"a2","parentId":"a1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"old unpersisted tail"}]}}`
	b1 := `{"type":"message","id":"b1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"new mirror"}]}}`

	oldPath := writeNamedMirror(t, dir, "rot-agent", "old.jsonl", []string{header, a1, a2}, time.Now().Add(-2*time.Hour))
	oldInfo, err := os.Stat(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	newPath := writeNamedMirror(t, dir, "rot-agent", "new.jsonl", []string{header, b1}, time.Time{})
	newInfo, err := os.Stat(newPath)
	if err != nil {
		t.Fatal(err)
	}

	offsetAfterA1 := int64(len(header) + 1 + len(a1) + 1)
	ms := state.NewMonitorState()
	ms.UpdateOffset("vm:rot-agent", "", oldPath, offsetAfterA1)
	src := NewVMSource(dir, ms)
	sess := ActiveSession{Key: "vm:rot-agent", WindowID: "rot-agent"}

	entries, off, err := src.ReadNewEntries(sess, offsetAfterA1)
	if err != nil {
		t.Fatalf("ReadNewEntries old tail: %v", err)
	}
	if len(entries) != 1 || !strings.Contains(entries[0].Text, "old unpersisted tail") {
		t.Fatalf("old-tail entries = %+v, want only the uncommitted old tail", entries)
	}
	if off != oldInfo.Size() {
		t.Fatalf("old-tail offset = %d, want old EOF %d", off, oldInfo.Size())
	}
	src.CommitOffset(sess, off)

	entries, off, err = src.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatalf("ReadNewEntries new mirror: %v", err)
	}
	if len(entries) != 1 || !strings.Contains(entries[0].Text, "new mirror") {
		t.Fatalf("new-mirror entries = %+v, want the new mirror after draining old", entries)
	}
	if off != newInfo.Size() {
		t.Fatalf("new-mirror offset = %d, want new EOF %d", off, newInfo.Size())
	}
}

// TestReconcileVMHistory_RotationRecoversTrackedOldMirror covers the boot
// case where the watermark points at an old mirror that rotated away with a
// lost tail. Reconciliation parses that tracked file, not the newest one,
// resets it, and the monitor replays old then new history in order.
func TestReconcileVMHistory_RotationRecoversTrackedOldMirror(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()
	const agentID = "vm-rotation-agent"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, runner_type, role)
		VALUES ($1, 's', $1, 'stopped', 'vm', 'implementor')
	`, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	a1 := `{"type":"message","id":"a1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"old history 1"}]}}`
	a2 := `{"type":"message","id":"a2","parentId":"a1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"old history 2"}]}}`
	b1 := `{"type":"message","id":"b1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"new history 1"}]}}`

	oldPath := writeNamedMirror(t, dir, agentID, "old.jsonl", []string{header, a1, a2}, time.Now().Add(-2*time.Hour))
	oldInfo, err := os.Stat(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	writeNamedMirror(t, dir, agentID, "new.jsonl", []string{header, b1}, time.Time{})

	ms := state.NewMonitorState()
	ms.UpdateOffset("vm:"+agentID, "", oldPath, oldInfo.Size())
	if err := ReconcileVMHistory(ctx, pool, dir, ms); err != nil {
		t.Fatalf("ReconcileVMHistory: %v", err)
	}
	tr, _ := ms.GetTracked("vm:" + agentID)
	if tr.FilePath != oldPath || tr.LastByteOffset != 0 {
		t.Fatalf("tracked=%+v, want old mirror reset to 0", tr)
	}

	st := state.NewState()
	st.SetPool(pool)
	sink := NewMultiSink()
	sink.Add(NewOutboxSink(pool, nil))
	cfg := &config.Config{MaquinistaDir: t.TempDir(), MonitorPollInterval: 0.01}
	mon := New(cfg, st, ms, sink, pool)
	mon.AddSource(NewVMSource(dir, ms))
	mon.poll() // replay old mirror
	mon.poll() // switch to new mirror

	text, err := existingOutboxText(ctx, pool, agentID)
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, want := range []string{"old history 1", "old history 2", "new history 1"} {
		if strings.Count(text, want) != 1 {
			t.Errorf("history entry %q count=%d, want exactly once: %q", want, strings.Count(text, want), text)
		}
		idx := strings.Index(text, want)
		if idx <= last {
			t.Errorf("history entry %q at %d, want after %d (chronological order): %q", want, idx, last, text)
		}
		last = idx
	}
}
