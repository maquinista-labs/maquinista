package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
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
//  3. if any outbox-worthy message is still unpersisted, resets the watermark
//     to zero. The normal poll then replays the file and the ledger skips
//     everything that already landed.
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
	path, ok := src.newestMirror(sess.WindowID)
	if !ok {
		return nil
	}
	if tracked.FilePath != "" && tracked.FilePath != path {
		return nil // rotation: ReadNewEntries resets this watermark itself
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
	entries, _, err := parser.ReadNewEntries(ActiveSession{Key: "reconcile:" + sess.Key, WindowID: sess.WindowID}, 0)
	if err != nil {
		return fmt.Errorf("parse mirror: %w", err)
	}

	existing, err := existingOutboxText(ctx, pool, agentID)
	if err != nil {
		return fmt.Errorf("read outbox: %w", err)
	}
	ledger, err := persistedLedger(ctx, pool, sess.Key)
	if err != nil {
		return fmt.Errorf("read ledger: %w", err)
	}

	missing := false
	// Existing outbox rows may contain the same rendered text more than once;
	// count occurrences so a repeated message is not mistaken for a persisted
	// duplicate of itself.
	seededText := make(map[string]int)
	for _, pe := range entries {
		ev := buildAgentEvent(sess.WindowID, agentID, 0, 0, 0, pe)
		ev.SourceKey = sess.Key
		text := outboxTextForEvent(ev)
		if strings.TrimSpace(text) == "" {
			continue // user echo / standalone tool event — never an outbox row
		}
		if pe.MessageID == "" {
			// Without an id replay cannot be made idempotent. Treat it as
			// consumed when its text is visibly present; otherwise leave the
			// watermark alone rather than risk duplicating the whole history.
			if seededText[text] >= strings.Count(existing, text) {
				log.Printf("monitor reconcile: %s message without id not found in outbox; skipping reset", sess.Key)
				return nil
			}
			seededText[text]++
			continue
		}
		if ledger[pe.MessageID] {
			if seededText[text] < strings.Count(existing, text) {
				seededText[text]++
			}
			continue
		}
		// Legacy (pre-ledger) outbox rows: adopt a message whose exact
		// rendered text is already present. This makes the one-off reset of
		// an old partial history safe on an upgraded database.
		if seededText[text] < strings.Count(existing, text) {
			seededText[text]++
			if _, err := pool.Exec(ctx, `
				INSERT INTO monitor_persisted_messages (source_key, message_id, agent_id)
				VALUES ($1, $2, $3)
				ON CONFLICT (source_key, message_id) DO NOTHING
			`, sess.Key, pe.MessageID, agentID); err != nil {
				return fmt.Errorf("seed ledger %s: %w", pe.MessageID, err)
			}
			ledger[pe.MessageID] = true
			continue
		}
		missing = true
	}

	if !missing {
		return nil
	}
	log.Printf("monitor reconcile: %s watermark=%d commands replay (mirror history not fully persisted)", sess.Key, tracked.LastByteOffset)
	ms.UpdateOffset(sess.Key, tracked.SessionID, path, 0)
	return nil
}

// existingOutboxText concatenates the display text of every agent_outbox row
// for an agent. Only used to adopt pre-ledger rows during boot reconciliation.
func existingOutboxText(ctx context.Context, pool *pgxpool.Pool, agentID string) (string, error) {
	rows, err := pool.Query(ctx,
		`SELECT content FROM agent_outbox WHERE agent_id = $1 ORDER BY created_at ASC`, agentID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var content []byte
		if err := rows.Scan(&content); err != nil {
			return "", err
		}
		var c struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(content, &c) == nil && c.Text != "" {
			b.WriteString(c.Text)
			b.WriteString("\n\n")
		}
	}
	return b.String(), rows.Err()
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
