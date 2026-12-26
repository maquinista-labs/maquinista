package pipeline

// Chain edges (ADR-0033 / G2). A card's order is its provider-native
// `blocked by` relation, never prose. The blocked guard here is shared by
// promotion and intake: any unreadable graph, canceled blocker, unknown
// blocker state, or cycle fails CLOSED — the card simply does not move.

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// IssueBlocker is one predecessor in the native relation graph. State is the
// provider's workflow-state name; Done is the provider's canonical verdict
// (core also treats a mapped task in `done` as satisfied — local truth may be
// ahead of the board mirror, ADR-0033 D2.2).
type IssueBlocker struct {
	ID    string
	Key   string
	State string
	Done  bool
}

// IssueRelations is the optional TicketProvider capability behind chain edges
// (ADR-0033 D1). ErrUnsupported means the provider cannot answer — never
// "there are no blockers". Core fails closed on it.
type IssueRelations interface {
	// BlockedBy returns the blocker set for each requested issue. The map
	// must carry an entry (possibly empty) for every id; a missing entry is
	// an unreadable graph and is held.
	BlockedBy(ctx context.Context, issueIDs []string) (map[string][]IssueBlocker, error)
}

// promotionBlockCounts are the ADR-0033 hold counters recorded on the bridge
// heartbeat alongside the ADR-0023 admission counters.
type promotionBlockCounts struct {
	Blocked              int
	RelationsUnavailable int
	BlockerCanceled      int
	BlockedCycle         int
	BlockedUnknown       int
}

func (c promotionBlockCounts) any() bool {
	return c.Blocked > 0 || c.RelationsUnavailable > 0 || c.BlockerCanceled > 0 ||
		c.BlockedCycle > 0 || c.BlockedUnknown > 0
}

// holdReason is the single heartbeat reason for a pass held only by chain
// edges. Cycles and unreadable graphs are the loud, operator-actionable
// states, so they win over an ordinary pending blocker.
func (c promotionBlockCounts) holdReason() string {
	switch {
	case c.RelationsUnavailable > 0:
		return PromoteHoldRelationsUnavailable
	case c.BlockedCycle > 0:
		return PromoteHoldBlockedCycle
	case c.BlockedUnknown > 0:
		return PromoteHoldBlockedUnknown
	case c.BlockerCanceled > 0:
		return PromoteHoldBlockerCanceled
	case c.Blocked > 0:
		return PromoteHoldBlocked
	default:
		return ""
	}
}

// blockedVerdicts evaluates every issue's native predecessor set. The returned
// map carries a reason for each held issue; an issue absent from the map is
// unblocked. A relation-read failure holds every issue and returns the error
// so the caller can log one explicit fail-closed line.
func blockedVerdicts(ctx context.Context, pool *pgxpool.Pool, prov TicketProvider, issues []Issue) (map[string]string, promotionBlockCounts, error) {
	var counts promotionBlockCounts
	verdicts := make(map[string]string, len(issues))
	if len(issues) == 0 {
		return verdicts, counts, nil
	}

	rel, ok := prov.(IssueRelations)
	if !ok {
		counts.RelationsUnavailable = len(issues)
		return verdicts, counts, fmt.Errorf("%w: provider %T has no relation capability", ErrUnsupported, prov)
	}

	ids := make([]string, 0, len(issues))
	for _, iss := range issues {
		ids = append(ids, iss.ID)
	}
	graph, err := rel.BlockedBy(ctx, ids)
	if err != nil {
		counts.RelationsUnavailable = len(issues)
		return verdicts, counts, err
	}
	for _, id := range ids {
		if _, ok := graph[id]; !ok {
			counts.RelationsUnavailable = len(issues)
			return verdicts, counts, fmt.Errorf("relation read omitted issue %s", id)
		}
	}

	// Local truth may be ahead of the board: a blocker whose mapped task is
	// already `done` satisfies the edge even if the card has not mirrored yet.
	blockerIDs := map[string]bool{}
	for _, blockers := range graph {
		for _, b := range blockers {
			blockerIDs[b.ID] = true
		}
	}
	localDone, err := locallyDoneBlockers(ctx, pool, blockerIDs)
	if err != nil {
		counts.RelationsUnavailable = len(issues)
		return verdicts, counts, fmt.Errorf("local blocker truth: %w", err)
	}

	cyclic := cyclicBlockers(ids, graph, localDone)
	for _, iss := range issues {
		reason := ""
		if cyclic[iss.ID] {
			reason = PromoteHoldBlockedCycle
		} else {
			for _, b := range graph[iss.ID] {
				if b.ID == iss.ID {
					reason = PromoteHoldBlockedCycle
					break
				}
				if b.Done || localDone[b.ID] || stateIsDone(b.State) {
					continue
				}
				switch {
				case stateIsCanceled(b.State):
					reason = PromoteHoldBlockerCanceled
				case strings.TrimSpace(b.State) == "":
					reason = PromoteHoldBlockedUnknown
				default:
					reason = PromoteHoldBlocked
				}
				// A canceled/unknown blocker is more actionable than a plain
				// pending one; keep scanning so the loudest reason wins.
				if reason == PromoteHoldBlockerCanceled || reason == PromoteHoldBlockedUnknown {
					break
				}
			}
		}
		if reason == "" {
			continue
		}
		verdicts[iss.ID] = reason
		switch reason {
		case PromoteHoldBlocked:
			counts.Blocked++
		case PromoteHoldBlockerCanceled:
			counts.BlockerCanceled++
		case PromoteHoldBlockedCycle:
			counts.BlockedCycle++
		case PromoteHoldBlockedUnknown:
			counts.BlockedUnknown++
		}
		log.Printf("pipeline: chain guard: %s held — %s (blockers: %s)",
			iss.Key, reason, blockerSummary(graph[iss.ID]))
	}
	return verdicts, counts, nil
}

