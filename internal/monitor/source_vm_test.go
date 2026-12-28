package monitor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maquinista-labs/maquinista/internal/state"
)

// writeMirror lays down a transcript mirror the way the firecracker provider
// does: <root>/<agentID>/transcript/<file>.jsonl. finalNewline=false leaves
// the last line unterminated (pi mid-write).
func writeMirror(t *testing.T, dir, agentID string, lines []string, finalNewline bool) string {
	t.Helper()
	mdir := filepath.Join(dir, agentID, "transcript")
	if err := os.MkdirAll(mdir, 0o755); err != nil {
		t.Fatalf("mkdir mirror: %v", err)
	}
	p := filepath.Join(mdir, "s1.jsonl")
	var b []byte
	for i, l := range lines {
		b = append(b, []byte(l)...)
		if i < len(lines)-1 || finalNewline {
			b = append(b, '\n')
		}
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatalf("write mirror: %v", err)
	}
	return p
}

// TestVMSource_PIMirror: a pi-format mirror (session header + metadata +
// messages) parses through the pi parser — the P4-7 default runner path.
func TestVMSource_PIMirror(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	meta := `{"type":"model_change","id":"d1","parentId":null,"timestamp":"t","provider":"openai","modelId":"gpt-5.4"}`
	user := `{"type":"message","id":"m1","parentId":null,"timestamp":"t","message":{"role":"user","content":[{"type":"text","text":"oi"}]}}`
	asst := `{"type":"message","id":"m2","parentId":"m1","timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"PI_ZAI_GATE_OK"}],"stopReason":"stop"}}`
	writeMirror(t, dir, "g1", []string{header, meta, user, asst}, true)

	vms := NewVMSource(dir, state.NewMonitorState())
	sess := ActiveSession{Key: "vm:g1", WindowID: "g1"}
	entries, off, err := vms.ReadNewEntries(sess, 0)
	if err != nil {
		t.Fatalf("ReadNewEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (user + assistant; header/metadata skipped): %+v", len(entries), entries)
	}
	if entries[0].Role != "user" || entries[0].Text != "oi" {
		t.Errorf("user entry = %+v", entries[0])
	}
	if entries[1].Role != "assistant" || !strings.Contains(entries[1].Text, "PI_ZAI_GATE_OK") {
		t.Errorf("assistant entry = %+v", entries[1])
	}

	// Re-read at the returned offset: nothing new (no duplicates).
	entries2, _, err := vms.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if len(entries2) != 0 {
		t.Errorf("re-read yielded %d entries, want 0: %+v", len(entries2), entries2)
	}
}

// TestVMSource_ClaudeMirror: a claude-format mirror keeps parsing through the
// claude machinery (the pre-P4-7 behavior must not regress).
func TestVMSource_ClaudeMirror(t *testing.T) {
	dir := t.TempDir()
	line1 := `{"type":"assistant","message":{"content":[{"type":"text","text":"gate-ok"}]}}`
	line2 := `{"type":"user","message":{"content":[{"type":"text","text":"second line"}]}}`
	writeMirror(t, dir, "g2", []string{line1, line2}, true)

	vms := NewVMSource(dir, state.NewMonitorState())
	sess := ActiveSession{Key: "vm:g2", WindowID: "g2"}
	entries, off, err := vms.ReadNewEntries(sess, 0)
	if err != nil {
		t.Fatalf("ReadNewEntries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2: %+v", len(entries), entries)
	}
	if entries[0].Role != "assistant" || !strings.Contains(entries[0].Text, "gate-ok") {
		t.Errorf("assistant entry = %+v", entries[0])
	}
	if entries[1].Role != "user" || entries[1].Text != "second line" {
		t.Errorf("user entry = %+v", entries[1])
	}
	entries2, _, _ := vms.ReadNewEntries(sess, off)
	if len(entries2) != 0 {
		t.Errorf("re-read yielded %d entries, want 0", len(entries2))
	}
}

