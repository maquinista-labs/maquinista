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
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/proofcontract"
)

const (
	// proofContractGateStep names the leg in payloads and logs.
	proofContractGateStep = "proof-contract"
	// proofContractGateCmd is the rendered "command" for the payload: there is
	// no subprocess, the protocol itself is the contract.
	proofContractGateCmd = "named PROOF protocol"
	// guestProofRecentResults is how many recent result rows the gate scans
	// for a literal PROOF line. A round can close with self-referential prose
	// ("the summary now carries a PROOF line") while an earlier result of the
	// same task carried the literal line; reading only the newest row made
	// that fixer loop forever (MAQ-534). The window is deliberately small so
	// an unrelated ancient proof cannot satisfy a fresh round.
	guestProofRecentResults = 20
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

type guestProofRow struct {
	content    string
	role       string
	runnerType string
}

// carriesLiteralProof reports whether text contains a literal `PROOF:` line.
// A malformed line counts as literal too: the caller must validate it and
// surface its precise error rather than silently looking further back for a
// green substitute (which would mask a broken newest proof).
func carriesLiteralProof(text string) bool {
	stmts, err := proofcontract.ParseProofLines(text)
	return err != nil || len(stmts) > 0
}

// guestWorkerProof loads recent worker results for a task and reports whether
// the newest result came from a sandbox leg. When it did, it returns the
// content of the newest result that actually carries a literal PROOF line
// (ascending backwards through the recent window), falling back to the newest
// result when no row does so the caller reports the deterministic missing-
// proof rejection. A missing result/agent row is not an error: legacy/host
// tasks simply have no text proof to enforce.
func guestWorkerProof(ctx context.Context, pool *pgxpool.Pool, taskID string) (role, proof string, sandbox bool, err error) {
	rows, err := pool.Query(ctx, `
		SELECT tc.content, COALESCE(a.role, ''), COALESCE(a.runner_type, '')
		FROM task_context tc
		LEFT JOIN agents a ON a.id = tc.agent_id
		WHERE tc.task_id = $1 AND tc.kind = 'result'
		ORDER BY tc.created_at DESC, tc.id DESC
		LIMIT $2
	`, taskID, guestProofRecentResults)
	if err != nil {
		return "", "", false, fmt.Errorf("proof contract: load recent worker results: %w", err)
	}
	defer rows.Close()

	var results []guestProofRow
	for rows.Next() {
		var r guestProofRow
		if err := rows.Scan(&r.content, &r.role, &r.runnerType); err != nil {
			return "", "", false, fmt.Errorf("proof contract: scan recent worker result: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return "", "", false, fmt.Errorf("proof contract: load recent worker results: %w", err)
	}
	if len(results) == 0 {
		return "", "", false, nil
	}

	newest := results[0]
	if newest.runnerType != "vm" || !builderProofRole(newest.role) {
		return newest.role, newest.content, false, nil
	}
	// Prefer a literal PROOF line from the recent window. If the newest row
	// already has one, use it — an invalid fresh line must never be masked by
	// an older green one. Otherwise an older row's literal line is the round's
	// proof (MAQ-534: fixer prose that merely mentions the protocol).
	for _, r := range results {
		if carriesLiteralProof(r.content) {
			return newest.role, r.content, true, nil
		}
	}
	// No literal line anywhere in the window: validate the newest row so the
	// rejection names the actual round and the fixer transition is deterministic.
	return newest.role, newest.content, true, nil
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
