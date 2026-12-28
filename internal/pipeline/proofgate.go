package pipeline

// Named proof protocol gate (MAQ-494). The souls name the proof protocols
// (go-test / host-gate / docs-check); this leg makes the contract
// deterministic at the merge boundary. For a task whose newest worker result
// came from a SANDBOX leg (agents.runner_type='vm'), the summary must carry
// exactly one valid PROOF line. A missing, malformed or improvised proof is
// gate-red and routes through the normal fixer transition, exactly like the
// build/test/pseudo-assertion legs.
//
// Host legs are not gated on the text: the merge gate's own build/test run on
// the pushed tree is the proof. Guest legs are the ones whose only proof is
// the completion story, which is the improvised-evidence surface MAQ-494
// closes.

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/proofcontract"
)

const (
	// proofContractGateStep names the leg in payloads and logs.
	proofContractGateStep = "proof-contract"
	// proofContractGateCmd is the rendered "command" for the payload: there is
	// no subprocess, the protocol itself is the contract.
	proofContractGateCmd = "named PROOF protocol"
)

// builderProofRole reports whether a role's completion summary carries the
// named PROOF contract. Only implementor/worker/fixer legs are prompted for
// it (their souls and round prompts name the protocol); healers, reviewers
// and mergers have separate contracts and must never be rejected for a
// missing builder PROOF line. Shared with the reviewer prompt so that gate
// matches the merge-boundary gate exactly.
func builderProofRole(role string) bool {
	return role == WorkerRole || role == "worker" || role == fixerRole
}

// guestWorkerProof loads the newest worker result for a task and reports
// whether it came from a sandbox leg. A missing result/agent row is not an
// error: legacy/host tasks simply have no text proof to enforce.
func guestWorkerProof(ctx context.Context, pool *pgxpool.Pool, taskID string) (role, proof string, sandbox bool, err error) {
	var runnerType string
	err = pool.QueryRow(ctx, `
		SELECT tc.content, COALESCE(a.role, ''), COALESCE(a.runner_type, '')
		FROM task_context tc
		LEFT JOIN agents a ON a.id = tc.agent_id
		WHERE tc.task_id = $1 AND tc.kind = 'result'
		ORDER BY tc.created_at DESC, tc.id DESC
		LIMIT 1
	`, taskID).Scan(&proof, &role, &runnerType)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("proof contract: load newest worker result: %w", err)
	}
	sandbox = runnerType == "vm" && builderProofRole(role)
	return role, proof, sandbox, nil
}

// runProofContractGate validates the named proof of a sandbox worker round.
// passed=false with output is a deterministic gate rejection (route to the
// fixer loop); err is infrastructure trouble (a ledger read failure) and must
// never be charged to the branch.
func runProofContractGate(ctx context.Context, pool *pgxpool.Pool, taskID string) (passed bool, gateCmd, output string, err error) {
	role, proof, sandbox, err := guestWorkerProof(ctx, pool, taskID)
	if err != nil {
		return false, "", "", err
	}
	if !sandbox {
		return true, "", "", nil
	}
	if _, verr := proofcontract.Validate(proof, role); verr != nil {
		log.Printf("pipeline: proof contract gate %s: %v", taskID, verr)
		return false, proofContractGateCmd, trimLines(verr.Error(), maxBuildErrLines), nil
	}
	return true, "", "", nil
}
