package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/db"
	"github.com/maquinista-labs/maquinista/internal/dbtest"
)

func setup(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := dbtest.PgContainer(t)
	if _, err := db.RunMigrations(pool); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO agents (id, tmux_session, tmux_window) VALUES
			('alpha','s','wa'),
			('beta','s','wb')
	`); err != nil {
		t.Fatal(err)
	}
	return pool
}

// simulateBetaReplies watches for new inbox rows addressed to beta and
// emits an outbox row in response. This mimics what the sidecar/relay
// would do once the agent responds.
func simulateBetaReplies(ctx context.Context, t *testing.T, pool *pgxpool.Pool, answer string) {
	t.Helper()
	go func() {
		seen := map[string]bool{}
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			rows, err := pool.Query(ctx, `
				SELECT id::text, conversation_id::text FROM agent_inbox
				WHERE agent_id='beta' AND status='pending'
			`)
			if err != nil {
				return
			}
			type pendingRow struct{ ID, ConvoID string }
			var pending []pendingRow
			for rows.Next() {
				var e pendingRow
				if err := rows.Scan(&e.ID, &e.ConvoID); err != nil {
					continue
				}
				pending = append(pending, e)
			}
			rows.Close()
			for _, p := range pending {
				if seen[p.ID] {
					continue
				}
				seen[p.ID] = true
				out, _ := json.Marshal(map[string]string{"type": "text", "text": answer})
				_, _ = pool.Exec(ctx, `
					INSERT INTO agent_outbox
						(agent_id, conversation_id, in_reply_to, content)
					VALUES ('beta', $2::uuid, $1::uuid, $3::jsonb)
				`, p.ID, p.ConvoID, out)
			}
		}
	}()
}

func TestAskAgent_ReturnsReply(t *testing.T) {
	pool := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	simulateBetaReplies(ctx, t, pool, "42")

	rep, err := AskAgent(ctx, pool, "alpha", "beta", "what's the answer?", 5*time.Second)
	if err != nil {
		t.Fatalf("AskAgent: %v", err)
	}
	if rep == nil || rep.Text == "" {
		t.Fatalf("empty reply: %+v", rep)
	}
	if rep.Text != "42" {
		t.Errorf("reply text = %q, want 42", rep.Text)
	}
}

func TestAskAgent_HandleResolution(t *testing.T) {
	pool := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Give beta a handle.
	if _, err := pool.Exec(ctx, `UPDATE agents SET handle='reviewer' WHERE id='beta'`); err != nil {
		t.Fatal(err)
	}

	simulateBetaReplies(ctx, t, pool, "ok")

	rep, err := AskAgent(ctx, pool, "alpha", "reviewer", "lgtm?", 5*time.Second)
	if err != nil {
		t.Fatalf("AskAgent by handle: %v", err)
	}
	if rep.Text != "ok" {
		t.Errorf("want ok, got %q", rep.Text)
	}
}

func TestAskAgent_Timeout(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	// No simulated replier — AskAgent must time out.
	_, err := AskAgent(ctx, pool, "alpha", "beta", "never answered", 1*time.Second)
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("want ErrTimeout, got %v", err)
	}
}

func TestAskAgent_UnknownTarget(t *testing.T) {
	pool := setup(t)
	ctx := context.Background()

	_, err := AskAgent(ctx, pool, "alpha", "ghost", "hi", 1*time.Second)
	if !errors.Is(err, ErrUnknownAgent) {
		t.Errorf("want ErrUnknownAgent, got %v", err)
	}
}

func TestLoopGuardConfigFromEnv_DefaultsAndOverrides(t *testing.T) {
	t.Setenv(LoopGuardEnv, "")
	t.Setenv(LoopMaxEnv, "")
	cfg := LoopGuardConfigFromEnv()
	if !cfg.Enabled || cfg.Max != DefaultLoopMax || cfg.Max != 12 {
		t.Fatalf("defaults = %+v, want enabled max=12", cfg)
	}

	t.Setenv(LoopGuardEnv, "off")
	t.Setenv(LoopMaxEnv, "4")
	cfg = LoopGuardConfigFromEnv()
	if cfg.Enabled || cfg.Max != 4 {
		t.Fatalf("override = %+v, want disabled max=4", cfg)
	}

	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "not-a-number")
	cfg = LoopGuardConfigFromEnv()
	if !cfg.Enabled || cfg.Max != DefaultLoopMax {
		t.Fatalf("invalid max = %+v, want enabled max=12 fallback", cfg)
	}
}

func TestAskAgent_SyncQAReplyResetsLoopCounter(t *testing.T) {
	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "2")
	pool := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	simulateBetaReplies(ctx, t, pool, "answered")

	// Four Q&A turns against a cap of 2: each reply by beta resets the
	// consecutive-request counter, so no turn is blocked.
	for i := 0; i < 4; i++ {
		rep, err := AskAgent(ctx, pool, "alpha", "beta", "question", 5*time.Second)
		if err != nil {
			t.Fatalf("AskAgent turn %d: %v", i+1, err)
		}
		if rep.Text != "answered" {
			t.Fatalf("turn %d reply = %q, want answered", i+1, rep.Text)
		}
	}
}

func TestAskAgent_LoopGuardTripsWithoutReply(t *testing.T) {
	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "2")
	pool := setup(t)
	ctx := context.Background()

	// First request is delivered, then times out with no reply.
	if _, err := AskAgent(ctx, pool, "alpha", "beta", "no answer", 700*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("first AskAgent: want ErrTimeout, got %v", err)
	}
	// Second consecutive request would make the pair sequence 2 >= cap 2.
	if _, err := AskAgent(ctx, pool, "alpha", "beta", "again", 700*time.Millisecond); !errors.Is(err, ErrLoopGuardTripped) {
		t.Fatalf("second AskAgent: want ErrLoopGuardTripped, got %v", err)
	}

	var systems int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM agent_inbox
		WHERE from_kind='system' AND from_id='a2a-loop-guard'
		  AND agent_id='beta' AND status='processed'
	`).Scan(&systems); err != nil {
		t.Fatal(err)
	}
	if systems != 1 {
		t.Fatalf("system events = %d, want 1", systems)
	}
}

