package a2a

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
	"github.com/maquinista-labs/maquinista/internal/soul"
	"github.com/maquinista-labs/maquinista/internal/taskscheduler"
)

func delegationSetup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := dbtest.PgContainerWithInit(t, func(pool *pgxpool.Pool) error {
		_, err := db.RunMigrations(pool)
		return err
	})
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role)
		VALUES ('planner','s','wp','planner','user')
	`); err != nil {
		t.Fatal(err)
	}
	// Migration 064 seeds the coordinator row and its soul; only the
	// specialist needs a row here.
	if err := soul.CreateFromTemplate(ctx, pool, "planner", "planner", soul.Overrides{}); err != nil {
		t.Fatalf("planner soul: %v", err)
	}
	return pool
}

func TestSendToAgent_DeliversAndIsIdempotent(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	first, err := SendToAgent(ctx, pool, "alpha", "beta", "hello peer", "send:test-1")
	if err != nil {
		t.Fatalf("SendToAgent: %v", err)
	}
	if first.InboxID.String() == "" || first.ConversationID.String() == "" {
		t.Fatalf("empty delivery ids: %+v", first)
	}

	var fromKind, fromID, origin string
	if err := pool.QueryRow(ctx, `
		SELECT from_kind, from_id, origin_channel FROM agent_inbox WHERE id=$1
	`, first.InboxID).Scan(&fromKind, &fromID, &origin); err != nil {
		t.Fatal(err)
	}
	if fromKind != "agent" || fromID != "alpha" || origin != "a2a" {
		t.Errorf("inbox row = %s/%s/%s, want agent/alpha/a2a", fromKind, fromID, origin)
	}

	var kind string
	if err := pool.QueryRow(ctx, `
		SELECT kind FROM conversations WHERE id=$1
	`, first.ConversationID).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "a2a" {
		t.Errorf("conversation kind = %q, want a2a", kind)
	}

	// The same idempotency key must converge on the first row, not duplicate.
	replay, err := SendToAgent(ctx, pool, "alpha", "beta", "hello peer", "send:test-1")
	if err != nil {
		t.Fatalf("SendToAgent replay: %v", err)
	}
	if replay.InboxID != first.InboxID || replay.ConversationID != first.ConversationID {
		t.Errorf("replay ids = %+v, want %+v", replay, first)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id='send:test-1'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("delivery rows = %d, want 1", n)
	}
}

func TestSendToAgent_RejectsKeyBoundToDifferentTarget(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window) VALUES ('gamma','s','wg')
	`); err != nil {
		t.Fatal(err)
	}

	first, err := SendToAgent(ctx, pool, "alpha", "beta", "hello beta", "send:shared-key")
	if err != nil {
		t.Fatalf("SendToAgent first: %v", err)
	}

	// The idempotency key is global per origin channel. Reusing it for another
	// target must not replay beta's row (the caller would stamp the new target
	// as owner/audit around a delivery that never went there).
	if _, err := SendToAgent(ctx, pool, "alpha", "gamma", "hello gamma", "send:shared-key"); !errors.Is(err, ErrExternalMsgIDConflict) {
		t.Fatalf("SendToAgent different target = %v, want ErrExternalMsgIDConflict", err)
	}

	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id='send:shared-key'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("delivery rows = %d, want 1", n)
	}

	// The same target still replays the original row.
	replay, err := SendToAgent(ctx, pool, "alpha", "beta", "hello beta", "send:shared-key")
	if err != nil {
		t.Fatalf("SendToAgent same-target replay: %v", err)
	}
	if replay.InboxID != first.InboxID || replay.ConversationID != first.ConversationID {
		t.Errorf("replay ids = %+v, want %+v", replay, first)
	}
}

