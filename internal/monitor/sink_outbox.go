package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/mailbox"
	"github.com/maquinista-labs/maquinista/internal/render"
)

// outboxBufferedEntry is one display entry waiting for the per-window flush.
// MessageID/SourceKey make the write idempotent across monitor restarts.
type outboxBufferedEntry struct {
	text      string
	sourceKey string
	messageID string
}

type OutboxSink struct {
	pool    *pgxpool.Pool
	amap    *mailbox.ActiveInboxMap
	mu      sync.Mutex
	buffers map[string][]outboxBufferedEntry // windowID → entries for current poll cycle
}

func NewOutboxSink(pool *pgxpool.Pool, amap *mailbox.ActiveInboxMap) *OutboxSink {
	return &OutboxSink{pool: pool, amap: amap, buffers: make(map[string][]outboxBufferedEntry)}
}

func (s *OutboxSink) Name() string { return "outbox" }

// chatToolEmoji mirrors TOOL_EMOJI in conversation-view.tsx so the stored
// bubble already carries a per-tool icon (Chats feed previews see it too).
func chatToolEmoji(name string) string {
	switch strings.ToLower(name) {
	case "bash", "computer":
		return "🖥"
	case "edit_file", "edit", "write_file", "write":
		return "✏️"
	case "read_file", "read":
		return "📄"
	case "list_files", "list", "ls":
		return "📂"
	case "glob", "find":
		return "📁"
	case "task":
		return "📋"
	case "web_search", "websearch":
		return "🔍"
	case "web_fetch", "webfetch":
		return "🌐"
	case "grep":
		return "🔎"
	default:
		return "🔮"
	}
}

func formatToolUseForOutbox(toolName, toolInput string) string {
	if toolInput == "" {
		return chatToolEmoji(toolName) + " **" + toolName + "**"
	}
	// Trim long inputs to keep rows readable.
	preview := toolInput
	if len(preview) > 200 {
		preview = preview[:200] + "…"
	}
	return chatToolEmoji(toolName) + " **" + toolName + "**\n```\n" + preview + "\n```"
}

// outboxResultPreviewLines is how many result lines a tool bubble shows before
// collapsing the tail into an "… +N lines" affordance.
const outboxResultPreviewLines = 6

func formatToolResultForOutbox(toolName, text string, isError bool) string {
	prefix := "✓"
	if isError {
		prefix = "✗"
	}
	preview := outboxResultPreview(text)
	if preview == "" {
		return prefix + " " + toolName
	}
	return prefix + " **" + toolName + "**\n```\n" + preview + "\n```"
}

// outboxResultPreview keeps the first few lines and appends "… +N lines" when
// the output continues, instead of dumping a wall of tool output into the chat.
func outboxResultPreview(text string) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	remaining := 0
	if len(lines) > outboxResultPreviewLines {
		remaining = len(lines) - outboxResultPreviewLines
		lines = lines[:outboxResultPreviewLines]
	}
	preview := strings.Join(lines, "\n")
	runes := []rune(preview)
	if len(runes) > 800 {
		preview = string(runes[:800]) + "…"
	}
	if remaining > 0 {
		preview += fmt.Sprintf("\n… +%d lines", remaining)
	}
	return preview
}

// outboxTextForEvent is the single formatter used by both the live sink and
// the boot-time reconciliation seeding. An empty result means the event is
// not part of the persistent chat history.
func outboxTextForEvent(e AgentEvent) string {
	switch e.Kind {
	case AgentEventText:
		if e.Role != "assistant" {
			return ""
		}
		return render.FormatChatText(render.FormatText(e.Text))
	case AgentEventThinking:
		if e.Role != "assistant" {
			return ""
		}
		return render.FormatChatThinking(e.Text)
	case AgentEventToolPaired:
		// Only write when both tool_use and tool_result are available (paired).
		// Standalone AgentEventToolUse is skipped to avoid a duplicate: when the
		// paired event arrives in the next cycle, it would write the same tool call
		// again, producing two outbox bubbles for a single tool invocation.
		return render.StripExpQuoteMarkers(
			formatToolUseForOutbox(e.ToolName, e.ToolInput) +
				"\n\n" + formatToolResultForOutbox(e.ToolName, e.Text, e.IsError))
	default:
		return ""
	}
}

func (s *OutboxSink) Handle(e AgentEvent) {
	// Only fire on the DB-only pass (chatID=0).
	if e.ChatID != 0 {
		return
	}
	if s.pool == nil || e.AgentID == "" {
		return
	}

	text := outboxTextForEvent(e)
	if text == "" {
		return
	}

	sourceKey := e.SourceKey
	if sourceKey == "" {
		sourceKey = e.WindowID
	}

	// Buffer text per window — flush writes it as a single outbox row.
	// Buffer by WindowID — must match the key used in FlushSession.
	s.mu.Lock()
	s.buffers[e.WindowID] = append(s.buffers[e.WindowID], outboxBufferedEntry{
		text:      text,
		sourceKey: sourceKey,
		messageID: e.MessageID,
	})
	s.mu.Unlock()
	log.Printf("outbox sink: buffered kind=%s window=%s agent=%s len=%d", e.Kind, e.WindowID, e.AgentID, len(text))
}

