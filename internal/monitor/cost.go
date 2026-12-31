// Package monitor cost capture — plans/active/dashboard.md Phase 4.
//
// This file adds a CaptureTurn(pool, ev) helper that writes an
// agent_turn_costs row from a usage event emitted by the claude
// runner (or any runner that reports input / output / cache tokens
// per turn). usd_cents are frozen AT INSERT TIME: a runner-reported
// price (pi's usage.cost) wins, and model_rates is the fallback when
// the runner did not price the turn. Historical rows therefore survive
// pricing changes either way.
//
// The live monitor loop consumes synthetic "usage" entries through
// captureAndStripUsage: pi is wired via internal/monitor/source_pi.go;
// claude remains pending explicit wiring in source_claude.go's usage path.

package monitor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TurnCost describes one agent turn's token usage. Times are from
// the runner; inbox_id is optional — set when the turn was kicked
// off by a specific inbox row.
type TurnCost struct {
	AgentID      string
	InboxID      *string
	Model        string
	InputTokens  int
	OutputTokens int
	CacheRead    int
	CacheWrite   int
	StartedAt    time.Time
	FinishedAt   time.Time
	// InputUSDCents / OutputUSDCents override model_rates when the runner
	// reports its own price (pi's usage.cost block). Both must be set to
	// take effect; nil means compute from model_rates at insert time.
	InputUSDCents  *int
	OutputUSDCents *int
}

// CaptureTurn inserts a row into agent_turn_costs. Runner-reported
// cents (InputUSDCents/OutputUSDCents) win when both are set; otherwise
// rates come from model_rates (latest row at or before FinishedAt). If
// no rate exists for the model, both usd_cents fields are 0 and the row
// still lands — visibility over pricing wins, and the operator can
// backfill via a later rate row.
func CaptureTurn(ctx context.Context, pool *pgxpool.Pool, t TurnCost) (int64, error) {
	if pool == nil {
		return 0, errors.New("monitor: CaptureTurn requires a pool")
	}
	if t.AgentID == "" {
		return 0, errors.New("monitor: CaptureTurn: AgentID required")
	}
	if t.Model == "" {
		return 0, errors.New("monitor: CaptureTurn: Model required")
	}
	if t.FinishedAt.IsZero() {
		t.FinishedAt = time.Now()
	}
	if t.StartedAt.IsZero() {
		t.StartedAt = t.FinishedAt
	}

	var inCents, outCents int
	var err error
	if t.InputUSDCents != nil && t.OutputUSDCents != nil {
		// Runner-reported cost (pi) wins over our model_rates table.
		inCents, outCents = *t.InputUSDCents, *t.OutputUSDCents
	} else {
		inCents, outCents, err = computeCosts(ctx, pool, t)
		if err != nil {
			// Non-fatal: log via error, still insert with zero cost.
			// The row has the raw tokens so a later backfill can fix it.
			inCents, outCents = 0, 0
		}
	}

	var id int64
	err = pool.QueryRow(ctx, `
		INSERT INTO agent_turn_costs
			(agent_id, inbox_id, model, input_tokens, output_tokens,
			 cache_read, cache_write, input_usd_cents, output_usd_cents,
			 started_at, finished_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		RETURNING id
	`, t.AgentID, t.InboxID, t.Model, t.InputTokens, t.OutputTokens,
		t.CacheRead, t.CacheWrite, inCents, outCents,
		t.StartedAt, t.FinishedAt).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("monitor: insert agent_turn_costs: %w", err)
	}
	return id, nil
}

// turnCostFromUsage builds the CaptureTurn input from a usage event. When
// the runner priced the turn itself (pi's usage.cost) its cents are carried
// as overrides; otherwise CaptureTurn prices the tokens from model_rates.
func turnCostFromUsage(agentID string, u *UsageData) TurnCost {
	model := u.Model
	if model == "<synthetic>" {
		model = "orchestration"
	}
	if model == "" {
		// A usage-bearing turn must still land; visibility beats a missing
		// model name. pi always fills model, but older transcripts may not.
		model = "unknown"
	}
	tc := TurnCost{
		AgentID:      agentID,
		Model:        model,
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		CacheRead:    u.CacheRead,
		CacheWrite:   u.CacheWrite,
		FinishedAt:   u.Timestamp,
	}
	if c := u.Cost; c != nil {
		// pi splits cache reads with input and cache writes with output;
		// keep that shape so stored cents match the token columns.
		inUSD := c.InputUSD + c.CacheReadUSD
		outUSD := c.OutputUSD + c.CacheWriteUSD
		inCents := int(math.Round(inUSD * 100))
		outCents := int(math.Round(outUSD * 100))
		if inCents == 0 && outCents == 0 && c.TotalUSD != 0 {
			// Only a total was reported (no per-part split): keep the sum
			// intact rather than dropping the cost.
			outCents = int(math.Round(c.TotalUSD * 100))
		}
		// pi always emits a cost block, even when it has no pricing metadata
		// for the model (the checked-in fixture is all zeros on a token-bearing
		// turn). Treat that as "unknown", not "free", so model_rates still
		// prices the turn. A genuinely zero-token turn can keep the zero cost.
		reportedZero := c.InputUSD == 0 && c.OutputUSD == 0 &&
			c.CacheReadUSD == 0 && c.CacheWriteUSD == 0 && c.TotalUSD == 0
		hasTokens := u.InputTokens != 0 || u.OutputTokens != 0 ||
			u.CacheRead != 0 || u.CacheWrite != 0
		if !reportedZero || !hasTokens {
			tc.InputUSDCents = &inCents
			tc.OutputUSDCents = &outCents
		}
	}
	return tc
}

// computeCosts fetches the latest model_rates row at or before
// FinishedAt and returns (input_usd_cents, output_usd_cents).
func computeCosts(ctx context.Context, pool *pgxpool.Pool, t TurnCost) (int, int, error) {
	var inPerMtok, outPerMtok, cacheReadMtok, cacheWriteMtok int
	err := pool.QueryRow(ctx, `
		SELECT input_per_mtok_cents, output_per_mtok_cents,
		       cache_read_per_mtok_cents, cache_write_per_mtok_cents
		FROM model_rates
		WHERE model = $1
		  AND effective_from <= $2
		ORDER BY effective_from DESC
		LIMIT 1
	`, t.Model, t.FinishedAt).Scan(
		&inPerMtok, &outPerMtok, &cacheReadMtok, &cacheWriteMtok,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, errors.New("no rate for model")
		}
		return 0, 0, err
	}

	// Cost in cents = tokens / 1_000_000 * per_mtok_cents.
	// Use integer math with rounding (÷ 1_000_000 after multiply).
	inCents := (t.InputTokens*inPerMtok + t.CacheRead*cacheReadMtok) / 1_000_000
	outCents := (t.OutputTokens*outPerMtok + t.CacheWrite*cacheWriteMtok) / 1_000_000
	return inCents, outCents, nil
}
