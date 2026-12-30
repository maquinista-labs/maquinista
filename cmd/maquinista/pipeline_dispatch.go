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

// killLegFunc builds the retire arms' leg-kill seam (MAQ-335, refs MAQ-521):
// the callback now receives the canonical agents.instance_ref
// ("<backend>:<id>"), not a raw tmux_window. tmux refs die the tmux way;
// every non-tmux ref goes through the provider's Destroyer capability (for
// Firecracker: process-group stop + runDir artifact collection), logged so
// the journal proves teardown, not just retirement. A bare legacy handle or
// old raw string keeps the historical shape fallback.
func killLegFunc(prov sandbox.Provider) func(session, instanceRef string) error {
	return killLegFuncWithCapture(prov, nil)
}

// killLegFuncWithCapture is killLegFunc with the ADR-0032 transition hook:
// capture runs host-side BEFORE the pane/VM teardown, so a pipeline retire
// (reviewer verdict, merger park/merge, freeze, egress) cannot destroy the
// mirror before the monitor sweep reads it. capture may be nil (tests /
// flag-off deployments).
func killLegFuncWithCapture(prov sandbox.Provider, capture func(session, instanceRef string)) func(session, instanceRef string) error {
	return func(session, instanceRef string) error {
		if instanceRef == "" {
			return nil
		}
		if capture != nil {
			capture(session, instanceRef)
		}
		backend, instanceID, ok := sandbox.SplitInstanceRef(instanceRef)
		if !ok {
			if sandbox.IsTmuxHandle(instanceRef) {
				backend, instanceID = "tmux", instanceRef
			} else {
				backend, instanceID = "firecracker", instanceRef
			}
		}
		if backend == "tmux" {
			return tmux.KillWindow(session, instanceID)
		}
		if prov == nil {
			return fmt.Errorf("no sandbox provider — VM leg %s cannot be torn down", instanceID)
		}
		d, ok := prov.(sandbox.Destroyer)
		if !ok {
			return fmt.Errorf("sandbox backend %s lacks Destroyer — VM leg %s cannot be torn down", prov.Backend(), instanceID)
		}
		return d.Destroy(instanceID)
	}
}

// transcriptCaptureForLeg maps a retire seam's (session, instanceRef) to the
// agent whose transcript must be persisted. Firecracker instance ids ARE the
// agent id; tmux refs resolve through the agents row's tmux-specific pane
// binding. The capture is best-effort and flag-gated inside
// transcriptcapture.CaptureAgent.
func transcriptCaptureForLeg(pool *pgxpool.Pool, cfg *config.Config) func(session, instanceRef string) {
	return func(session, instanceRef string) {
		if pool == nil || instanceRef == "" || !transcriptcapture.Enabled(cfg) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		backend, instanceID, ok := sandbox.SplitInstanceRef(instanceRef)
		if !ok {
			if sandbox.IsTmuxHandle(instanceRef) {
				backend, instanceID = "tmux", instanceRef
			} else {
				backend, instanceID = "firecracker", instanceRef
			}
		}
		agentID := instanceID
		if backend == "tmux" {
			if err := pool.QueryRow(ctx, `
				SELECT id FROM agents
				WHERE tmux_session = $1 AND tmux_window = $2
				ORDER BY started_at DESC NULLS LAST
				LIMIT 1
			`, session, instanceID).Scan(&agentID); err != nil {
				return
			}
		}
		if err := transcriptcapture.CaptureAgent(ctx, cfg, pool, agentID, "leg-end"); err != nil {
			log.Printf("transcript capture leg=%s ref=%s: %v", agentID, instanceRef, err)
		}
	}
}

// teardownAgentLeg force-kills the substrate instance behind an agent row
// before an explicit resume clears its handle (MAQ-463, refs MAQ-521). tmux
// refs keep the tmux path; every non-tmux ref is destroyed by its instance
// id. Firecracker instance ids are the agent id on every backend, so a row
// whose ref was already cleared can still own a live VM: the fallback
// Destroy(agentID) is a no-op when nothing is booted, making the empty-ref
// case safe for tmux-native rows under a firecracker fleet too. Without this
// teardown reconcile's Spawn hits "instance already running" and feeds the
// respawn breaker instead of resuming the agent.
func teardownAgentLeg(prov sandbox.Provider, session, agentID, instanceRef string) error {
	if instanceRef != "" {
		if err := killLegFunc(prov)(session, instanceRef); err != nil {
			// A stale tmux handle is already gone; the VM leg (if any) is
			// still reaped below by agent id.
			backend, _, ok := sandbox.SplitInstanceRef(instanceRef)
			isTmux := ok && backend == "tmux" || !ok && sandbox.IsTmuxHandle(instanceRef)
			if !isTmux || !tmux.IsWindowDead(err) {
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
