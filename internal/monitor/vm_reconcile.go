package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/state"
)

// ReconcileVMHistory is the monitor-boot repair pass for MAQ-443. VM mirrors
// are consumed destructively by a byte offset, so a state watermark that ran
// ahead of agent_outbox (the pre-persist-before-advance bug, or a crash
// between read and write) leaves intact transcript bytes that no one will
// read again. For every tracked VM mirror this pass:
//
//  1. parses the whole mirror with the same VM source/parsers;
//  2. seeds the replay ledger from text already present in agent_outbox
//     (legacy rows predate the ledger — this avoids re-writing healthy
//     history on the first boot after the upgrade);
//  3. if any outbox-worthy message is still unpersisted, drops the matched
//     history rows and their ledger entries and resets the watermark to zero.
//     The normal poll then rebuilds the mirror history in chronological
//     order; the ledger skips anything that was not part of this repair.
//
// Resetting is idempotent: a fully persisted mirror seeds/validates and is
// left untouched; a lost one is replayed exactly once.
func ReconcileVMHistory(ctx context.Context, pool *pgxpool.Pool, runDir string, ms *state.MonitorState) error {
	if pool == nil || ms == nil || runDir == "" {
		return nil
	}
	src := NewVMSource(runDir, ms)
	for _, sess := range src.DiscoverSessions() {
		if err := reconcileVMSession(ctx, pool, src, sess, ms); err != nil {
			log.Printf("monitor reconcile: %s: %v", sess.Key, err)
		}
	}
	return nil
}

