package monitor

import (
	"bufio"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/maquinista-labs/maquinista/internal/state"
)

// VMSource is the TranscriptSource for sandbox-VM agents (plan:
// plans/draft/sandbox-deployment.md, P4).
//
// The firecracker provider mirrors each guest runner's transcript files
// under <RunDir>/<agentID>/transcript/*.jsonl (guest follow channel →
// transcriptMirror). This source discovers those mirrors and parses them
// with the existing claude-format JSONL machinery — the mirror is
// byte-identical to what ClaudeSource would read on the host, so no parser
// changes are needed.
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
}

// vmMirrorTTL bounds discovery: a mirror file untouched for this long means
// the VM session is over (killed or hibernated) and stops being reported.
const vmMirrorTTL = 15 * time.Minute

// NewVMSource creates a VMSource over the provider's RunDir.
func NewVMSource(runDir string, ms *state.MonitorState) *VMSource {
	return &VMSource{
		root:         runDir,
		monitorState: ms,
		pendingTools: make(map[string]PendingTool),
	}
}

func (v *VMSource) Name() string { return "vm" }

// DiscoverSessions reports one session per agent dir with a fresh mirror:
// Key "vm:<agentID>", WindowID = agentID (VMs are per-agent, so the VM
// instance id doubles as the window identity in monitor bookkeeping).
func (v *VMSource) DiscoverSessions() []ActiveSession {
	matches, err := filepath.Glob(filepath.Join(v.root, "*", "transcript", "*.jsonl"))
	if err != nil {
		return nil
	}
	fresh := make(map[string]bool)
	var keys []string
	cutoff := time.Now().Add(-vmMirrorTTL)
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || info.IsDir() || info.ModTime().Before(cutoff) {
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

// ReadNewEntries parses new claude-format JSONL lines from the agent's
// newest mirror file, resetting the offset on rotation (newest file changed)
// or truncation.
func (v *VMSource) ReadNewEntries(session ActiveSession, lastOffset int64) ([]ParsedEntry, int64, error) {
	path, ok := v.newestMirror(session.WindowID)
	if !ok {
		return nil, lastOffset, nil
	}

	// Rotation reset: the mirror now points at a different guest file.
	offset := lastOffset
	if tracked, ok := v.monitorState.GetTracked(session.Key); ok && tracked.FilePath != path {
		offset = 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, lastOffset, nil
	}
	if offset > info.Size() {
		offset = 0 // truncated / replayed mirror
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

	var entries []*Entry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	var bytesRead int64
	for scanner.Scan() {
		line := scanner.Bytes()
		bytesRead += int64(len(line)) + 1
		e, err := ParseLine(line)
		if err != nil {
			log.Printf("vm source: JSONL parse error at %s+%d: %v", path, offset+bytesRead, err)
			continue
		}
		if e != nil {
			entries = append(entries, e)
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("vm source: read error for %s at %d: %v (not advancing offset)", path, offset+bytesRead, err)
		return nil, lastOffset, nil
	}

	newOffset := offset + bytesRead
	if len(entries) == 0 {
		// Advance past metadata/unknown lines (pi entries parse to nil here).
		if bytesRead > 0 {
			v.monitorState.UpdateOffset(session.Key, "", path, newOffset)
		}
		return nil, newOffset, nil
	}

	parsed := ParseEntries(entries, v.pendingTools)
	v.monitorState.UpdateOffset(session.Key, "", path, newOffset)
	return parsed, newOffset, nil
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
