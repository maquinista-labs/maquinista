package bot

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/maquinista-labs/maquinista/internal/pipeline"
)

// RunTopicProvisioner runs as a background goroutine. Every 15 s it:
//   - creates Telegram forum topics for user agents that have none, and
//   - closes + removes bindings for agents that have been archived or deleted.
//
// No-ops when AllowedGroups is empty. Terminates when ctx is cancelled.
func (b *Bot) RunTopicProvisioner(ctx context.Context, pool *pgxpool.Pool) {
	if len(b.config.AllowedGroups) == 0 {
		log.Println("topic provisioner: no ALLOWED_GROUPS configured — skipping")
		return
	}
	if pool == nil {
		log.Println("topic provisioner: no DB pool — skipping")
		return
	}
	log.Println("topic provisioner: started")
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Coordinator first: it is a role='user' agent, so
			// provisionMissingTopics would otherwise win the race and name the
			// topic after the lowercase handle. ensureCoordinatorTopic binds
			// the display name "Coordinator" once; afterwards
			// provisionMissingTopics sees a binding and skips.
			if err := b.ensureCoordinatorTopic(ctx, pool); err != nil {
				log.Printf("topic provisioner (coordinator): %v", err)
			}
			if err := b.provisionMissingTopics(ctx, pool); err != nil {
				log.Printf("topic provisioner: %v", err)
			}
			if err := b.ensurePipelineTopic(ctx, pool); err != nil {
				log.Printf("topic provisioner (pipeline): %v", err)
			}
			if err := b.ensureOperatorQueueTopic(ctx, pool); err != nil {
				log.Printf("topic provisioner (operator queue): %v", err)
			}
			if err := b.closeOrphanedTopics(ctx, pool); err != nil {
				log.Printf("topic provisioner (close): %v", err)
			}
		}
	}
}

// ensurePipelineTopic provisions the Pipeline notification topic: the
// synthetic 'pipeline' agent (migration 036) has its outbox rows delivered
// by the relay binding leg to this topic, so the agent needs the same
// owner-binding treatment as user agents — but it must NOT ride
// provisionMissingTopics, which selects role='user' and would fight the
// reconcile/sidecar semantics of that role (EX-06).
func (b *Bot) ensurePipelineTopic(ctx context.Context, pool *pgxpool.Pool) error {
	return b.ensureNotifierTopic(ctx, pool, pipeline.NotifyAgentID, "Pipeline", "pipeline")
}

// ensureCoordinatorTopic provisions the ADR-0027 Option A "Coordinator"
// topic for the persistent coordinator agent (migration 064). The agent is
// role='user', so provisionMissingTopics would also qualify — this dedicated
// leg runs first so the human-facing topic name stays "Coordinator" instead
// of the lowercase handle. Same owner-binding shape and EX-06 safety: the
// topic is only minted once and the row is never swept by pane liveness.
func (b *Bot) ensureCoordinatorTopic(ctx context.Context, pool *pgxpool.Pool) error {
	return b.ensureNotifierTopic(ctx, pool, "coordinator", "Coordinator", "coordinator")
}

// ensureOperatorQueueTopic provisions the ADR-0017 §2 Operator queue topic
// for the synthetic 'operator' notifier (migration 057). It is a separate
// agent rather than a second binding of the pipeline agent: the relay fans
// every outbox row to all owner bindings, and mirroring merge/verdict notes
// into the human-debt ledger would drown it.
func (b *Bot) ensureOperatorQueueTopic(ctx context.Context, pool *pgxpool.Pool) error {
	return b.ensureNotifierTopic(ctx, pool, pipeline.OperatorNotifyAgentID, "Operator queue", "operator queue")
}