func TestDelegateTask_StampsOwnerAndCarriesTaskID(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, body, status, origin_channel, origin_chat_id, origin_thread_id)
		VALUES ('t-delegate', 'Fix the parser', 'The parser drops the last token.', 'ready',
		        'telegram', -100, '42')
	`); err != nil {
		t.Fatal(err)
	}

	d, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-delegate",
		Instruction: "Plan the parser fix.",
	})
	if err != nil {
		t.Fatalf("DelegateTask: %v", err)
	}
	if d.AgentID != "planner" || d.TaskID != "t-delegate" {
		t.Fatalf("delegation = %+v", d)
	}

	var owner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id='t-delegate'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "planner" {
		t.Errorf("task owner = %q, want planner", owner)
	}

	var content []byte
	if err := pool.QueryRow(ctx,
		`SELECT content FROM agent_inbox WHERE id=$1`, d.InboxID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	text := string(content)
	for _, want := range []string{"t-delegate", "Plan the parser fix.", "planner"} {
		if !strings.Contains(text, want) {
			t.Errorf("delegation text missing %q: %s", want, text)
		}
	}

	var notes int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='t-delegate' AND kind='delegation'
	`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Errorf("delegation context rows = %d, want 1", notes)
	}

	// A replay with the default idempotency key does not mint a second inbox
	// row or a second audit note.
	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-delegate",
	}); err != nil {
		t.Fatalf("DelegateTask replay: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE agent_id='planner' AND from_id='coordinator' AND origin_channel='a2a'
	`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("planner inbox rows = %d, want 1 after replay", n)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='t-delegate' AND kind='delegation'
	`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if notes != 1 {
		t.Errorf("delegation context rows = %d, want 1 after replay", notes)
	}
}

func TestDelegateTask_RecordsCustomKeyAndRejectsOtherTarget(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role)
		VALUES ('coder','s','wc','coder','user')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES
			('t-custom-key', 'Custom key', 'ready'),
			('t-other-target', 'Other target', 'ready')
	`); err != nil {
		t.Fatal(err)
	}
	// Pre-stamp target B's owner so the conflicting hand-off also proves the
	// failed-send release is scoped to the actual target.
	if _, err := pool.Exec(ctx, `
		UPDATE tasks SET owner_agent_id='coder' WHERE id='t-other-target'
	`); err != nil {
		t.Fatal(err)
	}

	d, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-custom-key",
		ExternalMsgID: "custom:delegation-key",
	})
	if err != nil {
		t.Fatalf("DelegateTask custom key: %v", err)
	}

	var key string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(metadata->>'delegation_msg_id', '') FROM tasks WHERE id='t-custom-key'
	`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if key != "custom:delegation-key" {
		t.Errorf("recorded delegation key = %q, want custom:delegation-key", key)
	}

	// The same key bound to planner must not be replayed for coder. The failed
	// hand-off releases coder's pre-set owner so the scheduler can reclaim it.
	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "coder", TaskID: "t-other-target",
		ExternalMsgID: "custom:delegation-key",
	}); !errors.Is(err, ErrExternalMsgIDConflict) {
		t.Fatalf("DelegateTask other target = %v, want ErrExternalMsgIDConflict", err)
	}
	var owner string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(owner_agent_id, '') FROM tasks WHERE id='t-other-target'
	`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		t.Errorf("other target owner = %q after refused hand-off, want released", owner)
	}

	// A same-target replay converges on the original delivery and keeps the key.
	replay, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-custom-key",
		ExternalMsgID: "custom:delegation-key",
	})
	if err != nil {
		t.Fatalf("DelegateTask custom-key replay: %v", err)
	}
	if replay.InboxID != d.InboxID {
		t.Errorf("replay inbox = %s, want %s", replay.InboxID, d.InboxID)
	}
	var deliveries int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id='custom:delegation-key'
	`).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Errorf("delivery rows = %d, want 1", deliveries)
	}
}

func TestDelegateTask_RequiresAllowDelegation(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()
	if err := soul.CreateFromTemplate(ctx, pool, "alpha", "", soul.Overrides{}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES ('t-denied', 'Nope', 'ready')
	`); err != nil {
		t.Fatal(err)
	}
	_, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "alpha", To: "beta", TaskID: "t-denied",
	})
	if !errors.Is(err, ErrDelegationDenied) {
		t.Fatalf("want ErrDelegationDenied, got %v", err)
	}
}

func TestDelegateTask_RejectsDifferentOwner(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, owner_agent_id)
		VALUES ('t-owned', 'Owned', 'ready', 'coordinator')
	`); err != nil {
		t.Fatal(err)
	}
	_, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-owned",
	})
	if !errors.Is(err, ErrTaskOwned) {
		t.Fatalf("want ErrTaskOwned, got %v", err)
	}
}

