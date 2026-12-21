-- 063_task_origin_projector.sql — ADR-0027 Option A (MAQ-442).
--
-- A task can be born in a chat thread (the Coordinator topic) but the
-- pipeline's existing notifications only reach the fleet-wide Pipeline
-- topic. These columns give the task a durable origin link and owner edge;
-- `task_progress_events` is the projector's idempotency ledger so a daemon
-- restart or overlapping projector instances replay the same state
-- transition at most once. The projection itself is a courtesy copy —
-- `tasks` remains authoritative, and delivery retries stay on the stock
-- channel_deliveries/dispatcher path.

ALTER TABLE tasks
    ADD COLUMN IF NOT EXISTS origin_channel   TEXT,
    ADD COLUMN IF NOT EXISTS origin_chat_id   BIGINT,
    ADD COLUMN IF NOT EXISTS origin_thread_id TEXT,
    ADD COLUMN IF NOT EXISTS origin_inbox_id  UUID REFERENCES agent_inbox(id) ON DELETE SET NULL,
    ADD COLUMN IF NOT EXISTS owner_agent_id   TEXT REFERENCES agents(id) ON DELETE SET NULL;

-- Thread history + the projector's read path.
CREATE INDEX IF NOT EXISTS idx_tasks_origin_thread
    ON tasks (origin_thread_id, created_at)
    WHERE origin_thread_id IS NOT NULL;

COMMENT ON COLUMN tasks.origin_channel IS
  'Chat channel the task was requested in (ADR-0027). NULL for ticket/CLI tasks.';
COMMENT ON COLUMN tasks.origin_chat_id IS
  'Chat id of the task origin thread (ADR-0027); NULL when there is no chat origin.';
COMMENT ON COLUMN tasks.origin_thread_id IS
  'Thread/topic id of the task origin (ADR-0027); the projector delivers here.';
COMMENT ON COLUMN tasks.origin_inbox_id IS
  'The agent_inbox row that asked for the task (ADR-0027), when applicable.';
COMMENT ON COLUMN tasks.owner_agent_id IS
  'Durable responsible agent (ADR-0027), explicit and never inferred from claimed_by.';

-- One row per lifecycle event the projector has already discharged. The
-- primary key is the replay guard: event_key is deterministic from the task
-- id, event kind and status_since (the trigger-maintained transition clock).
CREATE TABLE IF NOT EXISTS task_progress_events (
    task_id      TEXT        NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    event_key    TEXT        NOT NULL,
    status       TEXT        NOT NULL,
    status_since TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (task_id, event_key)
);

-- The projector's "anything new for this task?" probe: the latest
-- transition clock is compared against the ledger without re-deriving the
-- event key in SQL.
CREATE INDEX IF NOT EXISTS idx_task_progress_events_status
    ON task_progress_events (task_id, status, status_since);

COMMENT ON TABLE task_progress_events IS
  'Idempotency ledger for ADR-0027 origin-thread progress projection (MAQ-442): one row per task lifecycle event already written as an origin channel_delivery.';

-- Synthetic carrier agent for projections whose task has neither a durable
-- owner nor an origin inbox agent. role/status keep every daemon scanner
-- away (same convention as the pipeline/operator notifiers, migration 036);
-- the outbox row is inserted already routed, so this agent never fans out.
INSERT INTO agents (id, tmux_session, tmux_window, handle, role, status)
VALUES ('origin-projector', 'origin-projector', 'origin-projector', 'Origin', 'notifier', 'stopped')
ON CONFLICT (id) DO NOTHING;
