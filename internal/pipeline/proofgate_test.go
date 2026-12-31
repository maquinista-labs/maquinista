package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestRunProofContractGate pins the merge-boundary behaviour (MAQ-494 AC 3):
// a SANDBOX worker round with no named proof, an unknown protocol, or an
// improvised-evidence class is rejected; a valid named protocol passes; a
// host round is left to the build/test gate.
func TestRunProofContractGate(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	cases := []struct {
		name     string
		runner   string
		role     string
		proof    string
		wantPass bool
		wantErr  string
	}{
		{"host skipped", "pi", "implementor", "shipped", true, ""},
		{"sandbox healer skipped", "vm", "healer", "shipped without proof", true, ""},
		{"sandbox host-gate", "vm", "implementor", "done\nPROOF: host-gate branch=maq494 sha=3573ab2", true, ""},
		{"sandbox go-test", "vm", "fixer", "done\nPROOF: go-test packages=./internal/pipeline", true, ""},
		{"sandbox missing", "vm", "implementor", "shipped it", false, "no named PROOF"},
		{"sandbox unknown protocol", "vm", "implementor", "PROOF: brace-balance files=3", false, "forbidden evidence"},
		{"sandbox workflow push", "vm", "fixer", "PROOF: host-gate branch=.github/workflows/ci.yml sha=3573ab2", false, "workflow-file"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := fmt.Sprintf("proof-task-%d", i)
			agentID := fmt.Sprintf("proof-agent-%d", i)
			execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ($1, 'proof', 'ready_to_merge')`, taskID)
			execOK(t, pool, `
				INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, started_at, last_seen)
				VALUES ($1, 'sess', $1, $2, $3, 'dead', $4, NOW(), NOW())
			`, agentID, tc.role, taskID, tc.runner)
			execOK(t, pool, `
				INSERT INTO task_context (task_id, agent_id, kind, content)
				VALUES ($1, $2, 'result', $3)
			`, taskID, agentID, tc.proof)

			passed, _, output, err := runProofContractGate(ctx, pool, taskID)
			if err != nil {
				t.Fatalf("gate infra error: %v", err)
			}
			if passed != tc.wantPass {
				t.Fatalf("passed = %v, want %v (output %q)", passed, tc.wantPass, output)
			}
			if tc.wantErr != "" && !strings.Contains(output, tc.wantErr) {
				t.Fatalf("output = %q, want %q", output, tc.wantErr)
			}
		})
	}
}

// TestRunProofContractGate_ScansRecentResultsForLiteralProof pins MAQ-534:
// a fixer round can close with self-referential prose ("the completion now
// carries a valid named PROOF line") without embedding the literal line. The
// gate must use the literal PROOF line from a recent result of the same task;
// only when no recent result carries one anywhere is the round rejected. A
// broken literal line on the newest row must never be masked by an older
// green row.
func TestRunProofContractGate_ScansRecentResultsForLiteralProof(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const valid = "resolved findings\nPROOF: host-gate branch=maq534 sha=53e216b"
	const prose = "The fixer completion now carries a valid named PROOF line."
	const malformed = "resolved findings\nPROOF: host-gate branch=maq534 sha=not-a-sha"
	cases := []struct {
		name     string
		results  []string
		wantPass bool
		wantErr  string
	}{
		{"older literal proves newest prose", []string{valid, prose}, true, ""},
		{"newest literal is used", []string{prose, valid}, true, ""},
		{"no literal anywhere", []string{"first round shipped", prose}, false, "no named PROOF"},
		{"newest malformed literal not masked", []string{valid, malformed}, false, "not a git commit id"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := fmt.Sprintf("proof-window-task-%d", i)
			agentID := fmt.Sprintf("proof-window-agent-%d", i)
			execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ($1, 'proof window', 'ready_to_merge')`, taskID)
			execOK(t, pool, `
				INSERT INTO agents (id, tmux_session, tmux_window, role, task_id, status, runner_type, started_at, last_seen)
				VALUES ($1, 'sess', $1, 'fixer', $2, 'dead', 'vm', NOW(), NOW())
			`, agentID, taskID)
			for _, result := range tc.results {
				execOK(t, pool, `
					INSERT INTO task_context (task_id, agent_id, kind, content)
					VALUES ($1, $2, 'result', $3)
				`, taskID, agentID, result)
			}

			passed, _, output, err := runProofContractGate(ctx, pool, taskID)
			if err != nil {
				t.Fatalf("gate infra error: %v", err)
			}
			if passed != tc.wantPass {
				t.Fatalf("passed = %v, want %v (output %q)", passed, tc.wantPass, output)
			}
			if tc.wantErr != "" && !strings.Contains(output, tc.wantErr) {
				t.Fatalf("output = %q, want %q", output, tc.wantErr)
			}
		})
	}
}