func TestDelegateTask_ConcurrentClaimsHaveOneWinner(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window, handle, role)
		VALUES ('coder','s','wc','coder','user')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES ('t-race', 'Race', 'ready')
	`); err != nil {
		t.Fatal(err)
	}

	type result struct {
		target string
		d      *Delegation
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, target := range []string{"planner", "coder"} {
		target := target
		go func() {
			<-start
			d, err := DelegateTask(ctx, pool, DelegationRequest{
				From: "coordinator", To: target, TaskID: "t-race",
			})
			results <- result{target: target, d: d, err: err}
		}()
	}
	close(start)

	var winner string
	successes, owned := 0, 0
	for i := 0; i < 2; i++ {
		r := <-results
		switch {
		case r.err == nil:
			successes++
			winner = r.target
		case errors.Is(r.err, ErrTaskOwned):
			owned++
		default:
			t.Fatalf("unexpected delegate error for %s: %v", r.target, r.err)
		}
	}
	if successes != 1 || owned != 1 {
		t.Fatalf("successes=%d ErrTaskOwned=%d, want exactly one of each", successes, owned)
	}

	var owner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id='t-race'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != winner {
		t.Errorf("task owner = %q, want race winner %q", owner, winner)
	}
	var deliveries, notes int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id LIKE 'delegate:t-race:%'
	`).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='t-race' AND kind='delegation'
	`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 || notes != 1 {
		t.Errorf("deliveries=%d audit notes=%d, want 1/1", deliveries, notes)
	}
}

func TestDelegateTask_SendFailureRollsBackOwnership(t *testing.T) {
	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "1")
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES ('t-send-fail', 'No send', 'ready')
	`); err != nil {
		t.Fatal(err)
	}

	_, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-send-fail",
	})
	if !errors.Is(err, ErrLoopGuardTripped) {
		t.Fatalf("want ErrLoopGuardTripped, got %v", err)
	}

	var owner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id='t-send-fail'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		t.Errorf("task owner = %q after failed send, want unowned", owner)
	}
	var deliveries, notes int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id LIKE 'delegate:t-send-fail:%'
	`).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM task_context
		WHERE task_id='t-send-fail' AND kind='delegation'
	`).Scan(&notes); err != nil {
		t.Fatal(err)
	}
	if deliveries != 0 || notes != 0 {
		t.Errorf("deliveries=%d audit notes=%d after failed send, want 0/0", deliveries, notes)
	}
}

func TestDelegateTask_RejectsTerminalTasks(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	cases := []struct {
		id, status, prState string
	}{
		{"t-done", "done", ""},
		{"t-failed", "failed", ""},
		{"t-merged", "review", "merged"},
		{"t-closed", "review", "closed"},
	}
	for _, tc := range cases {
		if _, err := pool.Exec(ctx, `
			INSERT INTO tasks (id, title, status, pr_state)
			VALUES ($1, 'Terminal', $2, NULLIF($3, ''))
		`, tc.id, tc.status, tc.prState); err != nil {
			t.Fatalf("insert %s: %v", tc.id, err)
		}
		_, err := DelegateTask(ctx, pool, DelegationRequest{
			From: "coordinator", To: "planner", TaskID: tc.id,
		})
		if !errors.Is(err, ErrTaskTerminal) {
			t.Errorf("%s (%s/%s): want ErrTaskTerminal, got %v", tc.id, tc.status, tc.prState, err)
		}
		var owner string
		if err := pool.QueryRow(ctx,
			`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id=$1`, tc.id).Scan(&owner); err != nil {
			t.Fatal(err)
		}
		if owner != "" {
			t.Errorf("%s owner = %q after refused delegation, want unowned", tc.id, owner)
		}
	}
}

