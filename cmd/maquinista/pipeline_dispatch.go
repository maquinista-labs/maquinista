package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/agentspawn"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
	"github.com/maquinista-labs/maquinista/internal/sandbox"
	"github.com/maquinista-labs/maquinista/internal/sidecar"
	"github.com/maquinista-labs/maquinista/internal/tmux"
	"github.com/maquinista-labs/maquinista/internal/transcriptcapture"
)

// pipelineReviewerSpawner adapts agentspawn.SpawnFresh to the dispatch
// loop's ReviewSpawner interface (EX-03): a task-bound reviewer pane with
// the pipeline-reviewer soul, started with a sidecar inbox goroutine.
type pipelineReviewerSpawner struct {
	pool     *pgxpool.Pool
	cfg      *config.Config
	sidecars *sidecar.Manager
	// prov is the daemon sandbox provider (MAQ-289). Roles are host-bound
	// by default (ADR-0021), so a firecracker fleet logs the pin and spawns
	// tmux-native; a guest-capable reviewer (MAQ-301) rides this through.
	prov sandbox.Provider
	// registerWindow mirrors the daemon's bot-state window→runner mapping
	// into fresh VM spawns (spawnFreshVM's RegisterWindowRunner) — the
	// monitor-poll ownership marker that otherwise only reconcile adoption
	// writes; without it a fresh reviewer's transcript never reaches the
	// outbox (MAQ-301 box proof).
	registerWindow func(windowID string)
}

// errNoSidecars parks reviewer spawning when the sidecar manager is
// unavailable (panes without inbox goroutines can never receive the
// review prompt) — the task stays in 'review' and retries next tick.
var errNoSidecars = errors.New("sidecar manager unavailable, reviewer spawn skipped")

// killLegFunc builds the retire arms' pane-kill seam (MAQ-335): tmux
// handles ("@N") keep dying the tmux way; a firecracker leg's window id
// is the VM instance id, and a tmux kill-window against it is a silent
// no-op ("can't find window" reads as already-gone) — the microVM then
// booted forever while every respawn added another leg. VM ids die
// through the provider's Destroyer capability instead: process-group
// stop + runDir artifact collection, logged so the journal proves
// teardown, not just retirement.
func killLegFunc(prov sandbox.Provider) func(session, windowID string) error {
	return killLegFuncWithCapture(prov, nil)
}

// killLegFuncWithCapture is killLegFunc with the ADR-0032 transition hook:
// capture runs host-side BEFORE the pane/VM teardown, so a pipeline retire
// (reviewer verdict, merger park/merge, freeze, egress) cannot destroy the
// mirror before the monitor sweep reads it. capture may be nil (tests /
// flag-off deployments).
func killLegFuncWithCapture(prov sandbox.Provider, capture func(session, windowID string)) func(session, windowID string) error {
	return func(session, windowID string) error {
		if windowID == "" {
			return nil
		}
		if capture != nil {
			capture(session, windowID)
		}
		if sandbox.IsTmuxHandle(windowID) {
			return tmux.KillWindow(session, windowID)
		}
		if prov == nil {
			return fmt.Errorf("no sandbox provider — VM leg %s cannot be torn down", windowID)
		}
		d, ok := prov.(sandbox.Destroyer)
		if !ok {
			return fmt.Errorf("sandbox backend %s lacks Destroyer — VM leg %s cannot be torn down", prov.Backend(), windowID)
		}
		return d.Destroy(windowID)
	}
}

// transcriptCaptureForLeg maps a retire seam's (session, windowID) to the
// agent whose transcript must be persisted. Firecracker window ids ARE the
// agent id; tmux handles resolve through the agents row. The capture is
// best-effort and flag-gated inside transcriptcapture.CaptureAgent.
func transcriptCaptureForLeg(pool *pgxpool.Pool, cfg *config.Config) func(session, windowID string) {
	return func(session, windowID string) {
		if pool == nil || windowID == "" || !transcriptcapture.Enabled(cfg) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		agentID := windowID
		if sandbox.IsTmuxHandle(windowID) {
			if err := pool.QueryRow(ctx, `
				SELECT id FROM agents
				WHERE tmux_session = $1 AND tmux_window = $2
				ORDER BY started_at DESC NULLS LAST
				LIMIT 1
			`, session, windowID).Scan(&agentID); err != nil {
				return
			}
		}
		if err := transcriptcapture.CaptureAgent(ctx, cfg, pool, agentID, "leg-end"); err != nil {
			log.Printf("transcript capture leg=%s window=%s: %v", agentID, windowID, err)
		}
	}
}

// teardownAgentLeg force-kills the substrate instance behind an agent row
// before an explicit resume clears its handle (MAQ-463). tmux handles keep
// the tmux path; Firecracker instance ids are the agent id on every backend,
// so a row whose tmux_window was already cleared can still own a live VM.
// Destroy by id is a no-op when nothing is booted, making the handle-empty
// case safe for tmux-native rows under a firecracker fleet too. Without this
// teardown reconcile's Spawn hits "instance already running" and feeds the
// respawn breaker instead of resuming the agent.
func teardownAgentLeg(prov sandbox.Provider, session, agentID, windowID string) error {
	if windowID != "" {
		if err := killLegFunc(prov)(session, windowID); err != nil {
			// A stale tmux handle is already gone; the VM leg (if any) is
			// still reaped below by agent id.
			if !sandbox.IsTmuxHandle(windowID) || !tmux.IsWindowDead(err) {
				return err
			}
		}
	}
	if prov == nil || prov.Backend() != "firecracker" {
		return nil
	}
	d, ok := prov.(sandbox.Destroyer)
	if !ok {
		return fmt.Errorf("sandbox backend %s lacks Destroyer — VM leg %s cannot be torn down", prov.Backend(), agentID)
	}
	return d.Destroy(agentID)
}

// SpawnReviewer implements pipeline.ReviewSpawner. Role/SoulTemplateID
// default to the reviewer pair when empty (EX-03 callers); EX-04's fixer
// pass sets both explicitly.
func (s pipelineReviewerSpawner) SpawnReviewer(ctx context.Context, p pipeline.ReviewSpawnParams) error {
	if s.sidecars == nil {
		return errNoSidecars
	}
	role := p.Role
	if role == "" {
		role = "reviewer"
	}
	template := p.SoulTemplateID
	if template == "" {
		template = pipeline.ReviewerSoulTemplate
	}
	_, err := agentspawn.SpawnFresh(ctx, s.pool, s.cfg, agentspawn.FreshParams{
		AgentID:              p.AgentID,
		CWD:                  p.WorktreePath,
		SoulTemplateID:       template,
		RunnerType:           p.RunnerType,
		Role:                 role,
		TaskID:               p.TaskID,
		ModelOverride:        p.Model,
		Prov:                 s.prov,
		RegisterWindowRunner: s.registerWindow,
	}, s.sidecars)
	return err
}
