package gateway

import (
	"net/http"
	"time"
)

// Operator queue read surface (ADR-0017 OC-3, MAQ-477). The page renders the
// shared needs-human dataset from dashNeedsHumanSourceCTE — the exact source
// the Fleet Pulse "Needs human" tile counts — instead of only the watcher
// mirror. The watcher still maintains operator_queue_state locally; the union
// also exposes pending_approval tasks and open operator_cards so a card that
// never became a queue row cannot silently inflate the pill while the page
// says "no human action pending". Read-only; the UI tier holds no DSN.

type dashOperatorCard struct {
	Source      string   `json:"source"`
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
	rows, err := s.pool.Query(r.Context(), dashNeedsHumanSourceCTE+`
		SELECT source, issue_id, issue_key, title, url, board_state,
		       pipeline_label, queued_at, last_event_at, last_event
		FROM needs_human
		ORDER BY queued_at ASC, issue_key ASC`)
	if err != nil {
		writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return err
	}
	defer rows.Close()

	cards := []dashOperatorCard{}
	for rows.Next() {
		var c dashOperatorCard
		var pipelineLabel bool
		var queuedAt, lastEventAt time.Time
		if err := rows.Scan(&c.Source, &c.IssueID, &c.IssueKey, &c.Title, &c.URL,
			&c.BoardState, &pipelineLabel, &queuedAt, &lastEventAt,
			&c.LastEvent); err != nil {
			writeNoStore(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return err
		}
		c.Labels = []string{"operator"}
		if pipelineLabel {
			c.Labels = append(c.Labels, "pipeline/heal")
		}
		// The non-queue legs are the dataset-honesty fix: label each row with
		// its source (queue/card/task) so the Operator page exposes the same
		// breakdown the pill counts.
		if c.Source != "queue" {
			c.Labels = append(c.Labels, c.Source)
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