func TestDelegateTask_OwnerAddressedTaskIsNotSchedulerClaimed(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('t-delegated', 'Delegated', 'ready', '/tmp/delegated-worktree')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-delegated",
	}); err != nil {
		t.Fatalf("DelegateTask: %v", err)
	}

	spawned := false
	ok, err := taskscheduler.DispatchOne(ctx, pool, taskscheduler.Config{
		EnsureAgent: func(_ context.Context, _, taskID string) (string, error) {
			spawned = true
			return "impl-" + taskID, nil
		},
	})
	if err != nil {
		t.Fatalf("DispatchOne: %v", err)
	}
	if ok || spawned {
		t.Fatalf("scheduler claimed owner-addressed task: dispatched=%v spawned=%v", ok, spawned)
	}

	var status, owner, claimedBy string
	if err := pool.QueryRow(ctx, `
		SELECT status, COALESCE(owner_agent_id,''), COALESCE(claimed_by,'')
		FROM tasks WHERE id='t-delegated'
	`).Scan(&status, &owner, &claimedBy); err != nil {
		t.Fatal(err)
	}
	if status != "ready" || owner != "planner" || claimedBy != "" {
		t.Errorf("task = status:%q owner:%q claimed_by:%q, want ready/planner/empty", status, owner, claimedBy)
	}
}

func TestDelegateTask_RejectsClaimedOrNonReadyTask(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	cases := []struct {
		id, status, claimedBy string
	}{
		{"t-claimed", "claimed", "impl-1"},
		{"t-review", "review", ""},
		{"t-parked", "pending_approval", ""},
	}
	for _, tc := range cases {
		if _, err := pool.Exec(ctx, `
			INSERT INTO tasks (id, title, status, claimed_by)
			VALUES ($1, 'In flight', $2, NULLIF($3, ''))
		`, tc.id, tc.status, tc.claimedBy); err != nil {
			t.Fatalf("insert %s: %v", tc.id, err)
		}
		_, err := DelegateTask(ctx, pool, DelegationRequest{
			From: "coordinator", To: "planner", TaskID: tc.id,
		})
		if !errors.Is(err, ErrTaskNotReady) {
			t.Errorf("%s (%s/%s): want ErrTaskNotReady, got %v", tc.id, tc.status, tc.claimedBy, err)
		}
	}
}

func TestDelegateTask_FailedRedispatchKeepsPriorDelegationOwner(t *testing.T) {
	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "2")
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES ('t-redispatch', 'Redispatch', 'ready')
	`); err != nil {
		t.Fatal(err)
	}

	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-redispatch",
		ExternalMsgID: "custom:first-handoff",
	}); err != nil {
		t.Fatalf("first DelegateTask: %v", err)
	}

	// The second hand-off trips the pair cap. Its failure must not release the
	// owner from the first, successful delegation (the specialist may still be
	// working the task).
	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-redispatch",
		ExternalMsgID: "custom:second-handoff",
	}); !errors.Is(err, ErrLoopGuardTripped) {
		t.Fatalf("second DelegateTask = %v, want ErrLoopGuardTripped", err)
	}

	var owner, key string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(owner_agent_id, ''),
		       COALESCE(metadata->>'delegation_msg_id', '')
		FROM tasks WHERE id='t-redispatch'
	`).Scan(&owner, &key); err != nil {
		t.Fatal(err)
	}
	if owner != "planner" {
		t.Errorf("owner = %q after failed redispatch, want planner (prior hand-off keeps the reservation)", owner)
	}
	if key != "custom:first-handoff" {
		t.Errorf("recorded key = %q, want the first successful hand-off", key)
	}
	var deliveries int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND agent_id='planner'
		  AND external_msg_id IN ('custom:first-handoff','custom:second-handoff')
	`).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Errorf("delegation deliveries = %d, want only the first hand-off", deliveries)
	}
}

func TestDelegateTask_PreOwnedSendFailureReleasesOwnerAndKeepsGuardEvent(t *testing.T) {
	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "1")
	pool := delegationSetup(t)
	ctx := context.Background()
	// The coordinator's documented create path stamps the owner before the
	// first send. A blocked hand-off must not leave that reservation behind.
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, owner_agent_id)
		VALUES ('t-preowned', 'Pre-owned', 'ready', 'planner')
	`); err != nil {
		t.Fatal(err)
	}

	_, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-preowned",
	})
	if !errors.Is(err, ErrLoopGuardTripped) {
		t.Fatalf("want ErrLoopGuardTripped, got %v", err)
	}

	var owner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id='t-preowned'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		t.Errorf("task owner = %q after failed send, want unowned", owner)
	}
	var deliveries, guardEvents int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id LIKE 'delegate:t-preowned:%'
	`).Scan(&deliveries); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE origin_channel='a2a' AND external_msg_id LIKE 'loopguard:delegate:t-preowned:%'
	`).Scan(&guardEvents); err != nil {
		t.Fatal(err)
	}
	if deliveries != 0 {
		t.Errorf("delegation deliveries = %d, want 0 after blocked send", deliveries)
	}
	if guardEvents != 1 {
		t.Errorf("loop-guard events = %d, want 1 visible in the timeline", guardEvents)
	}
}

