package pipeline

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// A stale merger lock is taken over: the old live row is retired, its pane is
// killed, and the new leg acquires the same task lock (MAQ-438).
func TestMergerStaleLock_TakeoverSpawnsAndKillsOld(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ($1, 'locked', 'ready_to_merge', '/tmp/wt-lock')
	`, taskID)
	seedMergeConflictMarker(t, pool, taskID, mergeConflictMarker{
		EntryID: 61, Attempt: 1, Base: "main", Branch: "t-lock/feature", Files: []string{"x.go"},
	}, "0 seconds")

	oldAgent := "merger-" + taskID
	seedMerger(t, pool, oldAgent, taskID, "")
	execOK(t, pool, `
		INSERT INTO merger_locks (task_id, agent_id, heartbeat_at, acquired_at)
		VALUES ($1, $2, NOW() - INTERVAL '20 minutes', NOW() - INTERVAL '1 hour')
	`, taskID, oldAgent)

	var killed []string
	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := mergerPassWith(ctx, pool, sp, parkFanout{}, "sess", func(session, window string) error {
		killed = append(killed, window)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if got := mergerAgentStatus(t, pool, oldAgent); got != "dead" {
		t.Errorf("old merger = %s, want dead (stale lock takeover)", got)
	}
	if len(killed) != 1 || killed[0] != "tmux:"+oldAgent {
		t.Errorf("killed windows = %v, want [tmux:%s]", killed, oldAgent)
	}
	if len(sp.spawns) != 1 || sp.spawns[0].TaskID != taskID {
		t.Fatalf("spawns = %+v, want one replacement merger for %s", sp.spawns, taskID)
	}
	var holder string
	if err := pool.QueryRow(ctx,
		`SELECT agent_id FROM merger_locks WHERE task_id = $1`, taskID).Scan(&holder); err != nil {
		t.Fatalf("lock row after takeover: %v", err)
	}
	if holder != sp.spawns[0].AgentID {
		t.Errorf("lock holder = %s, want the new merger %s", holder, sp.spawns[0].AgentID)
	}
}

// A fresh lock blocks a second leg even when no live merger row exists (the
// crash-after-acquire shape); once the heartbeat goes stale, the next pass
// takes over.
func TestMergerFreshLock_BlocksUntilStale(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ($1, 'locked', 'ready_to_merge', '/tmp/wt-lock2')
	`, taskID)
	seedMergeConflictMarker(t, pool, taskID, mergeConflictMarker{
		EntryID: 62, Attempt: 1, Base: "main", Branch: "t-lock2/feature", Files: []string{"y.go"},
	}, "0 seconds")
	execOK(t, pool, `
		INSERT INTO merger_locks (task_id, agent_id, heartbeat_at, acquired_at)
		VALUES ($1, 'crashed-merger', NOW(), NOW())
	`, taskID)

	sp := &fakeSpawner{t: t, pool: pool, insertRow: true}
	if err := mergerPass(ctx, pool, sp, parkFanout{}); err != nil {
		t.Fatal(err)
	}
	if len(sp.spawns) != 0 {
		t.Fatalf("spawns = %d, want 0 while the lock heartbeat is fresh", len(sp.spawns))
	}

	execOK(t, pool, `UPDATE merger_locks SET heartbeat_at = NOW() - INTERVAL '20 minutes' WHERE task_id = $1`, taskID)
	if err := mergerPass(ctx, pool, sp, parkFanout{}); err != nil {
		t.Fatal(err)
	}
	if len(sp.spawns) != 1 {
		t.Fatalf("spawns = %d, want 1 after the lock went stale", len(sp.spawns))
	}
}

// Transcript growth refreshes only the matching merger lock.
func TestTouchMergerLock_RefreshesHeartbeat(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID := fmt.Sprintf("t-%d", nextTaskNum())
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ($1, 't', 'ready_to_merge')`, taskID)
	execOK(t, pool, `
		INSERT INTO merger_locks (task_id, agent_id, heartbeat_at, acquired_at)
		VALUES ($1, 'merger-a', NOW() - INTERVAL '1 hour', NOW() - INTERVAL '2 hours')
	`, taskID)

	TouchMergerLock(ctx, pool, "someone-else")
	var old time.Time
	if err := pool.QueryRow(ctx, `SELECT heartbeat_at FROM merger_locks WHERE task_id=$1`, taskID).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if time.Since(old) < 50*time.Minute {
		t.Fatal("a non-holder touched the lock")
	}

	TouchMergerLock(ctx, pool, "merger-a")
	var fresh time.Time
	if err := pool.QueryRow(ctx, `SELECT heartbeat_at FROM merger_locks WHERE task_id=$1`, taskID).Scan(&fresh); err != nil {
		t.Fatal(err)
	}
	if time.Since(fresh) > time.Minute {
		t.Fatal("the holder's heartbeat was not refreshed")
	}
}

// The resolve verb sweeps every lingering merger session for the task before
// its replacement spawns — even a row already marked dead but whose pane
// survived (the PR #216 zombie shape) (MAQ-438).
func TestResolveComment_SweepsLingeringMergerSessions(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	taskID, _ := seedResolveTask(t, pool, "pending_approval")

	oldAgent := "merger-old-" + taskID
	seedMerger(t, pool, oldAgent, taskID, "")
	execOK(t, pool, `UPDATE agents SET status='dead' WHERE id=$1`, oldAgent)
	execOK(t, pool, `
		INSERT INTO merger_locks (task_id, agent_id, heartbeat_at, acquired_at)
		VALUES ($1, $2, NOW(), NOW())
	`, taskID, oldAgent)

	var killed []string
	sp := &fakeMergerSpawner{t: t, pool: pool, insertRow: true}
	d := CommentDeps{
		Pool:   pool,
		Source: &fakeComments{},
		Auth:   GhCommandsConfig{AllowedLogins: []string{"alice"}},
		Merge: MergeConfig{Mode: MergeModeGH, SessionName: "sess", KillWindow: func(session, window string) error {
			killed = append(killed, window)
			return nil
		}},
		Spawn: sp,
	}
	disp, err := DispatchCommentCommand(ctx, d, nil, 9,
		PRComment{ID: 711, Author: "alice", Body: "maquinista resolve"})
	if err != nil || disp != DispOK {
		t.Fatalf("disp=%q err=%v", disp, err)
	}
	if len(killed) != 1 || killed[0] != "tmux:"+oldAgent {
		t.Errorf("killed windows = %v, want [tmux:%s]", killed, oldAgent)
	}
	if len(sp.calls) != 1 {
		t.Fatalf("spawn calls = %d, want 1", len(sp.calls))
	}
	var holder string
	if err := pool.QueryRow(ctx,
		`SELECT agent_id FROM merger_locks WHERE task_id = $1`, taskID).Scan(&holder); err != nil {
		t.Fatalf("lock row after resolve: %v", err)
	}
	if holder != sp.calls[0].AgentID {
		t.Errorf("lock holder = %s, want the resolve merger %s", holder, sp.calls[0].AgentID)
	}
}
