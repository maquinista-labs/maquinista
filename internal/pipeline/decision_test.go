package pipeline

// Tests for the gateway decision verbs (MAQ-433): the shared arm must map
// each verb onto an existing transition, never a second state-machine path.

import (
	"context"
	"fmt"
	"testing"
)

func TestNormalizeDecisionVerb(t *testing.T) {
	cases := map[string]string{
		"approve":       DecisionApprove,
		"HEAD":          DecisionApprove,
		"reject":        DecisionReject,
		"resume":        DecisionResume,
		"reround":       DecisionResume,
		"requeue":       DecisionResume,
		"cancel":        DecisionCancel,
		"cancelled":     DecisionCancel,
	}
	for in, want := range cases {
		got, err := NormalizeDecisionVerb(in)
		if err != nil || got != want {
			t.Errorf("NormalizeDecisionVerb(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := NormalizeDecisionVerb("deploy"); err == nil {
		t.Fatal("unknown verb accepted")
	}
}

func TestApplyDecision_Transitions(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cfg := MergeConfig{Mode: MergeModeLocal}

	cases := []struct {
		verb string
		want string
	}{
		{DecisionApprove, "ready_to_merge"},
		{DecisionResume, "ready"},
		{DecisionReject, "rejected"},
		{DecisionCancel, "rejected"},
	}
	for _, tc := range cases {
		taskID := fmt.Sprintf("t-%d", nextTaskNum())
		execOK(t, pool, `
			INSERT INTO tasks (id, title, status) VALUES ($1, 'parked', 'pending_approval')
		`, taskID)
		out, err := ApplyDecision(ctx, pool, cfg, &fakeProvider{}, "team-1", taskID,
			DecisionOptions{Verb: tc.verb, Reason: "operator says so", Actor: "operator"})
		if err != nil {
			t.Fatalf("%s: %v", tc.verb, err)
		}
		if !out.Applied {
			t.Errorf("%s: applied=false", tc.verb)
		}
		if out.Status != tc.want {
			t.Errorf("%s: status = %q, want %q", tc.verb, out.Status, tc.want)
		}
		if got := taskCol(t, pool, taskID, "status"); got != tc.want {
			t.Errorf("%s: task status = %q, want %q", tc.verb, got, tc.want)
		}
	}
}

func TestApplyDecision_ApproveReround(t *testing.T) {
	pool := testPool(t)
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES ($1, 'parked', 'pending_approval')
	`, taskID)
	out, err := ApplyDecision(context.Background(), pool, MergeConfig{Mode: MergeModeLocal},
		&fakeProvider{}, "team-1", taskID,
		DecisionOptions{Verb: DecisionApprove, Decision: "reround", Actor: "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Applied || out.Status != "ready" {
		t.Fatalf("outcome = %+v, want applied ready", out)
	}
}

func TestApplyDecision_RejectWrongStateIsConflict(t *testing.T) {
	pool := testPool(t)
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status) VALUES ($1, 'live', 'ready')
	`, taskID)
	_, err := ApplyDecision(context.Background(), pool, MergeConfig{Mode: MergeModeLocal},
		&fakeProvider{}, "team-1", taskID, DecisionOptions{Verb: DecisionReject})
	if err == nil {
		t.Fatal("reject on a ready task must fail")
	}
}