func TestDelegateTask_CanonicalizesSenderHandle(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status) VALUES ('t-handle-from', 'Handle from', 'ready')
	`); err != nil {
		t.Fatal(err)
	}

	d, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "COORDINATOR", To: "PLANNER", TaskID: "t-handle-from",
	})
	if err != nil {
		t.Fatalf("DelegateTask via handles: %v", err)
	}

	var fromID string
	if err := pool.QueryRow(ctx,
		`SELECT from_id FROM agent_inbox WHERE id=$1`, d.InboxID).Scan(&fromID); err != nil {
		t.Fatal(err)
	}
	if fromID != "coordinator" {
		t.Errorf("inbox from_id = %q, want canonical id coordinator", fromID)
	}
	var auditAgent string
	if err := pool.QueryRow(ctx, `
		SELECT agent_id FROM task_context
		WHERE task_id='t-handle-from' AND kind='delegation'
	`).Scan(&auditAgent); err != nil {
		t.Fatal(err)
	}
	if auditAgent != "coordinator" {
		t.Errorf("delegation audit agent = %q, want canonical id coordinator", auditAgent)
	}
}

func TestDelegateTask_RequeueClearsOwnerAndSchedulerClaims(t *testing.T) {
	pool := delegationSetup(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO tasks (id, title, status, worktree_path)
		VALUES ('t-requeue', 'Requeue delegated', 'ready', '/tmp/t-requeue')
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := DelegateTask(ctx, pool, DelegationRequest{
		From: "coordinator", To: "planner", TaskID: "t-requeue",
	}); err != nil {
		t.Fatalf("DelegateTask: %v", err)
	}

	// The delegated owner round ends in a needs-human park; the operator
	// resolves it through the sanctioned requeue transition.
	if _, err := pool.Exec(ctx, `
		UPDATE tasks SET status='pending_approval', claimed_by=NULL, claimed_at=NULL
		WHERE id='t-requeue'
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.RequeueTask(pool, "t-requeue", "operator"); err != nil {
		t.Fatalf("RequeueTask: %v", err)
	}
	var owner string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(owner_agent_id,'') FROM tasks WHERE id='t-requeue'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		t.Fatalf("owner = %q after requeue, want cleared so the scheduler can claim", owner)
	}

	spawned := false
	ok, err := taskscheduler.DispatchOne(ctx, pool, taskscheduler.Config{
		EnsureAgent: func(_ context.Context, _, taskID string) (string, error) {
			spawned = true
			id := "impl-" + taskID
			if _, err := pool.Exec(ctx, `
				INSERT INTO agents (id, tmux_session, tmux_window, status, task_id)
				VALUES ($1, 's', $1, 'working', $2)
			`, id, taskID); err != nil {
				return "", err
			}
			return id, nil
		},
	})
	if err != nil {
		t.Fatalf("DispatchOne: %v", err)
	}
	if !ok || !spawned {
		t.Fatalf("scheduler did not claim requeued task: dispatched=%v spawned=%v", ok, spawned)
	}
}