func blockerSummary(blockers []IssueBlocker) string {
	if len(blockers) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(blockers))
	for _, b := range blockers {
		state := b.State
		if state == "" {
			state = "unknown"
		}
		parts = append(parts, fmt.Sprintf("%s=%s", b.Key, state))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func stateIsDone(state string) bool {
	return strings.EqualFold(strings.TrimSpace(state), "Done")
}

func stateIsCanceled(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "canceled", "cancelled":
		return true
	default:
		return false
	}
}

// locallyDoneBlockers returns the blocker ids whose mapped task already
// reached `done` (ADR-0033 D2.2 local truth).
func locallyDoneBlockers(ctx context.Context, pool *pgxpool.Pool, ids map[string]bool) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	rows, err := pool.Query(ctx, `
		SELECT m.issue_id
		FROM   ticket_issue_map m
		JOIN   tasks t ON t.id = m.task_id
		WHERE  m.issue_id = ANY($1)
		  AND  t.status = 'done'`, list)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// cyclicBlockers finds cycle members within the issue set being considered.
// Edges to issues outside that set are still evaluated as blockers, but an
// off-set cycle simply holds its members (no promotion) rather than needing a
// full-board graph walk on every tick. Edges to a satisfied blocker are not
// active: a Done predecessor breaks a stale cycle instead of deadlocking its
// successor. localDone is the engine-side truth for a blocker whose board card
// has not mirrored Done yet.
func cyclicBlockers(ids []string, graph map[string][]IssueBlocker, localDone map[string]bool) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	satisfied := func(b IssueBlocker) bool {
		return b.Done || localDone[b.ID] || stateIsDone(b.State)
	}
	color := map[string]int{} // 1 = visiting, 2 = done
	cyclic := map[string]bool{}
	var stack []string
	index := map[string]int{}
	var visit func(string)
	visit = func(id string) {
		color[id] = 1
		index[id] = len(stack)
		stack = append(stack, id)
		for _, b := range graph[id] {
			if satisfied(b) {
				continue
			}
			if !set[b.ID] && b.ID != id {
				continue
			}
			switch color[b.ID] {
			case 0:
				visit(b.ID)
			case 1:
				start := index[b.ID]
				for _, member := range stack[start:] {
					cyclic[member] = true
				}
			}
		}
		stack = stack[:len(stack)-1]
		delete(index, id)
		color[id] = 2
	}
	for _, id := range ids {
		if color[id] == 0 {
			visit(id)
		}
	}
	return cyclic
}
