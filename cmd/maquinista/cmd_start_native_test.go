package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// TestStartNativeBridgeSmoke is the DB-backed wiring smoke for TB-04: the
// daemon's provider factory builds the native provider over the engine pool,
// RunBridge claims a native Todo card and reaches a green heartbeat without
// any Linear env, and a task transition is mirrored back to the native issue
// lane by the same provider instance.
func TestStartNativeBridgeSmoke(t *testing.T) {
	pool := migratedPool(t)
	ctx := context.Background()

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin issue: %v", err)
	}
	iss, err := db.CreateIssue(ctx, tx, db.CreateIssueParams{
		ProjectID:   "maq",
		Title:       "native start smoke",
		Description: "smoke card",
		State:       "Todo",
		Priority:    2,
		Labels:      []string{pipeline.PipelineLabelName},
	})
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("create native issue: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit native issue: %v", err)
	}

	cfg := pipeline.TicketsConfig{
		Provider: "native",
		TeamID:   "maq",
		Project:  "brisa",
		Interval: 50 * time.Millisecond,
		// A non-git repo makes worktree provisioning fail best-effort, so the
		// smoke claims a plain task instead of touching the real checkout.
		Repo: t.TempDir(),
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("native config rejected: %v", err)
	}
	prov, err := pipeline.NewProvider(cfg.Provider, "", pool)
	if err != nil {
		t.Fatalf("native provider: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pipeline.RunBridge(runCtx, pool, prov, cfg)
	}()

	var taskID string
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := pool.QueryRow(ctx, `SELECT task_id FROM ticket_issue_map WHERE issue_id = $1`, iss.ID).Scan(&taskID)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("native bridge did not claim %s: %v", iss.Key, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	deadline = time.Now().Add(10 * time.Second)
	for {
		var provider string
		var lastOK *time.Time
		err := pool.QueryRow(ctx, `SELECT provider, last_ok_at FROM bridge_heartbeat WHERE id = 1`).Scan(&provider, &lastOK)
		if err == nil && provider == "native" && lastOK != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("native bridge heartbeat not green: provider=%q lastOK=%v err=%v", provider, lastOK, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	// The claim leaves an unsynced pending_state ('In Progress') that wins
	// over the derived task status, so settle it first: the bridge claim is
	// projected to the native card before the task transition is mirrored.
	if _, err := pipeline.ReconcileOnce(ctx, pool, prov, cfg.TeamID); err != nil {
		t.Fatalf("native sync after claim: %v", err)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM issues WHERE id = $1`, iss.ID).Scan(&state); err != nil {
		t.Fatalf("read native issue state after claim: %v", err)
	}
	if state != pipeline.ColInProgress.String() {
		t.Fatalf("native issue state after claim = %q, want %q", state, pipeline.ColInProgress.String())
	}

	if _, err := pool.Exec(ctx, `UPDATE tasks SET status = 'review' WHERE id = $1`, taskID); err != nil {
		t.Fatalf("transition task to review: %v", err)
	}
	if _, err := pipeline.ReconcileOnce(ctx, pool, prov, cfg.TeamID); err != nil {
		t.Fatalf("native sync: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT state FROM issues WHERE id = $1`, iss.ID).Scan(&state); err != nil {
		t.Fatalf("read native issue state: %v", err)
	}
	if state != pipeline.ColInReview.String() {
		t.Fatalf("native issue state = %q, want %q", state, pipeline.ColInReview.String())
	}
}

func TestStartRejectsUnknownProvider(t *testing.T) {
	t.Setenv("MAQUINISTA_TICKETS_PROVIDER", "jira")
	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "team")
	t.Setenv("MAQUINISTA_TICKETS_API_KEY", "key")
	err := runOrchestratorStart(context.Background())
	if err == nil {
		t.Fatal("start accepted an unknown ticket provider")
	}
	if !strings.Contains(err.Error(), "supported: native, linear") {
		t.Fatalf("start error = %v; want the supported provider set", err)
	}
}

func TestStartRejectsNativeWithoutProject(t *testing.T) {
	t.Setenv("MAQUINISTA_TICKETS_PROVIDER", "native")
	t.Setenv("MAQUINISTA_TICKETS_TEAM_ID", "")
	err := runOrchestratorStart(context.Background())
	if err == nil {
		t.Fatal("start accepted native without a project id")
	}
	if !strings.Contains(err.Error(), "MAQUINISTA_TICKETS_TEAM_ID") {
		t.Fatalf("start error = %v; want it to name MAQUINISTA_TICKETS_TEAM_ID", err)
	}
}
