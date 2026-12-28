package monitor

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"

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
	pending      map[string]vmPendingRead

	mu       sync.Mutex
	piFormat map[string]bool // mirror path → pi-format (cached only once the header is readable)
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

	pi, formatKnown := v.mirrorFormat(path)
	if !formatKnown {
		// The header has not been written yet (empty or partial first line).
		// Do not guess claude: leave the watermark untouched and retry once the
		// runner has flushed its session header.
		return nil, offset, nil
	}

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

// mirrorFormat reports whether the mirror holds a pi session transcript:
// sniffed from the file's first line (pi writes a {"type":"session",...}
// header; claude-format transcripts never carry it). ok is false while the
// first line is empty, partial or unreadable; that result is deliberately
// not cached, so a mirror polled before its header lands is sniffed again
// on the next call instead of being pinned to claude forever. A readable
// first line is cached per path — a mirror's format never changes mid-file.
func (v *VMSource) mirrorFormat(path string) (pi bool, ok bool) {
	v.mu.Lock()
	if pi, ok := v.piFormat[path]; ok {
		v.mu.Unlock()
		return pi, true
	}
	v.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	if !sc.Scan() {
		return false, false
	}
	var h piSessionHeader
	if err := json.Unmarshal(sc.Bytes(), &h); err != nil {
		return false, false
	}
	pi = h.Type == "session"
	v.mu.Lock()
	v.piFormat[path] = pi
	v.mu.Unlock()
	return pi, true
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

// MonitorProfile returns the VM source's fallback profile. A VM runs any
// profiled runner, so per-window callers should use MonitorProfileForWindow;
// this fallback prefers the sniffed mirror format and otherwise the P4-7
// default sandbox runner (pi).
func (v *VMSource) MonitorProfile() MonitorProfile {
	return v.fallbackProfile()
}

// MonitorProfileForWindow picks the pane profile from the agent's mirror
// format (pi session header vs claude JSONL), which is the same signal the
// transcript reader uses. This is the fix for MAQ-515: a pi mirror must not
// be interpreted with claude's interactive-UI patterns (and vice versa).
func (v *VMSource) MonitorProfileForWindow(windowID string) MonitorProfile {
	if pi, ok := v.formatForWindow(windowID); ok {
		return vmProfileFor(pi)
	}
	return v.fallbackProfile()
}

func vmProfileFor(pi bool) MonitorProfile {
	if pi {
		return PiProfile()
	}
	return ClaudeProfile()
}

// fallbackProfile: use the sniffed format when unambiguous, otherwise the
// default VM runner (pi — P4-7), never claude-by-accident.
func (v *VMSource) fallbackProfile() MonitorProfile {
	if pi, ok := v.sniffedFormat(); ok {
		return vmProfileFor(pi)
	}
	return PiProfile()
}

// formatForWindow sniffs the newest mirror for a single VM window. WindowID
// == agentID for VMs (DiscoverSessions), so this needs no session plumbing.
func (v *VMSource) formatForWindow(windowID string) (bool, bool) {
	newest, ok := v.newestMirror(windowID)
	if !ok {
		return false, false
	}
	return v.mirrorFormat(newest)
}

// sniffedFormat reports a single unambiguous format across all current
// mirrors. Mixed roots (claude + pi VMs) are ambiguous and return ok=false;
// per-window callers must use MonitorProfileForWindow. Mirrors whose header
// has not landed yet are skipped rather than counted as claude.
func (v *VMSource) sniffedFormat() (bool, bool) {
	matches, err := filepath.Glob(filepath.Join(v.root, "*", "transcript", "*.jsonl"))
	if err != nil || len(matches) == 0 {
		return false, false
	}
	seenPI, seenClaude := false, false
	for _, m := range matches {
		pi, ok := v.mirrorFormat(m)
		if !ok {
			continue
		}
		if pi {
			seenPI = true
		} else {
			seenClaude = true
		}
	}
	if seenPI && !seenClaude {
		return true, true
	}
	if seenClaude && !seenPI {
		return false, true
	}
	return false, false
}

// ExtractStatusLine and IsInteractiveUI choose the pane profile from the
// sniffed mirror format. When no mirror has been read yet (boot race), the
// UI check consults both profiles so a pi approval prompt is never missed;
// status extraction uses the fallback profile.
func (v *VMSource) ExtractStatusLine(paneText string) (string, bool) {
	return ExtractStatusLineFor(paneText, v.fallbackProfile())
}

func (v *VMSource) IsInteractiveUI(paneText string) bool {
	if pi, ok := v.sniffedFormat(); ok {
		return IsInteractiveUIFor(paneText, vmProfileFor(pi))
	}
	// Unknown format: do not fall back to claude-only heuristics. An
	// approval wait is the failure we must never miss, so check both.
	return IsInteractiveUIFor(paneText, ClaudeProfile()) ||
		IsInteractiveUIFor(paneText, PiProfile())
}
