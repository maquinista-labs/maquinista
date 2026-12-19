package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeOperatorSource is the provider-neutral snapshot the watcher consumes.
type fakeOperatorSource struct {
	cards []OperatorIssue
}

func (f *fakeOperatorSource) OperatorQueueIssues(context.Context, string) ([]OperatorIssue, error) {
	return f.cards, nil
}

func operatorCard(n int, state string, labels ...string) OperatorIssue {
	return OperatorIssue{
		Issue: Issue{
			ID:          fmt.Sprintf("op-uuid-%d", n),
			Key:         fmt.Sprintf("MAQ-%d", 700+n),
			Title:       fmt.Sprintf("Human gate %d", n),
			Description: "**Ask:** Walk the gate and record GO / NO-GO.\n\nContext follows.",
			URL:         fmt.Sprintf("https://linear.app/brisaai/issue/MAQ-%d", 700+n),
			Labels:      labels,
		},
		State:     state,
		CreatedAt: time.Now().Add(-72 * time.Hour),
		UpdatedAt: time.Now().Add(-72 * time.Hour),
	}
}

// operatorOutbox returns the Operator-queue notes in insertion order.
func operatorOutbox(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT content->>'text'
		FROM   agent_outbox
		WHERE  agent_id = $1
		ORDER  BY created_at, id`, OperatorNotifyAgentID)
	if err != nil {
		t.Fatalf("query operator outbox: %v", err)
	}
	defer rows.Close()
	var notes []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan operator note: %v", err)
		}
		notes = append(notes, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("operator outbox rows: %v", err)
	}
	return notes
}

func watchOnce(t *testing.T, pool *pgxpool.Pool, src *fakeOperatorSource, cfg OperatorWatchConfig) OperatorWatchResult {
	t.Helper()
	res, err := WatchOperatorQueue(context.Background(), pool, src, "team-maq", cfg)
	if err != nil {
		t.Fatalf("WatchOperatorQueue: %v", err)
	}
	return res
}

func TestOperatorWatch_EntryThenIdempotent(t *testing.T) {
	pool := testPool(t)
	src := &fakeOperatorSource{cards: []OperatorIssue{operatorCard(1, "Todo", OperatorLabelName)}}
	cfg := OperatorWatchConfig{Aging: 48 * time.Hour, AnomalyGrace: 24 * time.Hour}

	res := watchOnce(t, pool, src, cfg)
	if res.Entries != 1 {
		t.Fatalf("entries = %d, want 1", res.Entries)
	}
	notes := operatorOutbox(t, pool)
	if len(notes) != 1 {
		t.Fatalf("operator notes = %d, want 1: %v", len(notes), notes)
	}
	for _, want := range []string{"New operator card", "MAQ-701", "Walk the gate", "linear.app"} {
		if !strings.Contains(notes[0], want) {
			t.Errorf("entry note %q missing %q", notes[0], want)
		}
	}

	res = watchOnce(t, pool, src, cfg)
	if res.Entries != 0 || res.Repings != 0 {
		t.Fatalf("second tick re-announced: %+v", res)
	}
	if got := len(operatorOutbox(t, pool)); got != 1 {
		t.Errorf("notes after repeat tick = %d, want still 1", got)
	}
}

func TestOperatorWatch_RepingsAfterAging(t *testing.T) {
	pool := testPool(t)
	card := operatorCard(2, "Todo", OperatorLabelName)
	src := &fakeOperatorSource{cards: []OperatorIssue{card}}
	cfg := OperatorWatchConfig{Aging: 48 * time.Hour, AnomalyGrace: 24 * time.Hour}

	if res := watchOnce(t, pool, src, cfg); res.Entries != 1 {
		t.Fatalf("entries = %d, want 1", res.Entries)
	}
	// The entry arm stamps last_ping_at=now so an already-old card does not
	// immediately re-ping. Move both clocks past the window to model 49h of
	// silence, then the next tick must re-ping exactly once.
	execOK(t, pool, `
		UPDATE operator_queue_state
		SET queued_at = NOW() - INTERVAL '49 hours',
		    last_ping_at = NOW() - INTERVAL '49 hours'
		WHERE issue_id = $1`, card.ID)

	if res := watchOnce(t, pool, src, cfg); res.Repings != 1 {
		t.Fatalf("repings = %d, want 1", res.Repings)
	}
	if res := watchOnce(t, pool, src, cfg); res.Repings != 0 {
		t.Fatalf("second tick re-pinged again: %+v", res)
	}
	notes := operatorOutbox(t, pool)
	if len(notes) != 2 || !strings.Contains(notes[1], "waited") {
		t.Errorf("aging notes = %v, want entry + one waited line", notes)
	}
}

func TestOperatorWatch_ClosureLedger(t *testing.T) {
	pool := testPool(t)
	card := operatorCard(3, "Todo", OperatorLabelName)
	src := &fakeOperatorSource{cards: []OperatorIssue{card}}
	cfg := OperatorWatchConfig{Aging: 48 * time.Hour, AnomalyGrace: 24 * time.Hour}

	if res := watchOnce(t, pool, src, cfg); res.Entries != 1 {
		t.Fatalf("entry tick = %+v", res)
	}
	closed := card
	closed.State = "Done"
	src.cards = []OperatorIssue{closed}

	res := watchOnce(t, pool, src, cfg)
	if res.Closures != 1 {
		t.Fatalf("closures = %d, want 1", res.Closures)
	}
	notes := operatorOutbox(t, pool)
	if len(notes) != 2 || !strings.Contains(notes[1], "closed") || !strings.Contains(notes[1], "Done") {
		t.Errorf("closure notes = %v, want one closed line naming Done", notes)
	}

	if res := watchOnce(t, pool, src, cfg); res.Closures != 0 {
		t.Fatalf("second Done tick re-closed: %+v", res)
	}
}

func TestOperatorWatch_ClosureFirstSeenIsSilent(t *testing.T) {
	pool := testPool(t)
	src := &fakeOperatorSource{cards: []OperatorIssue{operatorCard(4, "Done", OperatorLabelName)}}
	if res := watchOnce(t, pool, src, OperatorWatchConfig{}); res.Closures != 0 || res.Entries != 0 {
		t.Fatalf("already-closed card announced: %+v", res)
	}
	if notes := operatorOutbox(t, pool); len(notes) != 0 {
		t.Errorf("notes for already-closed card = %v, want none", notes)
	}
}

func TestOperatorWatch_AnomalyGuard(t *testing.T) {
	pool := testPool(t)
	card := operatorCard(5, "Todo") // no queue label at all
	src := &fakeOperatorSource{cards: []OperatorIssue{card}}
	cfg := OperatorWatchConfig{Aging: 48 * time.Hour, AnomalyGrace: time.Hour}

	if res := watchOnce(t, pool, src, cfg); res.Anomalies != 1 {
		t.Fatalf("anomalies = %d, want 1 (card is 72h old)", res.Anomalies)
	}
	notes := operatorOutbox(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "anomaly") || !strings.Contains(notes[0], "no queue label") {
		t.Fatalf("anomaly notes = %v", notes)
	}
	if res := watchOnce(t, pool, src, cfg); res.Anomalies != 0 {
		t.Fatalf("anomaly re-alarmed: %+v", res)
	}

	// Typing the card must settle the anomaly, and the card now enters the
	// human queue normally.
	typed := card
	typed.Labels = []string{OperatorLabelName}
	src.cards = []OperatorIssue{typed}
	res := watchOnce(t, pool, src, cfg)
	if res.Anomalies != 0 || res.Entries != 1 {
		t.Fatalf("typed card tick = %+v, want entry only", res)
	}
}

func TestOperatorWatch_AnomalyGrace(t *testing.T) {
	pool := testPool(t)
	card := operatorCard(6, "Todo")
	card.UpdatedAt = time.Now() // fresh card, inside the grace window
	src := &fakeOperatorSource{cards: []OperatorIssue{card}}

	if res := watchOnce(t, pool, src, OperatorWatchConfig{AnomalyGrace: time.Hour}); res.Anomalies != 0 {
		t.Fatalf("fresh untyped card alarmed immediately: %+v", res)
	}
	// Age the anchor instead of sleeping: the grace is measured from the
	// card's last provider update / the watcher's first observation.
	execOK(t, pool, `
		UPDATE operator_queue_state SET anomaly_since = NOW() - INTERVAL '2 hours'
		WHERE issue_id = $1`, card.ID)
	if res := watchOnce(t, pool, src, OperatorWatchConfig{AnomalyGrace: time.Hour}); res.Anomalies != 1 {
		t.Fatalf("aged untyped card not alarmed: %+v", res)
	}
}

func TestOperatorWatch_AnomalyMissingPriority(t *testing.T) {
	pool := testPool(t)
	card := operatorCard(8, "Todo", PipelineLabelName) // machine card, priority 0
	src := &fakeOperatorSource{cards: []OperatorIssue{card}}
	cfg := OperatorWatchConfig{Aging: 48 * time.Hour, AnomalyGrace: time.Hour}

	res := watchOnce(t, pool, src, cfg)
	if res.Anomalies != 1 {
		t.Fatalf("anomalies = %d, want 1 (machine Todo card has no priority)", res.Anomalies)
	}
	notes := operatorOutbox(t, pool)
	if len(notes) != 1 || !strings.Contains(notes[0], "priority") {
		t.Fatalf("anomaly notes = %v, want one note naming the missing priority", notes)
	}
	if res := watchOnce(t, pool, src, cfg); res.Anomalies != 0 {
		t.Fatalf("priority anomaly re-alarmed: %+v", res)
	}

	// Setting a priority makes the card promotable: the anomaly settles.
	fixed := card
	fixed.Priority = 2
	src.cards = []OperatorIssue{fixed}
	if res := watchOnce(t, pool, src, cfg); res.Anomalies != 0 {
		t.Fatalf("promotable card still alarmed: %+v", res)
	}
}

func TestOperatorStateTerminalAndAsk(t *testing.T) {
	for state, want := range map[string]bool{
		"Todo": false, "In Progress": false, "Done": true,
		"Canceled": true, "Cancel": true, "cancelled": true,
	} {
		if got := operatorStateTerminal(state); got != want {
			t.Errorf("operatorStateTerminal(%q) = %v, want %v", state, got, want)
		}
	}
	card := operatorCard(7, "Todo")
	if got := operatorAsk(card); got != "Walk the gate and record GO / NO-GO." {
		t.Errorf("operatorAsk = %q, want the first-line ask", got)
	}
}
