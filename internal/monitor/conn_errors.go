// Early LLM-connection-failure signal for sandbox-VM agents (MAQ-357).
//
// The failure this file makes visible: the guest's egress path resets (host
// listener re-served / vsock muxer transient) and the agent's pi runner keeps
// retrying its model call. Every retry appends an assistant entry with
// stopReason "error", errorMessage "Connection error." and zero usage, then
// goes quiet: no outbox text, no task_context row, nothing the operator can
// see. The freeze watchdog eventually retires the leg after its 30-minute
// silence bound, burning the round.
//
// The guestagent now retries the host dial (MAQ-357). This detector is the
// second half: after N *consecutive* assistant connection-error entries (the
// transcript's own evidence of a sustained upstream outage), write ONE
// task_context observation (cause=egress_loss) and ONE Pipeline notification
// before the freeze. It deliberately does NOT write an agent_outbox row:
// that is the watchdog's liveness signal, and swallowing the freeze is not
// the fix — the operator must see the failing leg, and a genuinely dead host
// still retires on the normal state transition. Since MAQ-427 the cause is
// also the pipeline's hand-off: its egress pass retires the leg and re-drives
// it once, then stops a repeat loss as an explicit infrastructure failure.
//
// Detection is tail-based and rides transcript growth, exactly like the
// turn-end shadow signal: VMSource flags the newest mirror, the detector
// walks backwards over metadata to the last message entries, and a run
// resets as soon as any non-error message closes it. One notification per
// run episode (in-memory marker, cleared by the reset) keeps a 10-second
// retry loop from becoming a 10-second alert loop.
package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"strings"
	"time"

	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// connectionErrorThreshold is how many consecutive assistant connection-error
// entries constitute a sustained outage (pi retries every ~10s, so three is
// the first ~30s — long before the watchdog bound, short enough to ignore a
// single blip).
const connectionErrorThreshold = 3

// connectionErrorTailSize bounds the backwards scan. Error entries are small;
// 256 KiB covers far more than the threshold even with metadata interleaved.
const connectionErrorTailSize = 256 << 10

// connectionErrorFresh bounds the freshness gate. Error entries arrive every
// ~10s, so the newest one must be recent for the run to be live; 30s keeps a
// short monitor poll from missing the signal while still rejecting a backlog
// replay from an old transcript.
const connectionErrorFresh = 30 * time.Second

// ConnectionErrorInspector is the optional per-source capability for finding
// a sustained LLM-connection-error run in the transcript tail.
type ConnectionErrorInspector interface {
	// TailConnectionErrors reports the number of consecutive assistant
	// connection-error entries at the tail, plus the last entry's id and
	// timestamp (dedup + freshness). count 0 means the tail is not in an
	// error run; a non-error message resets it.
	TailConnectionErrors(session ActiveSession) (count int, lastID string, at time.Time)
}

// piErrorEntry is the minimal pi message shape this detector reads. It is
// intentionally separate from piEntry: parsePiLine drops empty-content error
// entries (the observed shape has content: []), so the detector sees the raw
// JSONL entries instead.
type piErrorEntry struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Message   *struct {
		Role         string `json:"role"`
		StopReason   string `json:"stopReason"`
		ErrorMessage string `json:"errorMessage"`
	} `json:"message"`
}

// isConnectionErrorEntry classifies the LLM-boundary failure MAQ-357 observed:
// an assistant message with stopReason "error" carrying a connection error.
// The string check is deliberately broader than the exact "Connection error."
// text so "connection reset", "ECONNRESET" and "socket hang up" from the same
// upstream class are covered.
func isConnectionErrorEntry(e piErrorEntry) bool {
	if e.Type != "message" || e.Message == nil || e.Message.Role != "assistant" {
		return false
	}
	if !strings.EqualFold(e.Message.StopReason, "error") {
		return false
	}
	msg := strings.ToLower(e.Message.ErrorMessage)
	return strings.Contains(msg, "connection") || strings.Contains(msg, "econnreset") || strings.Contains(msg, "reset by peer")
}

// piTailConnectionErrors walks a pi JSONL transcript backwards from the tail,
// counting consecutive assistant connection-error messages. Metadata lines
// (model_change, compaction, ...) are skipped; the first non-error MESSAGE
// resets the run and stops the scan. An unterminated final line is ignored
// (pi mid-append; the complete entry is visible on a later poll).
func piTailConnectionErrors(path string) (count int, lastID string, at time.Time) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", time.Time{}
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return 0, "", time.Time{}
	}
	size := fi.Size()
	if size > connectionErrorTailSize {
		size = connectionErrorTailSize
	}
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, fi.Size()-int64(len(buf)))
	if err != nil && n == 0 {
		return 0, "", time.Time{}
	}
	buf = buf[:n]

	// Drop the trailing partial line (no newline after it = mid-append).
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		buf = buf[:i]
	} else {
		return 0, "", time.Time{}
	}
	for len(buf) > 0 {
		start := bytes.LastIndexByte(buf, '\n') + 1
		line := buf[start:]
		buf = buf[:start]
		if start > 0 {
			buf = buf[:start-1]
		}
		if len(line) == 0 {
			continue
		}
		var e piErrorEntry
		if err := json.Unmarshal(line, &e); err != nil || e.Type != "message" || e.Message == nil {
			continue // metadata / garbage — keep walking back
		}
		if !isConnectionErrorEntry(e) {
			break // any other conversation message closes the error run
		}
		count++
		if lastID == "" {
			lastID = e.ID
			if lastID == "" {
				lastID = e.Timestamp
			}
			at, _ = time.Parse(time.RFC3339, e.Timestamp)
		}
	}
	return count, lastID, at
}

