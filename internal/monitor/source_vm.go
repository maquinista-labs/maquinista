package monitor

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"

	"github.com/maquinista-labs/maquinista/internal/state"
)

// VMSource is the TranscriptSource for sandbox-VM agents (plan:
// plans/draft/sandbox-deployment.md, P4).
//
// The firecracker provider mirrors each guest runner's transcript files
// under <RunDir>/<agentID>/transcript/*.jsonl (guest follow channel →
// transcriptMirror). This source discovers those mirrors and parses them
// in the runner's own format: the mirror is byte-identical to the guest's
// session file, so claude-format mirrors reuse the claude parser and
// pi-format mirrors (sniffed from the pi session header) reuse the pi
// parser — exactly what PiSource reads on the host (P4-7: pi + z.ai is the
// default sandbox runner).
//
// It is purely additive: the tmux path keeps its own sources (claude / pi /
// opencode / openclaude read host-filesystem transcripts) and sidecar is
// untouched. The source registers through the existing AddSource seam where
// the firecracker backend becomes selectable (P4-5); until then nothing
// polls it, so today's daemon behavior is unchanged.
//
// Offsets follow the mirror's rotation semantics: the newest mirror file per
// agent is the live one; when the newest file changes (guest rotated to a
// new session), the byte offset resets to zero — the tracked FilePath in
// MonitorState carries that across restarts.
type VMSource struct {
	root         string // firecracker RunDir (parent of per-agent dirs)
	monitorState *state.MonitorState
	pendingTools map[string]PendingTool
	piFormat     map[string]bool // mirror path → pi-format (sniffed once per file)
	pending      map[string]vmPendingRead
}

// vmPendingRead carries the file/offset a ReadNewEntries returned but the
// monitor has not yet acked (outbox write committed). The watermark advances
// only in CommitOffset — never on read.
type vmPendingRead struct {
	path   string
	offset int64
}

// NewVMSource creates a VMSource over the provider's RunDir.
func NewVMSource(runDir string, ms *state.MonitorState) *VMSource {
	return &VMSource{
		root:         runDir,
		monitorState: ms,
		pendingTools: make(map[string]PendingTool),
		piFormat:     make(map[string]bool),
		pending:      make(map[string]vmPendingRead),
	}
}

func (v *VMSource) Name() string { return "vm" }

// MirrorRoot exposes the provider RunDir so the monitor's boot reconciliation
// can run even when config does not repeat the source's root.
func (v *VMSource) MirrorRoot() string { return v.root }

// DiscoverSessions reports one session per agent dir with a mirror. Listing
// deliberately ignores file freshness: the 15-minute TTL is a liveness hint,
// not an indexing gate. A VM that stops mid-turn keeps its mirror in the
// sweep/replay set, which is exactly the history a TTL-only listing lost.
// Key "vm:<agentID>", WindowID = agentID (VMs are per-agent, so the VM
// instance id doubles as the window identity in monitor bookkeeping).
func (v *VMSource) DiscoverSessions() []ActiveSession {
	matches, err := filepath.Glob(filepath.Join(v.root, "*", "transcript", "*.jsonl"))
	if err != nil {
		return nil
	}
	fresh := make(map[string]bool)
	var keys []string
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || info.IsDir() {
			continue
		}
		agentID := filepath.Base(filepath.Dir(filepath.Dir(m)))
		key := "vm:" + agentID
		if !fresh[key] {
			fresh[key] = true
			keys = append(keys, agentID)
		}
	}
	sort.Strings(keys)
	sessions := make([]ActiveSession, 0, len(keys))
	for _, agentID := range keys {
		sessions = append(sessions, ActiveSession{Key: "vm:" + agentID, WindowID: agentID})
	}
	return sessions
}

// ReadNewEntries parses new JSONL lines from the agent's mirror, in the
// runner's own format (claude or pi — sniffed from the file header),
// resetting the offset on rotation (newest file changed) or truncation.
//
// Rotation is drained, not skipped: the tracked file may still hold bytes
// that were read before a crash but never committed. Only after that old
// tail is fully persisted does the next read switch to the new mirror.
func (v *VMSource) ReadNewEntries(session ActiveSession, lastOffset int64) ([]ParsedEntry, int64, error) {
	newest, ok := v.newestMirror(session.WindowID)
	if !ok {
		return nil, lastOffset, nil
	}

	path := newest
	offset := lastOffset
	if tracked, ok := v.monitorState.GetTracked(session.Key); ok {
		switch {
		case tracked.FilePath != "" && tracked.FilePath != newest:
			// Rotation: finish the tracked old mirror first when it still has
			// bytes past the committed watermark (or was truncated).
			if info, err := os.Stat(tracked.FilePath); err == nil && tracked.LastByteOffset != info.Size() {
				path = tracked.FilePath
				offset = tracked.LastByteOffset
			} else {
				// Old mirror fully committed or gone: start the new one.
				offset = 0
			}
		case tracked.FilePath != path:
			offset = 0
		}
	}
	return v.readMirror(session, path, offset, true)
}

