package pipeline

// Heal queue claim tests (MAQ-221): a heal-labeled intake issue claims as a
// healer-role task with queue-jumping priority; plain issues claim exactly
// as before (default priority, no role override). Soul routing rides the
// role: SoulTemplateForRole maps healer → pipeline-healer, everything else
// keeps the historical worker template.

import (
	"context"
	"testing"
)

func TestClaim_HealLabelRoutesHealerTask(t *testing.T) {
	pool := testPool(t)
	iss := seedIssue(21)
	iss.Labels = []string{HealLabelName, OperatorLabelName}

	created, err := ClaimIssue(context.Background(), pool, iss, "team-maq", "brisa", nil)
	if err != nil {
		t.Fatalf("ClaimIssue: %v", err)
	}
	if !created {
		t.Fatal("ClaimIssue: not created (claim conflict on a fresh issue)")
	}

	var priority int
	var role, heal *string
	if err := pool.QueryRow(context.Background(),
		`SELECT priority, metadata->>'role', metadata->>'heal' FROM tasks WHERE metadata->>'ticket_issue_id' = $1`,
		iss.ID,
	).Scan(&priority, &role, &heal); err != nil {
		t.Fatalf("task row: %v", err)
	}
	if priority != HealTaskPriority {
		t.Errorf("priority = %d, want %d — doctor findings jump the ready queue", priority, HealTaskPriority)
	}
	if role == nil || *role != HealerRole {
		t.Errorf("metadata role = %v, want %q", role, HealerRole)
	}
	if heal == nil || *heal != "true" {
		t.Errorf("metadata heal = %v, want true", heal)
	}
}

func TestClaim_PlainIssueKeepsDefault(t *testing.T) {
	pool := testPool(t)
	iss := seedIssue(22)

	created, err := ClaimIssue(context.Background(), pool, iss, "team-maq", "brisa", nil)
	if err != nil || !created {
		t.Fatalf("ClaimIssue: created=%v err=%v", created, err)
	}

	var priority int
	var role *string
	if err := pool.QueryRow(context.Background(),
		`SELECT priority, metadata->>'role' FROM tasks WHERE metadata->>'ticket_issue_id' = $1`,
		iss.ID,
	).Scan(&priority, &role); err != nil {
		t.Fatalf("task row: %v", err)
	}
	if priority != 5 {
		t.Errorf("priority = %d, want the schema default 5", priority)
	}
	if role != nil {
		t.Errorf("metadata role = %q, want absent", *role)
	}
}

func TestSoulTemplateForRole(t *testing.T) {
	if got := SoulTemplateForRole(HealerRole); got != HealerSoulTemplate {
		t.Errorf("healer → %q, want %q", got, HealerSoulTemplate)
	}
	if got := SoulTemplateForRole(WorkerRole); got != WorkerSoulTemplate {
		t.Errorf("implementor → %q, want %q", got, WorkerSoulTemplate)
	}
	if got := SoulTemplateForRole("mystery"); got != WorkerSoulTemplate {
		t.Errorf("unknown → %q, want the worker fallback %q", got, WorkerSoulTemplate)
	}
}
