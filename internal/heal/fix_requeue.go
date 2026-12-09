package heal

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RequeueDeadInbox is the tier-1 fix for FindingPromptUndelivered (MAQ-273).
//
// The finding: a live hookless pane whose agent_inbox rows exhausted
// delivery attempts (status='dead') — the prompt never reached it. The
// 07/12 incident showed the class is usually transient: delivery stalled
// (sidecar driver bug, daemon hiccup), the rows dead-lettered at
// max_attempts, and the stall cleared on its own or with the daemon's next
// healthy tick — but the dead rows never retry by themselves, so the pane
// stays unprompted forever and the sweep re-finds it every 5 minutes.
//
// The fix: flip the agent's dead rows back to 'pending' with attempts
// reset, releasing them to the stock delivery machinery (mailbox.ClaimInbox
// claims pending rows; FailInbox dead-letters again if the stall persists).
// This is deliberately narrow: finding-scoped rows only (the finding's own
// agent_id), no process touched, no lease forged, no message synthesized —
// the delivery pipeline keeps full ownership of the retry. If the stall is
// real and persists, the rows dead-letter again, the next sweep re-finds
// the finding, and the attempt counter walks it to escalation (the heal
// card then says "requeue tried N times" — the healer starts from history).
//
// Idempotency: a state with no dead rows (already requeued, or delivered)
// touches nothing and says so.
type RequeueDeadInbox struct {
	pool *pgxpool.Pool
}

// NewRequeueDeadInbox wires the fix to a pool.
func NewRequeueDeadInbox(pool *pgxpool.Pool) *RequeueDeadInbox {
	return &RequeueDeadInbox{pool: pool}
}

// ID implements Fix.
func (f *RequeueDeadInbox) ID() string { return "requeue_dead_inbox" }

// Apply implements Fix.
func (f *RequeueDeadInbox) Apply(ctx context.Context, fnd Finding) (Outcome, error) {
	tag, err := f.pool.Exec(ctx, `
		UPDATE agent_inbox
		SET status       = 'pending',
		    attempts     = 0,
		    claimed_by   = NULL,
		    claimed_at   = NULL,
		    lease_expires = NULL,
		    processed_at = NULL
		WHERE agent_id = $1 AND status = 'dead'`,
		fnd.AgentID)
	if err != nil {
		return Outcome{}, fmt.Errorf("heal: %s agent %s: %w", f.ID(), fnd.AgentID, err)
	}
	n := tag.RowsAffected()
	if n == 0 {
		// Already remediated (or the rows delivered between sweeps): the
		// idempotent re-application. Still an honest evidence line — the
		// attempt counter records it and the budget keeps ticking if the
		// finding itself persists for another reason.
		return Outcome{Touched: 0, Detail: "no dead agent_inbox rows to requeue (already requeued or delivered)"}, nil
	}
	return Outcome{
		Touched: n,
		Detail: fmt.Sprintf("requeued %d dead agent_inbox row(s) (status→pending, attempts reset) — delivery machinery owns the retry",
			n),
	}, nil
}
