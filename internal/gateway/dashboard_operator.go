package gateway

import (
	"net/http"
	"time"
)

// Operator queue read surface (ADR-0017 OC-3, mirrored from the Next.js
// /api/operator handler). The watcher maintains operator_queue_state locally;
// this endpoint is a thin, read-only projection of that mirror and never calls
// Linear. It lives in the gateway for the same reason as the other dashboard
// reads: the UI tier holds no DSN.

type dashOperatorCard struct {
	IssueID     string   `json:"issue_id"`
	IssueKey    string   `json:"issue_key"`
	Title       string   `json:"title"`
	URL         string   `json:"url"`
	BoardState  string   `json:"board_state"`
	Labels      []string `json:"labels"`
	QueuedAt    string   `json:"queued_at"`
	LastEventAt string   `json:"last_event_at"`
	LastEvent   string   `json:"last_event"`
}

func (s *Server) handleDashOperator(w http.ResponseWriter, r *http.Request, _ *Client) error {
	rows, err := s.pool.Query(r.Context(), `
		SELECT q.issue_id, q.issue_key, q.title, q.url, q.board_state,
		       q.operator_label, q.pipeline_label,
		       COALESCE(q.queued_at, q.entry_announced_at, q.last_seen_at) AS queued_at,
		       GREATEST(
		         COALESCE(q.queued_at, q.entry_announced_at, q.last_seen_at),
		         COALESCE(q.entry_announced_at, q.queued_at, q.last_seen_at),
		         COALESCE(q.last_ping_at, q.queued_at, q.entry_announced_at, q.last_seen_at)
		       ) AS last_event_at,
		       CASE
		         WHEN q.last_ping_at IS NOT NULL
		          AND q.last_ping_at >= COALESCE(
		                GREATEST(q.queued_at, q.entry_announced_at),
		                q.last_ping_at
		              )
		         THEN 'aging re-ping'
		         WHEN q.entry_announced_at IS NOT NULL
		          AND (q.queued_at IS NULL OR q.entry_announced_at >= q.queued_at)
		         THEN 'queue-entry'
		         WHEN q.queued_at IS NOT NULL
		         THEN 'queue-entry'
		         ELSE 'observed'
		       END AS last_event
		FROM operator_queue_state q
		LEFT JOIN ticket_issue_map m ON m.issue_id = q.issue_id
		LEFT JOIN tasks t ON t.id = m.task_id
		WHERE q.operator_label = TRUE
		  AND q.active = TRUE
		  AND q.closed_at IS NULL
		  -- MAQ-445 snooze: a deferred decision disappears from the operator
		  -- queue until its fixed-24h timestamp passes.
		  AND (t.operator_snoozed_until IS NULL OR t.operator_snoozed_until <= NOW())
		ORDER BY COALESCE(q.queued_at, q.entry_announced_at, q.last_seen_at) ASC,
		         q.issue_key ASC`)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()

	cards := []dashOperatorCard{}
	for rows.Next() {
		var c dashOperatorCard
		var operatorLabel, pipelineLabel bool
		var queuedAt, lastEventAt time.Time
		if err := rows.Scan(&c.IssueID, &c.IssueKey, &c.Title, &c.URL,
			&c.BoardState, &operatorLabel, &pipelineLabel, &queuedAt,
			&lastEventAt, &c.LastEvent); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		c.Labels = []string{"operator"}
		if pipelineLabel {
			c.Labels = append(c.Labels, "pipeline/heal")
		}
		c.QueuedAt = iso(queuedAt)
		c.LastEventAt = iso(lastEventAt)
		cards = append(cards, c)
	}
	if err := rows.Err(); err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	writeNoStore(w, http.StatusOK, map[string]any{"cards": cards})
	return nil
}
