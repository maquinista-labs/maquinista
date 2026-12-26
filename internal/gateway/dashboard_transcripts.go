package gateway

// ADR-0032 read path: the dashboard never touches Postgres. The router
// reaches these two thin reads with dashboard:read; both are scoped to one
// agent and return no credential or gateway token.

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	defaultTranscriptPageSize = 20
	maxTranscriptPageSize     = 100
)

type dashTranscript struct {
	ID            string  `json:"id"`
	AgentID       string  `json:"agent_id"`
	TaskID        *string `json:"task_id"`
	Runner        string  `json:"runner"`
	Round         *int    `json:"round"`
	Path          string  `json:"path"`
	ByteSize      int64   `json:"byte_size"`
	SHA256        string  `json:"sha256"`
	CapturedAt    string  `json:"captured_at"`
	CaptureReason string  `json:"capture_reason"`
}

// handleDashAgentTranscripts lists persisted transcript versions for an
// agent, newest first. Content is deliberately omitted from the list. The
// list is bounded (ADR-0032 R1): a long-running agent can accumulate hundreds
// of versions, so the UI pages through them instead of rendering every chip.
func (s *Server) handleDashAgentTranscripts(w http.ResponseWriter, r *http.Request, _ *Client, id string) error {
	limit := queryInt(r, "limit", defaultTranscriptPageSize)
	if limit <= 0 {
		limit = defaultTranscriptPageSize
	}
	if limit > maxTranscriptPageSize {
		limit = maxTranscriptPageSize
	}
	offset := queryInt(r, "offset", 0)
	if offset < 0 {
		offset = 0
	}

	rows, err := s.pool.Query(r.Context(), `
		SELECT id::text, agent_id, task_id, runner, round, path, byte_size,
		       sha256, captured_at, capture_reason
		FROM transcripts
		WHERE agent_id = $1
		ORDER BY captured_at DESC, id DESC
		LIMIT $2 OFFSET $3
	`, id, limit+1, offset)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	defer rows.Close()

	out := []dashTranscript{}
	for rows.Next() {
		var t dashTranscript
		var capturedAt time.Time
		if err := rows.Scan(&t.ID, &t.AgentID, &t.TaskID, &t.Runner, &t.Round,
			&t.Path, &t.ByteSize, &t.SHA256, &capturedAt, &t.CaptureReason); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return err
		}
		t.CapturedAt = iso(capturedAt)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	hasMore := len(out) > limit
	if hasMore {
		out = out[:limit]
	}
	writeJSON(w, map[string]any{
		"transcripts": out,
		"limit":       limit,
		"offset":      offset,
		"has_more":    hasMore,
	})
	return nil
}

func queryInt(r *http.Request, key string, fallback int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

// handleDashAgentTranscriptContent returns one captured transcript's raw
// session JSONL (as text) plus its metadata. Scoped by agent id so a
// transcript id can never be read through the wrong agent URL.
func (s *Server) handleDashAgentTranscriptContent(w http.ResponseWriter, r *http.Request, _ *Client, id, transcriptID string) error {
	var t dashTranscript
	var capturedAt time.Time
	var content []byte
	err := s.pool.QueryRow(r.Context(), `
		SELECT id::text, agent_id, task_id, runner, round, path, byte_size,
		       sha256, captured_at, capture_reason, content
		FROM transcripts
		WHERE id = $1 AND agent_id = $2
	`, transcriptID, id).Scan(&t.ID, &t.AgentID, &t.TaskID, &t.Runner, &t.Round,
		&t.Path, &t.ByteSize, &t.SHA256, &capturedAt, &t.CaptureReason, &content)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{
			"error": "transcript not found", "id": transcriptID, "agent_id": id,
		})
		return nil
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return err
	}
	t.CapturedAt = iso(capturedAt)
	writeJSON(w, map[string]any{
		"transcript": t,
		"content":    string(content),
	})
	return nil
}
