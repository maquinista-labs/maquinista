package monitor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/config"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/state"
)

func captureTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
}

func captureTestMonitor(t *testing.T, pool *pgxpool.Pool, runDir string, enabled bool) *Monitor {
	t.Helper()
	cfg := &config.Config{
		MaquinistaDir:       t.TempDir(),
		MonitorPollInterval: 2,
		SandboxRunDir:       runDir,
		TranscriptPersist:   enabled,
	}
	return New(cfg, state.NewState(), state.NewMonitorState(), nil, pool)
}

// TestCaptureTerminalTranscriptsLifecycle pins ADR-0032's capture contract:
// flag-off is a no-op, a terminal leg copies the complete mirror, a replay is
// idempotent, and growth adds exactly one new version row.
func TestCaptureTerminalTranscriptsLifecycle(t *testing.T) {
	pool := captureTestPool(t)
	defer pool.Close()
	ctx := context.Background()

	const agentID = "reviewer-capture-r1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, runner_type)
		VALUES ($1, 's', $2, 'stopped', 'pi')
	`, agentID, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	runDir := t.TempDir()
	mirrorDir := filepath.Join(runDir, agentID, "transcript")
	if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
		t.Fatalf("mkdir mirror: %v", err)
	}
	path := filepath.Join(mirrorDir, "session.jsonl")
	first := `{"type":"message","message":{"role":"user","content":[{"type":"text","text":"hello"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(first), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	// Flag off: zero rows, no behavior change.
	off := captureTestMonitor(t, pool, runDir, false)
	if err := off.CaptureTerminalTranscripts(ctx); err != nil {
		t.Fatalf("capture off: %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcripts`).Scan(&count); err != nil {
		t.Fatalf("count off: %v", err)
	}
	if count != 0 {
		t.Fatalf("flag off wrote %d rows; want 0", count)
	}

	m := captureTestMonitor(t, pool, runDir, true)
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		t.Fatalf("capture on: %v", err)
	}
	// Re-capture without growth is a no-op.
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		t.Fatalf("recapture: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcripts`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("capture rows = %d; want 1", count)
	}

	var reason, sha string
	var content []byte
	if err := pool.QueryRow(ctx, `
		SELECT capture_reason, sha256, content FROM transcripts WHERE agent_id = $1
	`, agentID).Scan(&reason, &sha, &content); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if reason != "stop" || string(content) != first {
		t.Fatalf("captured reason=%q content=%q", reason, string(content))
	}
	if len(sha) != 64 {
		t.Fatalf("sha256 = %q; want 64 hex chars", sha)
	}

	// Growth after the transition (e.g. final flush) adds one version.
	second := first + `{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(second), 0o644); err != nil {
		t.Fatalf("append transcript: %v", err)
	}
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		t.Fatalf("capture growth: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcripts`).Scan(&count); err != nil {
		t.Fatalf("count growth: %v", err)
	}
	if count != 2 {
		t.Fatalf("capture rows after growth = %d; want 2", count)
	}
}

// TestCaptureTerminalTranscripts_IdleTaskAgent pins the release-transition
// association (ADR-0032): db.MarkDone clears task_id and leaves last_task_id
// in its place, so an ordinary executor row released to idle is captured with
// the leg's task_id — not skipped by the pipeline-role allow-list.
func TestCaptureTerminalTranscripts_IdleTaskAgent(t *testing.T) {
	pool := captureTestPool(t)
	defer pool.Close()
	ctx := context.Background()

	const agentID = "executor-capture-r1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, role, runner_type, last_task_id)
		VALUES ($1, 's', $2, 'idle', 'executor', 'pi', 'task-capture-1')
	`, agentID, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	runDir := t.TempDir()
	mirrorDir := filepath.Join(runDir, agentID, "transcript")
	if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
		t.Fatalf("mkdir mirror: %v", err)
	}
	path := filepath.Join(mirrorDir, "session.jsonl")
	if err := os.WriteFile(path, []byte(`{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}`+"\n"), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	m := captureTestMonitor(t, pool, runDir, true)
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		t.Fatalf("capture: %v", err)
	}

	var taskID, reason string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(task_id, ''), capture_reason FROM transcripts WHERE agent_id = $1
	`, agentID).Scan(&taskID, &reason); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if taskID != "task-capture-1" {
		t.Fatalf("transcript task_id = %q, want task-capture-1", taskID)
	}
	if reason != "leg-end" {
		t.Fatalf("capture reason = %q, want leg-end", reason)
	}
}

// TestCaptureAtStopTransition_MidWrite is ADR-0032's falsify-first assumption
// (R3): capture at the stop transition must see the mirror bytes written up to
// that moment, before the VM/pane teardown can reap the disk. A later flush
// (the runner's final write) becomes a second version on the next sweep — the
// stop capture is never silently overwritten.
func TestCaptureAtStopTransition_MidWrite(t *testing.T) {
	pool := captureTestPool(t)
	defer pool.Close()
	ctx := context.Background()

	const agentID = "reviewer-stop-midwrite"
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, status, runner_type)
		VALUES ($1, 's', $2, 'working', 'pi')
	`, agentID, agentID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}

	runDir := t.TempDir()
	mirrorDir := filepath.Join(runDir, agentID, "transcript")
	if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
		t.Fatalf("mkdir mirror: %v", err)
	}
	path := filepath.Join(mirrorDir, "session.jsonl")
	first := `{"type":"message","message":{"role":"user","content":[{"type":"text","text":"start"}]}}` + "\n"
	second := `{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"mid-write"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(first+second), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	m := captureTestMonitor(t, pool, runDir, true)

	// The stop transition stamps the row, then captures before teardown.
	if _, err := pool.Exec(ctx, `
		UPDATE agents SET status='stopped', stop_requested=TRUE, last_seen=NOW() WHERE id=$1
	`, agentID); err != nil {
		t.Fatalf("stop transition: %v", err)
	}
	if err := m.CaptureAgentTranscript(ctx, agentID, "stop"); err != nil {
		t.Fatalf("capture at stop: %v", err)
	}

	var count int
	var content []byte
	var reason string
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM transcripts WHERE agent_id=$1
	`, agentID).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("stop capture rows = %d; want 1", count)
	}
	if err := pool.QueryRow(ctx, `
		SELECT content, capture_reason FROM transcripts WHERE agent_id=$1
	`, agentID).Scan(&content, &reason); err != nil {
		t.Fatalf("read stop row: %v", err)
	}
	if string(content) != first+second || reason != "stop" {
		t.Fatalf("stop capture reason=%q content=%q; want complete mid-write file", reason, string(content))
	}

	// The runner's final flush after the stop transition is a new version.
	final := second + `{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"flushed"}]}}` + "\n"
	if err := os.WriteFile(path, []byte(first+final), 0o644); err != nil {
		t.Fatalf("append flush: %v", err)
	}
	if err := m.CaptureTerminalTranscripts(ctx); err != nil {
		t.Fatalf("sweep after flush: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcripts WHERE agent_id=$1`, agentID).Scan(&count); err != nil {
		t.Fatalf("count after flush: %v", err)
	}
	if count != 2 {
		t.Fatalf("rows after flush = %d; want 2", count)
	}
}