// FlushSession writes all buffered text for the given window as a single
// outbox row, then clears the buffer. Called by MultiSink.FlushSession after
// each session's Pass-2 entries are processed. The boolean-returning variant
// below is the persistence acknowledgement the monitor uses to gate its
// watermark advance.
func (s *OutboxSink) FlushSession(windowID string) {
	s.flushSession(windowID)
}

// FlushSessionAcked flushes and reports whether the batch is durably stored
// (or was already stored by a previous replay).
func (s *OutboxSink) FlushSessionAcked(windowID string) bool {
	return s.flushSession(windowID)
}

func (s *OutboxSink) flushSession(windowID string) bool {
	s.mu.Lock()
	buffered := s.buffers[windowID]
	delete(s.buffers, windowID)
	s.mu.Unlock()

	if len(buffered) == 0 {
		return true
	}

	ctx := context.Background()

	agentID, err := resolveAgentFromWindow(ctx, s.pool, windowID)
	if err != nil {
		log.Printf("outbox sink: resolve agent for window %s: %v", windowID, err)
		return false
	}
	if agentID == "" {
		log.Printf("outbox sink: flush window=%s no agent found — not advancing watermark", windowID)
		return false
	}

	// Replay guard: drop entries whose message id already committed in a
	// previous flush. Anything not in the ledger is written now. A query
	// failure is not an ack — the caller must retry the same batch.
	seen, err := s.persistedIDs(ctx, buffered)
	if err != nil {
		log.Printf("outbox sink: read replay ledger window=%s: %v", windowID, err)
		return false
	}
	entries := make([]outboxBufferedEntry, 0, len(buffered))
	for _, be := range buffered {
		if be.messageID != "" && seen[be.sourceKey+"\x00"+be.messageID] {
			continue
		}
		entries = append(entries, be)
	}
	if len(entries) == 0 {
		log.Printf("outbox sink: flush window=%s all entries already persisted", windowID)
		return true
	}

	parts := make([]string, 0, len(entries))
	for _, be := range entries {
		if strings.TrimSpace(be.text) != "" {
			parts = append(parts, be.text)
		}
	}
	text := strings.Join(parts, "\n\n")
	if strings.TrimSpace(text) == "" {
		return true
	}

	log.Printf("outbox sink: flush window=%s agent=%s entries=%d text_len=%d", windowID, agentID, len(entries), len(text))

	content, err := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
		Role string `json:"role,omitempty"`
	}{Type: "text", Text: text, Role: "assistant"})
	if err != nil {
		log.Printf("outbox sink: marshal: %v", err)
		return false
	}

	var inReplyTo *uuid.UUID
	if s.amap != nil {
		if raw := s.amap.Get(agentID); raw != "" {
			if id, parseErr := uuid.Parse(raw); parseErr == nil {
				inReplyTo = &id
			}
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		log.Printf("outbox sink: begin: %v", err)
		return false
	}
	defer tx.Rollback(ctx)

	outboxID, err := mailbox.AppendOutbox(ctx, tx, mailbox.OutboxMessage{
		AgentID:   agentID,
		InReplyTo: inReplyTo,
		Content:   content,
	})
	if err != nil {
		log.Printf("outbox sink: append: %v", err)
		return false
	}

	// The ledger commit is atomic with the outbox row: either both land or
	// the replay re-emits the batch. Distinct ids only (one message can yield
	// several displayed entries).
	recorded := make(map[string]bool, len(entries))
	for _, be := range entries {
		if be.messageID == "" {
			continue // legacy/source without ids: cannot dedupe, still display
		}
		key := be.sourceKey + "\x00" + be.messageID
		if recorded[key] {
			continue
		}
		recorded[key] = true
		if _, err := tx.Exec(ctx, `
			INSERT INTO monitor_persisted_messages (source_key, message_id, agent_id, outbox_id)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (source_key, message_id) DO NOTHING
		`, be.sourceKey, be.messageID, agentID, outboxID); err != nil {
			log.Printf("outbox sink: record replay id source=%s msg=%s: %v", be.sourceKey, be.messageID, err)
			return false
		}
	}

	if err := tx.Commit(ctx); err != nil {
		log.Printf("outbox sink: commit: %v", err)
		return false
	}
	log.Printf("outbox sink: wrote row agent=%s text_len=%d", agentID, len(text))
	return true
}

// persistedIDs returns the source/message pairs already in the replay ledger.
func (s *OutboxSink) persistedIDs(ctx context.Context, entries []outboxBufferedEntry) (map[string]bool, error) {
	seen := make(map[string]bool)
	keys := make([]string, 0, len(entries))
	ids := make([]string, 0, len(entries))
	dedup := make(map[string]bool, len(entries))
	for _, be := range entries {
		if be.messageID == "" {
			continue
		}
		k := be.sourceKey + "\x00" + be.messageID
		if dedup[k] {
			continue
		}
		dedup[k] = true
		keys = append(keys, be.sourceKey)
		ids = append(ids, be.messageID)
	}
	if len(keys) == 0 {
		return seen, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT source_key, message_id
		FROM monitor_persisted_messages
		WHERE (source_key, message_id) IN (
			SELECT * FROM unnest($1::text[], $2::text[])
		)
	`, keys, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sourceKey, messageID string
		if err := rows.Scan(&sourceKey, &messageID); err != nil {
			return nil, err
		}
		seen[sourceKey+"\x00"+messageID] = true
	}
	return seen, rows.Err()
}