// TailConnectionErrors implements ConnectionErrorInspector for VMSource: the
// newest transcript mirror for the agent is the live guest session.
func (v *VMSource) TailConnectionErrors(session ActiveSession) (int, string, time.Time) {
	path, ok := v.newestMirror(session.WindowID)
	if !ok {
		return 0, "", time.Time{}
	}
	return piTailConnectionErrors(path)
}

// TailConnectionErrors implements ConnectionErrorInspector for host pi
// sessions too: the same upstream class can hit a tmux pi leg, and the tail
// parser is runner-format, not substrate-format.
func (p *PiSource) TailConnectionErrors(session ActiveSession) (int, string, time.Time) {
	entry, ok := p.lastSessionMap[session.Key]
	if !ok || entry.SessionID == "" {
		return 0, "", time.Time{}
	}
	path := p.findSessionFile(entry)
	if path == "" {
		return 0, "", time.Time{}
	}
	return piTailConnectionErrors(path)
}

// detectConnectionErrors fires the early signal once per sustained error run:
// a journal line (always), a task_context observation (the machine ledger) and
// a Pipeline notification (the human surface). It runs after transcript
// growth, like detectTurnEnd; a non-error tail clears the per-window marker so
// a later outage is a fresh episode.
func (m *Monitor) detectConnectionErrors(src TranscriptSource, sess ActiveSession) {
	ins, ok := src.(ConnectionErrorInspector)
	if !ok {
		return
	}
	count, lastID, at := ins.TailConnectionErrors(sess)
	if count < connectionErrorThreshold {
		// A healthy tail (count 0) ends the episode; a short run is still
		// building and must not leave the fired marker set.
		if count == 0 {
			m.connErrorRuns.Delete(sess.WindowID)
		}
		return
	}
	if _, fired := m.connErrorRuns.Load(sess.WindowID); fired {
		return // same continuous run already reported
	}
	// Stale tails are backlog replays, not a live outage (same freshness
	// contract as detectTurnEnd). A zero timestamp is accepted because the
	// trigger is fresh growth and some test fixtures omit timestamps.
	fresh := 3 * m.pollInterval
	if fresh < connectionErrorFresh {
		fresh = connectionErrorFresh
	}
	if !at.IsZero() && time.Since(at) > fresh {
		return
	}
	if m.pool == nil {
		return // cannot attribute or journal — do not poison the marker
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	agentID, err := resolveAgentFromWindow(ctx, m.pool, sess.WindowID)
	if err != nil || agentID == "" {
		return
	}
	var role, taskID string
	if err := m.pool.QueryRow(ctx, pipelineLiveAgentSQL, agentID).Scan(&role, &taskID); err != nil {
		return // not a live pipeline agent
	}

	m.connErrorRuns.Store(sess.WindowID, true)
	log.Printf("monitor: LLM connection-error run detected window=%s agent=%s task=%s role=%s count=%d last=%s — guest egress upstream unreachable; early signal emitted before the freeze watchdog",
		sess.WindowID, agentID, taskID, role, count, lastID)

	note := "connection-error: " + role + " accumulated " + itoa(count) +
		" consecutive assistant `Connection error` entries with zero tokens; guest egress upstream unreachable (last entry " + lastID + ")"
	// MAQ-427: the cause is the hand-off to the pipeline's egress pass. It
	// retires the leg immediately and re-drives it once (same round/episode),
	// then stops a repeat loss as an explicit infrastructure failure instead
	// of letting the freeze watchdog burn the respawn budget into a
	// misleading round-cap park.
	if _, err := m.pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, $2, 'observation', $3, $4)
	`, taskID, agentID, note, pipeline.CauseEgressLoss); err != nil {
		log.Printf("monitor: connection-error journal agent=%s task=%s: %v", agentID, taskID, err)
	}
	pipeline.NotifyTaskf(ctx, m.pool, taskID,
		"⚠️ LLM connection error — %s: %s is retrying its LLM call inside the sandbox VM — %d consecutive `Connection error` turns with zero tokens. The pipeline will retire this leg and re-drive it once; a second egress loss stops the task as an infrastructure failure instead of parking it at the round cap. Check the VM's serial.log for `egress: host dial`.",
		pipeline.TaskTitle(ctx, m.pool, taskID), role, count)
}

// itoa is a tiny dependency-free int formatter: the note is assembled before
// the DB write and strconv would add an import solely for one call.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
