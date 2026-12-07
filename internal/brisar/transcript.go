package brisar

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The synthetic transcript is the bridge's half of the runner contract
// (ADR-0014 §runner contract): one JSONL per pane epoch, three lines per
// turn — system, user, assistant — so the monitor's BridgeSource and the
// outbox sink work unmodified. The format is the bridge's own, shaped
// after pi's (type:"message" entries with a flat role), parsed only by
// internal/monitor/source_bridge.go. Nothing upstream knows it exists.
//
// Line shapes:
//
//	{"type":"session","session_id":…,"agent_id":…,"tenant_id":…,"timestamp":…}
//	{"type":"message","seq":1,"role":"system","text":…,"timestamp":…}
//	{"type":"message","seq":2,"role":"user","text":…,"timestamp":…}
//	{"type":"message","seq":3,"role":"assistant","text":…,"model":…,
//	 "usage":{…},"error":false,"brain_ms":…,"timestamp":…}
//
// An assistant line with error:true carries the honest refusal text (it
// names the rule) and is still relayed — a silent failure would look like
// a freeze upstream. The tenant token NEVER enters any line.

// TranscriptPath returns the live transcript path for an agent:
// <dir>/<agentID>.jsonl. The path is deterministic — the BridgeSource
// binds by agents.id, never by mtime races (the pi lesson).
func TranscriptPath(dir, agentID string) string {
	return filepath.Join(dir, agentID+".jsonl")
}

// sessionLine is the first line of a transcript (one per pane epoch).
type sessionLine struct {
	Type      string `json:"type"` // "session"
	SessionID string `json:"session_id"`
	AgentID   string `json:"agent_id"`
	TenantID  string `json:"tenant_id,omitempty"`
	Timestamp string `json:"timestamp"`
}

// messageLine is one synthetic message entry.
type messageLine struct {
	Type      string `json:"type"` // "message"
	Seq       int64  `json:"seq"`
	Role      string `json:"role"` // system | user | assistant
	Text      string `json:"text"`
	Model     string `json:"model,omitempty"`
	Usage     *Usage `json:"usage,omitempty"`
	Error     bool   `json:"error,omitempty"`
	BrainMS   int64  `json:"brain_ms,omitempty"`
	Timestamp string `json:"timestamp"`
}

// TranscriptWriter appends synthetic turns to an agent's JSONL transcript.
type TranscriptWriter struct {
	mu       sync.Mutex
	path     string
	session  string
	agentID  string
	tenantID string
	seq      int64
	started  bool
}

// NewTranscriptWriter creates a writer for the agent's transcript under
// dir. The session id is minted per pane epoch; a pre-existing live file
// is rotated to <agentID>.prev.jsonl (exactly one rollback copy — the
// audit trail stays bounded and the live path stays deterministic).
func NewTranscriptWriter(dir, agentID, tenantID string) (*TranscriptWriter, error) {
	if agentID == "" {
		return nil, fmt.Errorf("brisar: transcript writer needs AGENT_ID")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("brisar: transcript dir %s: %w", dir, err)
	}
	path := TranscriptPath(dir, agentID)
	if _, err := os.Stat(path); err == nil {
		prev := filepath.Join(dir, agentID+".prev.jsonl")
		_ = os.Remove(prev)
		if err := os.Rename(path, prev); err != nil {
			return nil, fmt.Errorf("brisar: rotate %s: %w", path, err)
		}
	}
	return &TranscriptWriter{
		path:     path,
		session:  newSessionID(),
		agentID:  agentID,
		tenantID: tenantID,
	}, nil
}

// newSessionID mints a pane-epoch session id. Deterministic enough for
// binding; uuid formatting without the dependency the bridge must not
// carry (the guest build stays stdlib-only).
func newSessionID() string {
	now := time.Now()
	return fmt.Sprintf("b%s-%010d", now.UTC().Format("20060102T150405"), now.UnixNano()%1_000_000_000)
}

// Path returns the live transcript path.
func (w *TranscriptWriter) Path() string { return w.path }

// SessionID returns the pane-epoch session id.
func (w *TranscriptWriter) SessionID() string { return w.session }

// Start writes the session header line. Called by the REPL on boot and by
// the one-shot mode before its first turn.
func (w *TranscriptWriter) Start() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return nil
	}
	line := sessionLine{
		Type:      "session",
		SessionID: w.session,
		AgentID:   w.agentID,
		TenantID:  w.tenantID,
		Timestamp: nowRFC3339(),
	}
	if err := w.append(line); err != nil {
		return err
	}
	w.started = true
	return nil
}

// RecordSystem writes the synthetic system entry for a turn (the persona
// marker the monitor's parser skips but the audit trail keeps).
func (w *TranscriptWriter) RecordSystem(text string) error {
	return w.record("system", text, TurnReply{}, 0, false)
}

// RecordUser writes the user entry (the turn prompt, verbatim).
func (w *TranscriptWriter) RecordUser(text string) error {
	return w.record("user", text, TurnReply{}, 0, false)
}

// RecordAssistant writes the assistant entry (the brain's reply). isError
// marks an honest bridge refusal (brain down, guard trip); the text names
// the rule and is still relayed so the turn closes visibly.
func (w *TranscriptWriter) RecordAssistant(text string, rep TurnReply, brainMS int64, isError bool) error {
	return w.record("assistant", text, rep, brainMS, isError)
}

func (w *TranscriptWriter) record(role, text string, rep TurnReply, brainMS int64, isError bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.started {
		if err := w.startLocked(); err != nil {
			return err
		}
	}
	w.seq++
	line := messageLine{
		Type:      "message",
		Seq:       w.seq,
		Role:      role,
		Text:      text,
		Timestamp: nowRFC3339(),
	}
	if role == "assistant" {
		line.Model = rep.Model
		line.Error = isError
		line.BrainMS = brainMS
		if rep.Usage != (Usage{}) {
			u := rep.Usage
			line.Usage = &u
		}
	}
	return w.append(line)
}

func (w *TranscriptWriter) startLocked() error {
	line := sessionLine{
		Type:      "session",
		SessionID: w.session,
		AgentID:   w.agentID,
		TenantID:  w.tenantID,
		Timestamp: nowRFC3339(),
	}
	if err := w.append(line); err != nil {
		return err
	}
	w.started = true
	return nil
}

// append writes one JSON line, append + newline, single Write — the
// monitor's hold-back rule treats a write without the trailing newline as
// mid-append, so the newline is part of the same call.
func (w *TranscriptWriter) append(v any) error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("brisar: open transcript %s: %w", w.path, err)
	}
	defer f.Close()
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("brisar: marshal transcript line: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("brisar: append transcript %s: %w", w.path, err)
	}
	return nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339Nano) }
