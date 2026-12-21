-- 065_task_origin_inbox_unique.sql
--
-- MAQ-441 (ADR-0027 Option A, M0): make "exactly one task per ask" a schema
-- guarantee, not a prompt-only rule. A sidecar drive can succeed while the
-- subsequent inbox ack fails; the row is then redelivered after its lease
-- expires, and without this index the coordinator could create a second task
-- for the same agent_inbox row.
--
-- Partial: ticket-bridge and CLI tasks have no origin inbox and stay
-- unrestricted.

CREATE UNIQUE INDEX IF NOT EXISTS uq_tasks_origin_inbox
    ON tasks (origin_inbox_id)
    WHERE origin_inbox_id IS NOT NULL;

COMMENT ON INDEX uq_tasks_origin_inbox IS
  'One task per asking agent_inbox row (ADR-0027 intake contract); CreateTask treats a conflict as an idempotent lookup of the existing task.';