// ensureNotifierTopic creates the topic + owner binding for a synthetic
// notifier agent when the agent exists (its seeding migration ran), is alive,
// and has no owner binding yet. Backs the Pipeline and Operator queue
// topics; same EX-06 rationale for staying out of provisionMissingTopics.
func (b *Bot) ensureNotifierTopic(ctx context.Context, pool *pgxpool.Pool, agentID, topicName, logName string) error {
	if len(b.config.AllowedGroups) == 0 || len(b.config.AllowedUsers) == 0 {
		return nil // need a group + an operator user id for the binding
	}
	chatID := b.config.AllowedGroups[0]
	userID := fmt.Sprintf("%d", b.config.AllowedUsers[0])

	// Only when the agent row exists (seeded by migration), is alive, and
	// has no owner binding yet.
	var exists bool
	err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM agents a
			WHERE a.id = $1
			  AND a.status NOT IN ('archived', 'dead')
			  AND NOT EXISTS (
			        SELECT 1 FROM topic_agent_bindings b
			        WHERE b.agent_id = a.id
			          AND b.binding_type = 'owner'
			      )
		)
	`, agentID).Scan(&exists)
	if err != nil {
		return fmt.Errorf("query %s agent: %w", logName, err)
	}
	if !exists {
		return nil
	}

	threadID, err := b.createForumTopic(chatID, topicName)
	if err != nil {
		return fmt.Errorf("create %s topic: %w", logName, err)
	}
	threadIDStr := fmt.Sprintf("%d", threadID)
	if _, err := pool.Exec(ctx, `
		INSERT INTO topic_agent_bindings
			(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
		VALUES ($1, $2, 'owner', $3, $4, $5)
		ON CONFLICT DO NOTHING
	`, threadID, agentID, userID, threadIDStr, chatID); err != nil {
		return fmt.Errorf("bind %s agent: %w", logName, err)
	}
	b.State().SetGroupChatID(userID, threadIDStr, chatID)
	log.Printf("topic provisioner: created %s topic %d (chat %d) for %s", topicName, threadID, chatID, agentID)
	return nil
}

// provisionMissingTopics finds user agents without an owner binding and
// creates a Telegram forum topic + binding for each.
func (b *Bot) provisionMissingTopics(ctx context.Context, pool *pgxpool.Pool) error {
	chatID := b.config.AllowedGroups[0]
	if len(b.config.AllowedUsers) == 0 {
		return nil // need at least one operator user id for the binding
	}
	userID := fmt.Sprintf("%d", b.config.AllowedUsers[0])

	// Agents that are active (not archived/dead) and have no owner binding.
	// The coordinator is excluded: ensureCoordinatorTopic above owns its
	// human-facing "Coordinator" topic. Without this, a transient failure
	// creating that topic would let this pass mint a lowercase-handle topic
	// in the same tick, and the dedicated leg would never rename it.
	rows, err := pool.Query(ctx, `
		SELECT a.id, COALESCE(NULLIF(a.handle,''), a.id)
		FROM agents a
		WHERE a.role = 'user'
		  AND a.id <> 'coordinator'
		  AND a.task_id IS NULL
		  AND a.status NOT IN ('archived', 'dead')
		  AND a.stop_requested = FALSE
		  AND NOT EXISTS (
		        SELECT 1 FROM topic_agent_bindings b
		        WHERE b.agent_id = a.id
		          AND b.binding_type = 'owner'
		      )
	`)
	if err != nil {
		return fmt.Errorf("query unbound agents: %w", err)
	}
	defer rows.Close()

	type agentRow struct{ id, name string }
	var agents []agentRow
	for rows.Next() {
		var r agentRow
		if err := rows.Scan(&r.id, &r.name); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		agents = append(agents, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, a := range agents {
		threadID, err := b.createForumTopic(chatID, a.name)
		if err != nil {
			log.Printf("topic provisioner: create topic for agent %s: %v", a.id, err)
			continue
		}
		threadIDStr := fmt.Sprintf("%d", threadID)
		if _, err := pool.Exec(ctx, `
			INSERT INTO topic_agent_bindings
				(topic_id, agent_id, binding_type, user_id, thread_id, chat_id)
			VALUES ($1, $2, 'owner', $3, $4, $5)
			ON CONFLICT DO NOTHING
		`, threadID, a.id, userID, threadIDStr, chatID); err != nil {
			log.Printf("topic provisioner: bind agent %s → topic %d: %v", a.id, threadID, err)
			continue
		}
		// Populate user_thread_chats so the monitor's GetGroupChatID lookup
		// succeeds immediately — without this the monitor skips Telegram
		// delivery until the user sends a message from Telegram first.
		b.State().SetGroupChatID(userID, threadIDStr, chatID)
		log.Printf("topic provisioner: created topic %d (chat %d) for agent %s", threadID, chatID, a.id)
	}
	return nil
}

// closeOrphanedTopics closes Telegram forum topics for agents that have been
// archived (or whose row no longer exists) and removes the binding so the
// relay stops delivering to them.
//
// Only user agents are orphanable. The synthetic 'pipeline' notifier also
// holds an owner binding, but its row is seeded 'stopped' by migration 036
// and no tmux pane ever refreshes its last_seen — so an ops pass keyed on
// pane liveness can flip it 'dead', and if this loop treated that as
// orphaned it would close the Pipeline topic and silently drop every
// pipeline notification (2026-10-06 incident). Task panes
// (implementor/reviewer/fixer) hold no owner bindings at all. role='user'
// mirrors provisionMissingTopics.
//
// The persistent coordinator is exempt even though it is role='user': a
// spawn readiness failure can mark it 'dead', and closing its topic would
// permanently remove the intake surface (ensureCoordinatorTopic refuses to
// recreate a topic for a dead row, and pane reconcile does not resurrect
// dead rows). The coordinator is the one agent whose topic must outlive its
// transient pane state.
func (b *Bot) closeOrphanedTopics(ctx context.Context, pool *pgxpool.Pool) error {
	// Bindings whose agent is archived, dead, or deleted (LEFT JOIN → NULL),
	// except the coordinator (existing row) — see above.
	rows, err := pool.Query(ctx, `
		SELECT b.chat_id, b.thread_id::bigint, b.agent_id
		FROM topic_agent_bindings b
		LEFT JOIN agents a ON a.id = b.agent_id
		WHERE b.binding_type = 'owner'
		  AND b.chat_id IS NOT NULL
		  AND b.thread_id IS NOT NULL
		  AND (
		        a.id IS NULL
		     OR (a.id <> 'coordinator'
		         AND a.role = 'user'
		         AND a.status IN ('archived', 'dead'))
		      )
	`)
	if err != nil {
		return fmt.Errorf("query orphaned bindings: %w", err)
	}
	defer rows.Close()

	type orphan struct {
		chatID   int64
		threadID int64
		agentID  string
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.chatID, &o.threadID, &o.agentID); err != nil {
			return fmt.Errorf("scan: %w", err)
		}
		orphans = append(orphans, o)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, o := range orphans {
		if err := b.closeForumTopic(o.chatID, int(o.threadID)); err != nil {
			// Topic may already be closed or deleted — log and clean up binding anyway.
			log.Printf("topic provisioner: close topic %d for agent %s: %v (removing binding)", o.threadID, o.agentID, err)
		}
		if _, err := pool.Exec(ctx, `
			DELETE FROM topic_agent_bindings
			WHERE agent_id = $1 AND binding_type = 'owner'
		`, o.agentID); err != nil {
			log.Printf("topic provisioner: remove binding for agent %s: %v", o.agentID, err)
			continue
		}
		log.Printf("topic provisioner: closed topic %d and removed binding for agent %s", o.threadID, o.agentID)
	}
	return nil
}
