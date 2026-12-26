package pipeline

// ADR-0031 VG-5: the pipeline side of the evasion telemetry. Gate legs call
// recordGateEvent after (or atomically with) the transition they already
// make; the counters live in task_context, so no daemon and no new state
// machine edge are introduced. `maquinista verify evasion` reads the rows.

import (
	"context"
	"log"

	"github.com/maquinista-labs/maquinista/internal/telemetry"
)

// recordGateEvent is the best-effort recorder for interactions whose
// transition has already committed (a clean gate pass, a clear). Telemetry
// must never turn a successful gate into a failure, so the error is logged
// and swallowed. Transitions that need the event atomically call
// telemetry.Record directly inside their tx.
func recordGateEvent(ctx context.Context, exec telemetry.Execer, taskID, agentID string, ev telemetry.Event) {
	if err := telemetry.Record(ctx, exec, taskID, agentID, ev); err != nil {
		log.Printf("pipeline: gate telemetry %s %s/%s: %v", taskID, ev.Gate, ev.Outcome, err)
	}
}