// readMirror parses path from offset using the mirror's runner format. When
// trackPending is true it records the read for CommitOffset; reconciliation
// parses a throwaway source without touching the live watermark/pending map.
func (v *VMSource) readMirror(session ActiveSession, path string, offset int64, trackPending bool) ([]ParsedEntry, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, offset, nil
	}
	if offset > info.Size() {
		offset = 0 // truncated / replayed mirror
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, offset, nil
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, 0); err != nil {
			return nil, offset, nil
		}
	}

	pi := v.mirrorIsPI(path)

	var claudeEntries []*Entry
	var entries []ParsedEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	var bytesRead int64
	var lastLineLen int
	var lastLineParsed bool
	var lastLineEntryStart int
	for scanner.Scan() {
		line := scanner.Bytes()
		lastLineLen = len(line)
		lineStart := offset + bytesRead
		bytesRead += int64(len(line)) + 1
		if pi {
			// pi format: parsePiLineEntries yields every conversation
			// entry on the line (the same parser PiSource uses on the
			// host); session-header and metadata lines parse to nil and
			// are skipped.
			lastLineEntryStart = len(entries)
			parsed := parsePiLineEntries(line)
			for i := range parsed {
				if parsed[i].MessageID == "" {
					parsed[i].MessageID = fmt.Sprintf("%s@%d", filepath.Base(path), lineStart)
				}
			}
			entries = append(entries, parsed...)
			lastLineParsed = len(parsed) > 0
			continue
		}
		lastLineParsed = false
		e, err := ParseLine(line)
		if err != nil {
			log.Printf("vm source: JSONL parse error at %s+%d: %v", path, offset+bytesRead, err)
			continue
		}
		if e != nil {
			if e.ID == "" {
				e.ID = fmt.Sprintf("%s@%d", filepath.Base(path), lineStart)
			}
			claudeEntries = append(claudeEntries, e)
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("vm source: read error for %s at %d: %v (not advancing offset)", path, offset+bytesRead, err)
		return nil, offset, nil
	}

	newOffset := offset + bytesRead
	if pi {
		// pi mid-append hold-back (PISource semantics): an unterminated
		// final line means pi is mid-write — hold the offset at the line
		// start so the completed line is read exactly once later. If the
		// held line already parsed (complete JSON, newline not yet
		// flushed), drop that entry too: it is re-read on the next poll.
		if bytesRead > 0 && !endsWithNewline(f, newOffset) && lastLineLen > 0 {
			newOffset -= int64(lastLineLen) + 1
			if lastLineParsed {
				entries = entries[:lastLineEntryStart]
			}
		}
		entries = pairPiToolResults(entries, v.pendingTools)
		if trackPending {
			v.pending[session.Key] = vmPendingRead{path: path, offset: newOffset}
		}
		return entries, newOffset, nil
	}

	if len(claudeEntries) == 0 {
		// The monitor will ack this metadata-only advance; nothing to persist.
		if trackPending {
			v.pending[session.Key] = vmPendingRead{path: path, offset: newOffset}
		}
		return nil, newOffset, nil
	}

	parsed := ParseEntries(claudeEntries, v.pendingTools)
	if trackPending {
		v.pending[session.Key] = vmPendingRead{path: path, offset: newOffset}
	}
	return parsed, newOffset, nil
}

// CommitOffset advances the mirror watermark after the outbox sink acked the
// batch. A stale ack (path/offset no longer the last read) is ignored.
func (v *VMSource) CommitOffset(session ActiveSession, offset int64) {
	p, ok := v.pending[session.Key]
	if !ok || p.offset != offset {
		return
	}
	v.monitorState.UpdateOffset(session.Key, "", p.path, offset)
	delete(v.pending, session.Key)
}

// mirrorIsPI reports whether the mirror holds a pi session transcript:
// sniffed from the file's first line (pi writes a {"type":"session",...}
// header; claude-format transcripts never carry it). The result is cached
// per path — a mirror's format never changes mid-file.
func (v *VMSource) mirrorIsPI(path string) bool {
	if pi, ok := v.piFormat[path]; ok {
		return pi
	}
	pi := false
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		if sc.Scan() {
			var h piSessionHeader
			if json.Unmarshal(sc.Bytes(), &h) == nil && h.Type == "session" {
				pi = true
			}
		}
		f.Close()
	}
	v.piFormat[path] = pi
	return pi
}

// newestMirror returns the freshest mirror file for an agent — the live one
// after a rotation.
func (v *VMSource) newestMirror(agentID string) (string, bool) {
	matches, err := filepath.Glob(filepath.Join(v.root, agentID, "transcript", "*.jsonl"))
	if err != nil || len(matches) == 0 {
		return "", false
	}
	sort.Slice(matches, func(i, j int) bool {
		mi, erri := os.Stat(matches[i])
		mj, errj := os.Stat(matches[j])
		if erri != nil || errj != nil {
			return matches[i] < matches[j]
		}
		return mi.ModTime().After(mj.ModTime())
	})
	return matches[0], true
}

// ExtractStatusLine and IsInteractiveUI reuse the claude TUI heuristics: VM
// agents drive the same runners over a PTY, so the pane text has the same
// chrome.
func (v *VMSource) ExtractStatusLine(paneText string) (string, bool) {
	return ExtractStatusLine(paneText)
}

func (v *VMSource) IsInteractiveUI(paneText string) bool {
	return IsInteractiveUI(paneText)
}