func reconcileVMSession(ctx context.Context, pool *pgxpool.Pool, src *VMSource, sess ActiveSession, ms *state.MonitorState) error {
	tracked, ok := ms.GetTracked(sess.Key)
	if !ok || tracked.LastByteOffset <= 0 {
		return nil // untracked/zero offset already replays from the start
	}
	newest, ok := src.newestMirror(sess.WindowID)
	if !ok {
		return nil
	}

	// Reconcile the tracked file. On rotation the newest mirror is a new
	// session; the old file is the one whose watermark can still hide
	// unpersisted history. If the old file is gone there is nothing left to
	// recover from it.
	path := newest
	if tracked.FilePath != "" && tracked.FilePath != newest {
		if _, err := os.Stat(tracked.FilePath); err != nil {
			return nil
		}
		path = tracked.FilePath
	}

	agentID, err := resolveAgentFromWindow(ctx, pool, sess.WindowID)
	if err != nil {
		return fmt.Errorf("resolve agent: %w", err)
	}
	if agentID == "" {
		return nil
	}

	// Parse the mirror from zero through the same source implementation.
	// A throwaway parser keeps pending tool-pair state out of the live poll.
	parser := NewVMSource(src.root, state.NewMonitorState())
	entries, _, err := parser.readMirror(ActiveSession{Key: "reconcile:" + sess.Key, WindowID: sess.WindowID}, path, 0, false)
	if err != nil {
		return fmt.Errorf("parse mirror: %w", err)
	}

	rows, err := existingOutboxRows(ctx, pool, agentID)
	if err != nil {
		return fmt.Errorf("read outbox: %w", err)
	}
	ledger, err := persistedLedger(ctx, pool, sess.Key)
	if err != nil {
		return fmt.Errorf("read ledger: %w", err)
	}

	missing := false
	// Existing outbox rows may contain the same rendered text more than once;
	// match exact entries at row/segment boundaries so a repeated message is
	// not mistaken for a persisted duplicate of itself, and "resposta 1" is
	// never adopted because "resposta 10" happens to contain it.
	used := make(map[string]int)
	matchedRows := make(map[string]bool)
	adopted := make(map[string]bool)
	resetLedger := make(map[string]bool)
	for _, pe := range entries {
		ev := buildAgentEvent(sess.WindowID, agentID, 0, 0, 0, pe)
		ev.SourceKey = sess.Key
		text := outboxTextForEvent(ev)
		if strings.TrimSpace(text) == "" {
			continue // user echo / standalone tool event — never an outbox row
		}
		rowID, found := findOutboxOccurrence(rows, text, used[text])
		if pe.MessageID == "" {
			// Without an id replay cannot be made idempotent. Treat it as
			// consumed when its text is visibly present; otherwise leave the
			// watermark alone rather than risk duplicating the whole history.
			if !found {
				log.Printf("monitor reconcile: %s message without id not found in outbox; skipping reset", sess.Key)
				return nil
			}
			used[text]++
			matchedRows[rowID] = true
			continue
		}
		if ledger[pe.MessageID] {
			if found {
				used[text]++
				matchedRows[rowID] = true
				resetLedger[pe.MessageID] = true
			}
			continue
		}
		// Legacy (pre-ledger) outbox rows: adopt a message whose exact
		// rendered text is already present. This makes the one-off reset of
		// an old partial history safe on an upgraded database.
		if found {
			used[text]++
			matchedRows[rowID] = true
			adopted[pe.MessageID] = true
			continue
		}
		missing = true
	}

	if !missing {
		for messageID := range adopted {
			if _, err := pool.Exec(ctx, `
				INSERT INTO monitor_persisted_messages (source_key, message_id, agent_id)
				VALUES ($1, $2, $3)
				ON CONFLICT (source_key, message_id) DO NOTHING
			`, sess.Key, messageID, agentID); err != nil {
				return fmt.Errorf("seed ledger %s: %w", messageID, err)
			}
		}
		return nil
	}

	// Appending the missing prefix after an already-persisted tail would
	// reorder the chat. Drop the matched history rows and their ledger
	// entries instead, then replay the mirror from zero: the recovered rows
	// land in transcript order and no matched message is written twice.
	if len(matchedRows) > 0 {
		ids := make([]string, 0, len(matchedRows))
		for id := range matchedRows {
			ids = append(ids, id)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM agent_outbox WHERE id::text = ANY($1::text[])`, ids); err != nil {
			return fmt.Errorf("delete replay rows: %w", err)
		}
	}
	for messageID := range adopted {
		resetLedger[messageID] = true // not inserted yet, harmless if absent
	}
	if len(resetLedger) > 0 {
		ids := make([]string, 0, len(resetLedger))
		for id := range resetLedger {
			ids = append(ids, id)
		}
		if _, err := pool.Exec(ctx, `
			DELETE FROM monitor_persisted_messages
			WHERE source_key = $1 AND message_id = ANY($2::text[])
		`, sess.Key, ids); err != nil {
			return fmt.Errorf("reset replay ledger: %w", err)
		}
	}

	log.Printf("monitor reconcile: %s watermark=%d commands replay (mirror history not fully persisted)", sess.Key, tracked.LastByteOffset)
	ms.UpdateOffset(sess.Key, tracked.SessionID, path, 0)
	return nil
}

type outboxRow struct {
	ID   string
	Text string
}

// existingOutboxRows reads the display text of every agent_outbox row for an
// agent, in creation order. Only used to adopt pre-ledger rows during boot
// reconciliation.
func existingOutboxRows(ctx context.Context, pool *pgxpool.Pool, agentID string) ([]outboxRow, error) {
	rows, err := pool.Query(ctx,
		`SELECT id::text, content FROM agent_outbox WHERE agent_id = $1 ORDER BY created_at ASC, id ASC`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var id string
		var content []byte
		if err := rows.Scan(&id, &content); err != nil {
			return nil, err
		}
		var c struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(content, &c) == nil && c.Text != "" {
			out = append(out, outboxRow{ID: id, Text: c.Text})
		}
	}
	return out, rows.Err()
}

// existingOutboxText concatenates the display text of every agent_outbox row
// for an agent.
func existingOutboxText(ctx context.Context, pool *pgxpool.Pool, agentID string) (string, error) {
	rows, err := existingOutboxRows(ctx, pool, agentID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, row := range rows {
		b.WriteString(row.Text)
		b.WriteString("\n\n")
	}
	return b.String(), nil
}

// countDelimitedOccurrences counts exact entry occurrences in one outbox
// row. OutboxSink joins a batch's entries with "\n\n", so a match must begin
// at the start of the row or just after that separator, and end at the end of
// the row or just before it. This is what prevents a short message from
// matching inside a longer one ("ok" in "okay", "resposta 1" in "resposta 10").
func countDelimitedOccurrences(haystack, needle string) int {
	if needle == "" {
		return 0
	}
	count := 0
	for from := 0; from <= len(haystack)-len(needle); {
		i := strings.Index(haystack[from:], needle)
		if i < 0 {
			break
		}
		i += from
		j := i + len(needle)
		startOK := i == 0 || (i >= 2 && haystack[i-2:i] == "\n\n")
		endOK := j == len(haystack) || (j+2 <= len(haystack) && haystack[j:j+2] == "\n\n")
		if startOK && endOK {
			count++
			from = j
		} else {
			from = i + 1
		}
	}
	return count
}

// findOutboxOccurrence returns the row holding the skip-th occurrence of
// text, consuming earlier occurrences in creation order.
func findOutboxOccurrence(rows []outboxRow, text string, skip int) (string, bool) {
	for _, row := range rows {
		n := countDelimitedOccurrences(row.Text, text)
		if skip >= n {
			skip -= n
			continue
		}
		return row.ID, true
	}
	return "", false
}

func persistedLedger(ctx context.Context, pool *pgxpool.Pool, sourceKey string) (map[string]bool, error) {
	rows, err := pool.Query(ctx,
		`SELECT message_id FROM monitor_persisted_messages WHERE source_key = $1`, sourceKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