// TestVMSource_PIMidAppendHoldback: a pi mirror whose last line is still
// being written (no trailing newline) holds the offset at the line start;
// once the newline lands the line is parsed exactly once — no loss, no
// duplicate.
func TestVMSource_PIMidAppendHoldback(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	asst := `{"type":"message","id":"m1","parentId":null,"timestamp":"t","message":{"role":"assistant","content":[{"type":"text","text":"complete json, newline pending"}]}}`
	p := writeMirror(t, dir, "g3", []string{header, asst}, false)

	vms := NewVMSource(dir, state.NewMonitorState())
	sess := ActiveSession{Key: "vm:g3", WindowID: "g3"}

	entries, off, err := vms.ReadNewEntries(sess, 0)
	if err != nil {
		t.Fatalf("ReadNewEntries: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("mid-write poll returned %d entries, want 0 (held back): %+v", len(entries), entries)
	}
	if off == 0 {
		t.Fatalf("offset did not advance past the header: %d", off)
	}

	// The newline lands: the held line is now read exactly once.
	f, oerr := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	if oerr != nil {
		t.Fatalf("append: %v", oerr)
	}
	if _, werr := f.WriteString("\n"); werr != nil {
		t.Fatalf("write newline: %v", werr)
	}
	f.Close()

	entries2, _, err := vms.ReadNewEntries(sess, off)
	if err != nil {
		t.Fatalf("post-flush read: %v", err)
	}
	if len(entries2) != 1 {
		t.Fatalf("post-flush poll returned %d entries, want 1: %+v", len(entries2), entries2)
	}
	if !strings.Contains(entries2[0].Text, "newline pending") {
		t.Errorf("entry text = %+v", entries2[0])
	}
}

// TestVMSource_PIApprovalProfile: a pi-format mirror selects PiProfile for
// pane parsing, so an extension approval prompt is detected even though it
// matches none of claude's patterns (MAQ-515).
func TestVMSource_PIApprovalProfile(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`
	writeMirror(t, dir, "g-pi", []string{header}, true)

	pane, err := os.ReadFile(filepath.Join("testdata", "pi", "pane_approval.txt"))
	if err != nil {
		t.Fatalf("approval fixture: %v", err)
	}
	if !strings.Contains(string(pane), "Allow?") {
		t.Fatalf("approval fixture missing prompt: %q", string(pane))
	}
	vms := NewVMSource(dir, state.NewMonitorState())

	if IsInteractiveUIFor(string(pane), ClaudeProfile()) {
		t.Fatal("fixture unexpectedly matches ClaudeProfile; profile-selection test is not meaningful")
	}
	if !vms.IsInteractiveUI(string(pane)) {
		t.Fatal("VMSource.IsInteractiveUI missed pi approval after sniffing a pi mirror")
	}
	prof := vms.MonitorProfileForWindow("g-pi")
	if !IsInteractiveUIFor(string(pane), prof) {
		t.Fatal("MonitorProfileForWindow(pi) did not use PiProfile")
	}
	ui, ok := ExtractInteractiveContentFor(string(pane), prof)
	if !ok || ui.Name != "PiApproval" {
		t.Fatalf("extracted = %+v, %v; want PiApproval", ui, ok)
	}
}

// TestVMSource_ClaudeMirrorKeepsClaudeProfile: a claude-format mirror must
// not inherit pi's approval patterns just because the VM source handles pi
// too.
func TestVMSource_ClaudeMirrorKeepsClaudeProfile(t *testing.T) {
	dir := t.TempDir()
	writeMirror(t, dir, "g-claude", []string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}`,
	}, true)

	pane, err := os.ReadFile(filepath.Join("testdata", "pi", "pane_approval.txt"))
	if err != nil {
		t.Fatalf("approval fixture: %v", err)
	}
	if !strings.Contains(string(pane), "Allow?") {
		t.Fatalf("approval fixture missing prompt: %q", string(pane))
	}
	vms := NewVMSource(dir, state.NewMonitorState())
	if vms.IsInteractiveUI(string(pane)) {
		t.Fatal("VMSource applied pi approval patterns to a claude mirror")
	}
	if prof := vms.MonitorProfileForWindow("g-claude"); len(prof.UIPatterns) != len(ClaudeProfile().UIPatterns) {
		t.Fatalf("claude window got non-claude profile: %+v", prof)
	}
}

// TestVMSource_MixedMirrorsAreAmbiguous: sniffedFormat must report "no
// single format" when claude and pi mirrors coexist, regardless of which
// mirror was read last. Previously the last read pinned the answer.
func TestVMSource_MixedMirrorsAreAmbiguous(t *testing.T) {
	dir := t.TempDir()
	writeMirror(t, dir, "g-pi", []string{
		`{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}`,
	}, true)
	writeMirror(t, dir, "g-claude", []string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"}]}}`,
	}, true)

	vms := NewVMSource(dir, state.NewMonitorState())
	for _, sess := range []ActiveSession{
		{Key: "vm:g-pi", WindowID: "g-pi"},
		{Key: "vm:g-claude", WindowID: "g-claude"},
	} {
		if _, _, err := vms.ReadNewEntries(sess, 0); err != nil {
			t.Fatalf("ReadNewEntries(%s): %v", sess.WindowID, err)
		}
	}
	if pi, ok := vms.sniffedFormat(); ok {
		t.Fatalf("mixed mirrors claimed unambiguous format pi=%v", pi)
	}
}

// TestVMSource_MirrorFormatWaitsForHeader: an empty or partially written
// first line must not be cached as claude. The status path calls
// formatForWindow before the monitor reads, so early polls must re-sniff
// once the pi session header lands.
func TestVMSource_MirrorFormatWaitsForHeader(t *testing.T) {
	dir := t.TempDir()
	p := writeMirror(t, dir, "g-race", nil, false)
	vms := NewVMSource(dir, state.NewMonitorState())

	if pi, ok := vms.formatForWindow("g-race"); ok {
		t.Fatalf("empty mirror resolved to format pi=%v", pi)
	}
	if err := os.WriteFile(p, []byte(`{"type":"sess`), 0o644); err != nil {
		t.Fatal(err)
	}
	if pi, ok := vms.formatForWindow("g-race"); ok {
		t.Fatalf("partial header resolved to format pi=%v", pi)
	}
	header := `{"type":"session","version":3,"id":"s1","timestamp":"t","cwd":"/work"}` + "\n"
	if err := os.WriteFile(p, []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	pi, ok := vms.formatForWindow("g-race")
	if !ok || !pi {
		t.Fatalf("completed pi header resolved pi=%v ok=%v, want pi=true ok=true", pi, ok)
	}
}
