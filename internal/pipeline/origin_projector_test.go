package pipeline

// ADR-0027 decision 5 / MAQ-442: the origin projector is deterministic,
// idempotent, reads task state from Postgres, and delivers explicit
// channel_deliveries rows to the thread that asked.

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// seedOriginTask creates a task born in a Telegram thread. The caller owns
// the lifecycle transitions so each test can pin one event at a time.
func seedOriginTask(t *testing.T, pool *pgxpool.Pool, taskID, status string) {
	t.Helper()
	execOK(t, pool, `
		INSERT INTO tasks (id, title, status, origin_channel, origin_chat_id, origin_thread_id)
		VALUES ($1, $2, $3, 'telegram', -100123456, '77')
	`, taskID, "task "+taskID, status)
}

// originDeliveryTexts reads the origin deliveries for one task, oldest first.
func originDeliveryTexts(t *testing.T, pool *pgxpool.Pool, taskID string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT o.content->>'text'
		FROM   channel_deliveries d
		JOIN   agent_outbox o ON o.id = d.outbox_id
		WHERE  d.binding_type = 'origin'
		  AND  o.content->>'task_id' = $1
		ORDER  BY d.created_at, d.id`, taskID)
	if err != nil {
		t.Fatalf("query origin deliveries: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatalf("scan origin delivery: %v", err)
		}
		out = append(out, text)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("origin delivery rows: %v", err)
	}
	return out
}

func originDeliveryCount(t *testing.T, pool *pgxpool.Pool, taskID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*)
		FROM   channel_deliveries d
		JOIN   agent_outbox o ON o.id = d.outbox_id
		WHERE  d.binding_type = 'origin'
		  AND  o.content->>'task_id' = $1`, taskID).Scan(&n); err != nil {
		t.Fatalf("count origin deliveries: %v", err)
	}
	return n
}

func TestOriginProjector_LifecycleAndIdempotency(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "op-life"

	seedOriginTask(t, pool, taskID, "ready")

	if n, err := ProjectOriginOnce(ctx, pool); err != nil || n != 1 {
		t.Fatalf("first projection = (%d, %v), want one created delivery", n, err)
	}
	// A replay (same state, missed NOTIFY, daemon restart) must not duplicate.
	for i := 0; i < 3; i++ {
		if n, err := ProjectOriginOnce(ctx, pool); err != nil || n != 0 {
			t.Fatalf("replay %d = (%d, %v), want no new deliveries", i, n, err)
		}
	}
	if got := originDeliveryCount(t, pool, taskID); got != 1 {
		t.Fatalf("deliveries after replays = %d, want 1", got)
	}

	steps := []struct {
		status string
		want   string
	}{
		{"claimed", "being worked on"},
		{"review", "is in review"},
		{"pending_approval", "needs a human decision"},
		{"done", "is done"},
	}
	for i, step := range steps {
		execOK(t, pool, `UPDATE tasks SET status = $2 WHERE id = $1`, taskID, step.status)
		if n, err := ProjectOriginOnce(ctx, pool); err != nil || n != 1 {
			t.Fatalf("project %s = (%d, %v), want one delivery", step.status, n, err)
		}
		texts := originDeliveryTexts(t, pool, taskID)
		if len(texts) != i+2 {
			t.Fatalf("deliveries after %s = %d, want %d", step.status, len(texts), i+2)
		}
		if got := texts[len(texts)-1]; !strings.Contains(got, step.want) {
			t.Errorf("%s delivery = %q, want substring %q", step.status, got, step.want)
		}
	}

	// Replaying the terminal state is still a no-op.
	if n, err := ProjectOriginOnce(ctx, pool); err != nil || n != 0 {
		t.Fatalf("terminal replay = (%d, %v), want no new deliveries", n, err)
	}
}

func TestOriginProjector_FailedAndNoOrigin(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()

	// A task with no origin fields is skipped silently, regardless of state.
	execOK(t, pool, `INSERT INTO tasks (id, title, status) VALUES ('op-no-origin', 'no origin', 'done')`)
	if n, err := ProjectOriginOnce(ctx, pool); err != nil || n != 0 {
		t.Fatalf("no-origin projection = (%d, %v), want (0, nil)", n, err)
	}

	seedOriginTask(t, pool, "op-failed", "failed")
	if n, err := ProjectOriginOnce(ctx, pool); err != nil || n != 2 {
		t.Fatalf("failed task projection = (%d, %v), want created + failed", n, err)
	}
	texts := originDeliveryTexts(t, pool, "op-failed")
	if len(texts) != 2 || !strings.Contains(texts[1], "failed") {
		t.Fatalf("failed deliveries = %q, want created + failed", texts)
	}
}

func TestOriginProjector_DeliversToOriginThread(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "op-target"
	seedOriginTask(t, pool, taskID, "review")

	if _, err := ProjectOriginOnce(ctx, pool); err != nil {
		t.Fatalf("project: %v", err)
	}

	var chatID int64
	var threadID, userID, channel, status string
	if err := pool.QueryRow(ctx, `
		SELECT d.chat_id, d.thread_id, d.user_id, d.channel, d.status
		FROM   channel_deliveries d
		JOIN   agent_outbox o ON o.id = d.outbox_id
		WHERE  d.binding_type = 'origin'
		  AND  o.content->>'task_id' = $1
		ORDER  BY d.created_at DESC
		LIMIT  1`, taskID).Scan(&chatID, &threadID, &userID, &channel, &status); err != nil {
		t.Fatalf("target delivery: %v", err)
	}
	if chatID != -100123456 || threadID != "77" || channel != "telegram" {
		t.Errorf("delivery target = (%d, %q, %q), want (-100123456, 77, telegram)", chatID, threadID, channel)
	}
	if userID != "origin" {
		t.Errorf("delivery user_id = %q, want origin fallback", userID)
	}
	// Pending means the stock dispatcher owns retries — the projector never
	// calls Telegram itself.
	if status != "pending" {
		t.Errorf("delivery status = %q, want pending (dispatcher-owned retry)", status)
	}
}

// TestOriginProjector_PipelineCopyUnaffected: the existing Pipeline-topic
// notify path still writes its own outbox row; the projector adds the origin
// delivery without replacing or suppressing that audit surface.
func TestOriginProjector_PipelineCopyUnaffected(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	const taskID = "op-pipeline-copy"
	seedOriginTask(t, pool, taskID, "done")

	if _, err := ProjectOriginOnce(ctx, pool); err != nil {
		t.Fatalf("project: %v", err)
	}
	if got := originDeliveryCount(t, pool, taskID); got != 2 {
		t.Fatalf("origin deliveries = %d, want created + done", got)
	}

	before := len(pipelineNotifyTextsPool(t, pool))
	if err := NotifyTask(ctx, pool, taskID, "pipeline audit copy"); err != nil {
		t.Fatalf("NotifyTask: %v", err)
	}
	after := pipelineNotifyTextsPool(t, pool)
	if len(after) != before+1 {
		t.Fatalf("pipeline outbox rows = %d, want %d (existing audit copy must survive)", len(after), before+1)
	}
	if !strings.Contains(after[len(after)-1], "pipeline audit copy") {
		t.Errorf("last pipeline note = %q, want the audit copy", after[len(after)-1])
	}
}
