package db

import (
	"context"
	"strings"
	"testing"
)

// Migration 073 (MAQ-449): the coordinator soul teaches the fleet-router
// delegation protocol while preserving the 064 intake contract anchors.
func TestMigration073_CoordinatorDelegationProtocol(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	var goal, truths, boundaries string
	var allow bool
	var maxIter int
	if err := pool.QueryRow(ctx, `
		SELECT goal, core_truths, boundaries, allow_delegation, max_iter
		FROM soul_templates WHERE id = 'coordinator'
	`).Scan(&goal, &truths, &boundaries, &allow, &maxIter); err != nil {
		t.Fatalf("coordinator template lookup: %v", err)
	}
	for _, want := range []string{
		"exactly one task", "at most ONE clarifying question",
		"owner_agent_id", "A2A", "specialist",
	} {
		if !strings.Contains(goal, want) {
			t.Errorf("coordinator goal missing %q: %q", want, goal)
		}
	}
	for _, want := range []string{
		"maquinista agents --json", "maquinista delegate --to",
		"origin", "owner-agent", "per-project topic agent",
	} {
		if !strings.Contains(truths, want) {
			t.Errorf("coordinator core_truths missing %q: %q", want, truths)
		}
	}
	if !strings.Contains(boundaries, "Do not write or edit code") ||
		!strings.Contains(boundaries, "Create the task row BEFORE delegating") {
		t.Errorf("coordinator boundaries missing delegation guardrails: %q", boundaries)
	}
	if !allow || maxIter != 25 {
		t.Errorf("coordinator delegation knobs = allow:%v max_iter:%d, want true/25", allow, maxIter)
	}

	// The seeded clone (migration 064) carries the same fleet-router contract.
	var cloneGoal, cloneTruths string
	if err := pool.QueryRow(ctx, `
		SELECT goal, core_truths FROM agent_souls WHERE agent_id = 'coordinator'
	`).Scan(&cloneGoal, &cloneTruths); err != nil {
		t.Fatalf("coordinator soul lookup: %v", err)
	}
	if cloneGoal != goal || cloneTruths != truths {
		t.Errorf("coordinator clone did not inherit the delegation contract")
	}
}
