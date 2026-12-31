package monitor

import (
	"context"
	"encoding/json"
	"log"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

type ToolEventSink struct{ pool *pgxpool.Pool }

func NewToolEventSink(pool *pgxpool.Pool) *ToolEventSink { return &ToolEventSink{pool: pool} }

func (s *ToolEventSink) Name() string { return "tool_event" }

func (s *ToolEventSink) Handle(e AgentEvent) {
	// Only fire on the DB-only pass (chatID=0).
	if e.ChatID != 0 {
		return
	}
	if s.pool == nil || e.AgentID == "" {
		return
	}
	if e.IsStale {
		return
	}

	// Reject ordinary text events before resolving the window to an agent:
	// they can never produce a tool_event notification, and the DB lookup
	// was pure overhead on every non-tool transcript entry.
	if e.Kind != AgentEventTurnError && e.ToolUseID == "" {
		return
	}

	ctx := context.Background()

	// Resolve window ID to logical agent ID.
	agentID, err := resolveAgentFromWindow(ctx, s.pool, e.AgentID)
	if err != nil {
		log.Printf("tool_event sink: resolve agent for window %s: %v", e.AgentID, err)
		return
	}
	if agentID == "" {
		return
	}

	switch e.Kind {
	case AgentEventTurnError:
		// MAQ-517: dashboard-only system bubble; conversation rendering
		// listens for this type on the same tool_event transport channel.
		if strings.TrimSpace(e.Text) != "" {
			s.notifyTurnError(ctx, agentID, e.MessageID, e.Text)
		}
	case AgentEventToolPaired:
		// Both tool_use + tool_result seen in the same poll cycle (already completed).
		// Only emit tool_result (with tool_input included) so the frontend can either
		// match a prior running entry from a cross-cycle tool_use, or create a new
		// done entry directly. Emitting tool_use here would create a duplicate when
		// a live tool_use was already emitted in the previous cycle.
		s.notify(ctx, agentID, "tool_result", e.ToolName, e.ToolUseID, e.ToolInput, e.Text, e.IsError)
	case AgentEventToolUse:
		s.notify(ctx, agentID, "tool_use", e.ToolName, e.ToolUseID, e.ToolInput, "", false)
	case AgentEventToolResult:
		s.notify(ctx, agentID, "tool_result", e.ToolName, e.ToolUseID, "", e.Text, e.IsError)
	}
}

func (s *ToolEventSink) notifyTurnError(ctx context.Context, agentID, entryID, message string) {
	if len(message) > 500 {
		message = message[:500] + "…"
	}
	payload, _ := json.Marshal(map[string]any{
		"agent_id": agentID,
		"type":     "turn_error",
		"entry_id": entryID,
		"message":  message,
		"text":     message,
		"is_error": true,
	})
	if _, err := s.pool.Exec(ctx, "SELECT pg_notify($1, $2)", "tool_event", string(payload)); err != nil {
		log.Printf("tool_event sink: pg_notify turn_error: %v", err)
	}
}

func (s *ToolEventSink) notify(ctx context.Context, agentID, typ, name, useID, input, text string, isError bool) {
	// Truncate long content to avoid bloated pg_notify payloads.
	if len(input) > 300 {
		input = input[:300] + "…"
	}
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	payload, _ := json.Marshal(map[string]any{
		"agent_id":    agentID,
		"type":        typ,
		"tool_name":   name,
		"tool_use_id": useID,
		"tool_input":  input,
		"text":        text,
		"is_error":    isError,
	})
	if _, err := s.pool.Exec(ctx, "SELECT pg_notify($1, $2)", "tool_event", string(payload)); err != nil {
		log.Printf("tool_event sink: pg_notify: %v", err)
	}
}
