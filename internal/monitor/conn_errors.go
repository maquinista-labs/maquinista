// Early LLM-failure signal for sandbox-VM and host pi agents (MAQ-357,
// broadened by MAQ-447).
//
// The failure this file makes visible: the agent's pi runner retries a model
// call that keeps failing — a reset host egress path (MAQ-357), a 429
// quota/rate limit, a provider rejection, an empty response — and appends an
// assistant entry with stopReason "error" and zero usage, then goes quiet:
// no outbox text, no task_context row, nothing the operator can see. The
// freeze watchdog eventually retires the leg after its 30-minute silence
// bound, burning the round. Worse, the parser drops these empty-content
// entries, so a batch can still look like it closed on older assistant text
// and stamp a false turn end (a nudge to a dead session).
//
// After N *consecutive* terminal error entries (the transcript's own evidence
// of a sustained failure), write ONE task_context observation and ONE
// Pipeline notification before the freeze. Connection errors keep the MAQ-357
// cause=egress_loss contract; every other terminal error is cause=llm_error
// (MAQ-447). The detector deliberately does NOT write an agent_outbox row:
// that is the watchdog's liveness signal, and swallowing the freeze is not
// the fix — the operator must see the failing leg, and a genuinely dead host
// still retires on the normal state transition. Since MAQ-427 the cause is
// also the pipeline's hand-off: its infra-error pass retires the leg and
// re-drives it on the same round/episode, then stops the task as an explicit
// infrastructure failure once the role's infra budget is spent (both role
// defaults overridable via MAQUINISTA_INFRA_REDRIVE_CAP, MAQ-489).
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
// a sustained LLM-connection-error run in the transcript tail. Kept for the
// MAQ-357 tests; production uses the broader AgentErrorInspector below.
type ConnectionErrorInspector interface {
	// TailConnectionErrors reports the number of consecutive assistant
	// connection-error entries at the tail, plus the last entry's id and
	// timestamp (dedup + freshness). count 0 means the tail is not in an
	// error run; a non-error message resets it.
	TailConnectionErrors(session ActiveSession) (count int, lastID string, at time.Time)
}

// AgentErrorInspector is the optional per-source capability for finding a
// sustained run of terminal assistant errors at the transcript tail
// (MAQ-447). Unlike ConnectionErrorInspector it covers every stopReason=error
// entry — 429 quota/rate-limit, provider rejection, model failure — because
// they all end the round without the completion verb and all need the same
// infra-error disposition. allConnection distinguishes the MAQ-357 egress
// class from the general one so the ledger keeps naming the real cause.
type AgentErrorInspector interface {
	TailAgentErrors(session ActiveSession) (count int, lastID string, at time.Time, message string, allConnection bool)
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

// isTerminalErrorEntry classifies ANY assistant entry that ends the model
// call in an error (MAQ-447). The runner writes content: [] with
// stopReason=error and then stops — parsePiLine drops it, so the round has
// no completion verb and, before this detector, looked like a clean turn
// end (nudge + silent-success respawn). The errorMessage may be a connection
// reset, a 429 rate limit, a provider rejection, or empty; all are terminal.
func isTerminalErrorEntry(e piErrorEntry) bool {
	if e.Type != "message" || e.Message == nil || e.Message.Role != "assistant" {
		return false
	}
	return strings.EqualFold(e.Message.StopReason, "error")
}

// piTailAgentErrors walks a pi JSONL transcript backwards from the tail,
// counting consecutive assistant terminal-error messages. Metadata lines
// (model_change, compaction, ...) are skipped; the first non-error MESSAGE
// resets the run and stops the scan. An unterminated final line is ignored
// (pi mid-append; the complete entry is visible on a later poll).
// allConnection is true when every counted entry is the MAQ-357 connection
// class, so the caller can keep that cause when it applies.
func piTailAgentErrors(path string) (count int, lastID string, at time.Time, message string, allConnection bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", time.Time{}, "", false
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return 0, "", time.Time{}, "", false
	}
	size := fi.Size()
	if size > connectionErrorTailSize {
		size = connectionErrorTailSize
	}
	buf := make([]byte, size)
	n, err := f.ReadAt(buf, fi.Size()-int64(len(buf)))
	if err != nil && n == 0 {
		return 0, "", time.Time{}, "", false
	}
	buf = buf[:n]

	// Drop the trailing partial line (no newline after it = mid-append).
	if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
		buf = buf[:i]
	} else {
		return 0, "", time.Time{}, "", false
	}
	allConnection = true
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
		if !isTerminalErrorEntry(e) {
			break // any other conversation message closes the error run
		}
		count++
		if !isConnectionErrorEntry(e) {
			allConnection = false
		}
		if lastID == "" {
			lastID = e.ID
			if lastID == "" {
				lastID = e.Timestamp
			}
			at, _ = time.Parse(time.RFC3339, e.Timestamp)
			message = e.Message.ErrorMessage
		}
	}
	if count == 0 {
		allConnection = false
	}
	return count, lastID, at, message, allConnection
}