func TestAskAgent_UnthreadedReplyResetsLoopCounter(t *testing.T) {
	t.Setenv(LoopGuardEnv, "on")
	t.Setenv(LoopMaxEnv, "2")
	pool := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Mimic a runner that emits an outbox reply on the same conversation
	// without setting in_reply_to.
	go func() {
		seen := map[string]bool{}
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			rows, err := pool.Query(ctx, `
				SELECT id::text, conversation_id::text FROM agent_inbox
				WHERE agent_id='beta' AND status='pending'
			`)
			if err != nil {
				return
			}
			type pendingRow struct{ id, convo string }
			var pending []pendingRow
			for rows.Next() {
				var id, convo string
				if err := rows.Scan(&id, &convo); err == nil {
					pending = append(pending, pendingRow{id, convo})
				}
			}
			rows.Close()
			for _, p := range pending {
				if seen[p.id] {
					continue
				}
				seen[p.id] = true
				out, _ := json.Marshal(map[string]string{"type": "text", "text": "answered"})
				_, _ = pool.Exec(ctx, `
					INSERT INTO agent_outbox (agent_id, conversation_id, content)
					VALUES ('beta', $1::uuid, $2::jsonb)
				`, p.convo, out)
			}
		}
	}()

	for i := 0; i < 4; i++ {
		rep, err := AskAgent(ctx, pool, "alpha", "beta", "question", 5*time.Second)
		if err != nil {
			t.Fatalf("AskAgent turn %d: %v", i+1, err)
		}
		if rep.Text != "answered" {
			t.Fatalf("turn %d reply = %q, want answered", i+1, rep.Text)
		}
	}
}
