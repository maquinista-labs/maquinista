package doctor

// Agent-bound operator-card janitor (MAQ-477). Every card whose subject is an
// agent shares one premise: the card is actionable only while that agent is
// alive. When the row leaves the canonical live set, the card's premise dies
// with it — regardless of the kind string the producer chose. The original
// session sweep only ran this predicate for doctor_unregistered_session, so
// first_token_stall cards (sidecar give-up path) lingered forever and every
// stale row inflated the dashboard Needs-human pill.
//
// The predicate is deliberately kind-agnostic: no per-kind allowlist, no new
// daemon. It runs inside SweepOnce for every backend, before the firecracker
// gate, because liveness of the agents row is host-side state common to all
// backends. Cards with an empty agent_id (task and disk cards) are not
// agent-bound and stay with their own resolvers.

import (
	"context"
	"fmt"
	"log"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// resolveAgentBoundCards resolves every open operator card whose non-empty
// agent_id no longer names a live agent row. Missing rows count as gone (the
// same law as the session sweep): the card outlives its subject by design, so
// absence of the subject is the strongest form of "not live".
func resolveAgentBoundCards(ctx context.Context, pool *pgxpool.Pool, cfg Config, res *Result) error {
	rows, err := pool.Query(ctx, `
		UPDATE operator_cards oc
		SET    status = 'resolved', resolved_by = $1, resolved_at = NOW()
		WHERE  oc.status = 'open'
		  AND  oc.agent_id <> ''
		  AND  NOT EXISTS (
		        SELECT 1 FROM agents a
		        WHERE a.id = oc.agent_id
		          AND a.status IN (`+liveStatusSQL+`))
		RETURNING oc.id, oc.kind, oc.agent_id, oc.agent_handle, oc.dedup_key, oc.issue_id`,
		resolvedGone)
	if err != nil {
		return fmt.Errorf("doctor: resolve agent-bound cards: %w", err)
	}
	type closed struct {
		id       int64
		kind     string
		agentID  string
		handle   string
		dedupKey string
		issueID  *string
	}
	var closedRows []closed
	for rows.Next() {
		var c closed
		if err := rows.Scan(&c.id, &c.kind, &c.agentID, &c.handle, &c.dedupKey, &c.issueID); err != nil {
			rows.Close()
			return fmt.Errorf("doctor: scan agent-bound card: %w", err)
		}
		closedRows = append(closedRows, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("doctor: rows agent-bound cards: %w", err)
	}

	res.Gone += len(closedRows)
	for _, c := range closedRows {
		log.Printf("doctor: card %q (%s) resolved (%s) — agent %q left the live set", c.dedupKey, c.kind, resolvedGone, c.agentID)
		who := fmt.Sprintf("agent %q", c.agentID)
		if c.handle != "" {
			who = fmt.Sprintf("agent %q (%s)", c.handle, c.agentID)
		}
		pipeline.Notifyf(ctx, pool, "✅ Operator card resolved — %s card for %s left the live set — the doctor janitor closed it.", c.kind, who)
		if cfg.Filer != nil && c.issueID != nil && *c.issueID != "" {
			if err := cfg.Filer.CloseCard(ctx, *c.issueID); err != nil {
				log.Printf("doctor: close board card %s: %v (card row already resolved; board copy stays open)", *c.issueID, err)
			} else {
				log.Printf("doctor: board card %s closed (%s)", *c.issueID, resolvedGone)
			}
		}
	}
	return nil
}