// piTailConnectionErrors preserves the MAQ-357 connection-only contract: a
// run containing any non-connection error is not an egress-loss run.
func piTailConnectionErrors(path string) (count int, lastID string, at time.Time) {
	count, lastID, at, _, allConnection := piTailAgentErrors(path)
	if !allConnection {
		return 0, "", time.Time{}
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

// TailAgentErrors implements AgentErrorInspector for VMSource.
func (v *VMSource) TailAgentErrors(session ActiveSession) (int, string, time.Time, string, bool) {
	path, ok := v.newestMirror(session.WindowID)
	if !ok {
		return 0, "", time.Time{}, "", false
	}
	return piTailAgentErrors(path)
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

// TailAgentErrors implements AgentErrorInspector for host pi sessions too.
func (p *PiSource) TailAgentErrors(session ActiveSession) (int, string, time.Time, string, bool) {
	entry, ok := p.lastSessionMap[session.Key]
	if !ok || entry.SessionID == "" {
		return 0, "", time.Time{}, "", false
	}
	path := p.findSessionFile(entry)
	if path == "" {
		return 0, "", time.Time{}, "", false
	}
	return piTailAgentErrors(path)
}

// detectConnectionErrors preserves the MAQ-357 connection-only entry point
// (tests drive it with a stub). Production calls detectAgentErrors, which
// covers every terminal assistant error class.
func (m *Monitor) detectConnectionErrors(src TranscriptSource, sess ActiveSession) {
	ins, ok := src.(ConnectionErrorInspector)
	if !ok {
		return
	}
	count, lastID, at := ins.TailConnectionErrors(sess)
	m.reportLLMErrorRun(sess, count, lastID, at, "", true)
}

// detectAgentErrors fires the early signal once per sustained terminal-error
// run: a journal line (always), a task_context observation (the machine
// ledger) and a Pipeline notification (the human surface). It runs after
// transcript growth, like detectTurnEnd; a non-error tail clears the
// per-window marker so a later outage is a fresh episode.
func (m *Monitor) detectAgentErrors(src TranscriptSource, sess ActiveSession) {
	ins, ok := src.(AgentErrorInspector)
	if !ok {
		m.detectConnectionErrors(src, sess)
		return
	}
	count, lastID, at, message, allConnection := ins.TailAgentErrors(sess)
	m.reportLLMErrorRun(sess, count, lastID, at, message, allConnection)
}

// tailIsTerminalError reports whether the transcript tail is in a terminal
// error run. It gates the turn-end producer: an error entry carries empty
// content (the parser drops it), so a batch can end on earlier assistant text
// even though the runner actually stopped on an error — stamping a clean turn
// end into agents.last_turn_end_at and nudging a dead session (MAQ-447).
func (m *Monitor) tailIsTerminalError(src TranscriptSource, sess ActiveSession) bool {
	ins, ok := src.(AgentErrorInspector)
	if !ok {
		return false
	}
	count, _, _, _, _ := ins.TailAgentErrors(sess)
	return count > 0
}

// reportLLMErrorRun is the shared emission point for the connection class and
// the general terminal-error class. allConnection selects the MAQ-357 egress
// cause/note; any other error is CauseLLMError. Both are state-machine
// hand-offs consumed by the pipeline's infra-error pass.
func (m *Monitor) reportLLMErrorRun(sess ActiveSession, count int, lastID string, at time.Time, message string, allConnection bool) {
	// MAQ-517: every live terminal-error tail surfaces a dashboard-only
	// system bubble immediately — before the N-consecutive pipeline hand-off
	// below, which intentionally tolerates a short connection-error run. A
	// non-error tail clears the bubble dedup so a later error is a fresh
	// artifact. This never writes agent_outbox.
	if count == 0 {
		m.turnErrorSurfaces.Delete(sess.WindowID)
	} else {
		m.surfaceTurnErrorBubble(sess, lastID, at, message, allConnection)
	}

	// Connection errors are retried every ~10s, so three consecutive entries
	// separate a sustained outage from one blip. A non-connection terminal
	// error (429/provider/model failure) is not a retry cadence: the runner
	// may stop after one, and waiting for three leaves the round in the 30m
	// freeze/respawn loop MAQ-447 exists to remove. One is the signal.
	threshold := connectionErrorThreshold
	if !allConnection && count > 0 {
		threshold = 1
	}
	if count < threshold {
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
	cause := pipeline.CauseLLMError
	if allConnection {
		cause = pipeline.CauseEgressLoss
	}

	if allConnection {
		log.Printf("monitor: LLM connection-error run detected window=%s agent=%s task=%s role=%s count=%d last=%s — guest egress upstream unreachable; early signal emitted before the freeze watchdog",
			sess.WindowID, agentID, taskID, role, count, lastID)
	} else {
		log.Printf("monitor: LLM terminal-error run detected window=%s agent=%s task=%s role=%s count=%d last=%s message=%q — the runner stopped on an error; early signal emitted before the freeze watchdog",
			sess.WindowID, agentID, taskID, role, count, lastID, message)
	}

	note := ""
	if allConnection {
		note = "connection-error: " + role + " accumulated " + itoa(count) +
			" consecutive assistant `Connection error` entries with zero tokens; guest egress upstream unreachable (last entry " + lastID + ")"
	} else {
		note = "agent-error: " + role + " accumulated " + itoa(count) +
			" consecutive assistant entries with stopReason=error and zero tokens; the runner stopped without the completion verb (last entry " + lastID + ")"
		if strings.TrimSpace(message) != "" {
			note += "; last error: " + message
		}
	}
	// MAQ-427/MAQ-447: the cause is the hand-off to the pipeline's infra-error
	// pass. It retires the leg immediately and re-drives it on the same
	// round/episode, then stops the task as an explicit infrastructure failure
	// once the role's budget is spent instead of letting the freeze watchdog
	// burn the respawn budget into a misleading round-cap park.
	if _, err := m.pool.Exec(ctx, `
		INSERT INTO task_context (task_id, agent_id, kind, content, cause)
		VALUES ($1, $2, 'observation', $3, $4)
	`, taskID, agentID, note, cause); err != nil {
		log.Printf("monitor: llm-error journal agent=%s task=%s cause=%s: %v", agentID, taskID, cause, err)
	}
	redrive := "The pipeline will retire this leg and re-drive it on the same round/episode; after " + itoa(pipeline.InfraRedriveCapFromEnv()) + " infra re-drive(s) the task stops as an infrastructure failure instead of parking it at the round cap."
	if role == pipeline.WorkerRole || role == pipeline.HealerRole {
		redrive = "The pipeline will retire this leg and requeue the claim for up to " + itoa(pipeline.ImplementorInfraRedriveCapFromEnv()) + " infra re-drives; after that the task stops as an infrastructure failure instead of parking it at the round cap."
	}
	if allConnection {
		pipeline.NotifyTaskf(ctx, m.pool, taskID,
			"⚠️ LLM connection error — %s: %s is retrying its LLM call inside the sandbox VM — %d consecutive `Connection error` turns with zero tokens. %s Check the VM's serial.log for `egress: host dial`.",
			pipeline.TaskTitle(ctx, m.pool, taskID), role, count, redrive)
	} else {
		pipeline.NotifyTaskf(ctx, m.pool, taskID,
			"⚠️ LLM error — %s: %s stopped on %d consecutive assistant errors with zero tokens (%s). %s",
			pipeline.TaskTitle(ctx, m.pool, taskID), role, count, message, redrive)
	}
}

// surfaceTurnErrorBubble emits the MAQ-517 dashboard-only "turn ended with
// error" artifact. It runs on every transcript growth that finds a terminal
// error at the tail and dedups per window on the error entry id, so a retry
// loop cannot spam the dashboard. Freshness matches the error-run detector:
// stale backlog replays stay silent. The sink receives an AgentEventTurnError;
// OutboxSink deliberately formats it as empty, keeping agent_outbox (and thus
// watchdog liveness) untouched.
func (m *Monitor) surfaceTurnErrorBubble(sess ActiveSession, lastID string, at time.Time, message string, allConnection bool) {
	if m.sink == nil || lastID == "" {
		return
	}
	if v, ok := m.turnErrorSurfaces.Load(sess.WindowID); ok && v == lastID {
		return // same error entry already surfaced
	}
	fresh := 3 * m.pollInterval
	if fresh < connectionErrorFresh {
		fresh = connectionErrorFresh
	}
	if !at.IsZero() && time.Since(at) > fresh {
		return // backlog replay, not a live terminal error
	}
	if m.pool == nil {
		return // cannot attribute the bubble to an agent
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	agentID, err := resolveAgentFromWindow(ctx, m.pool, sess.WindowID)
	if err != nil || agentID == "" {
		return
	}
	// Re-check after the DB round-trip: a concurrent poll may have surfaced
	// the same entry while this one was resolving the agent.
	if v, ok := m.turnErrorSurfaces.Load(sess.WindowID); ok && v == lastID {
		return
	}
	m.turnErrorSurfaces.Store(sess.WindowID, lastID)

	if strings.TrimSpace(message) == "" {
		if allConnection {
			message = "Connection error"
		} else {
			message = "terminal error (transcript carried no errorMessage)"
		}
	}
	m.sink.Emit(AgentEvent{
		WindowID:  sess.WindowID,
		AgentID:   agentID,
		Kind:      AgentEventTurnError,
		Role:      "assistant",
		MessageID: lastID,
		Text:      message,
		IsError:   true,
		ChatID:    0, // DB-only pass contract, though OutboxSink ignores this kind
	})
	log.Printf("monitor: turn-error bubble window=%s agent=%s entry=%s message=%q",
		sess.WindowID, agentID, lastID, message)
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
