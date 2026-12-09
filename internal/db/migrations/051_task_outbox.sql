-- 051_task_outbox.sql — MAQ-320 ghost-card fix: the work-plane outbox.
--
-- Rationale: a task could land in 'ready_to_merge' with pr_url NULL because
-- the state transition and the side effect (branch push + `gh pr create`)
-- ran in separate legs — when the merger leg never executed (spawn failure,
-- daemon restart) the row stayed 'ready_to_merge' with no PR forever and
-- approvals were consumed against a ghost card. The outbox pattern makes
-- transition + intent ATOMIC: the same transaction that lands the status
-- inserts exactly one pending intent; a durable drainer executes the
-- obligation at-least-once, idempotently (adopt-existing-PR by head branch).
--
-- House pattern (see arch/outbox.md): table + trigger NOTIFY + drainer with
-- poll fallback + FOR UPDATE SKIP LOCKED claim + attempts column.

CREATE TABLE task_outbox (
  id          BIGSERIAL PRIMARY KEY,
  task_id     TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  kind        TEXT NOT NULL,
  status      TEXT NOT NULL DEFAULT 'pending',
  attempts    INT  NOT NULL DEFAULT 0,
  payload     JSONB,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  claimed_at  TIMESTAMPTZ,
  done_at     TIMESTAMPTZ
);

-- Exactly one LIVE (pending/running) intent per (task, kind): duplicate
-- enqueues are no-ops via ON CONFLICT (OUT-02). Done intents do not block
-- a future obligation of the same kind.
CREATE UNIQUE INDEX uq_task_outbox_live
  ON task_outbox (task_id, kind)
  WHERE status IN ('pending', 'running');

-- Oldest-first claim ordering support.
CREATE INDEX idx_task_outbox_pending
  ON task_outbox (created_at)
  WHERE status = 'pending';

-- Drainer wake-up (OUT-08): every INSERT notifies task_outbox_new.
CREATE OR REPLACE FUNCTION notify_task_outbox_new()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_notify('task_outbox_new', NEW.task_id);
  RETURN NEW;
END;
$$;

CREATE TRIGGER on_task_outbox_new
AFTER INSERT ON task_outbox
FOR EACH ROW
EXECUTE FUNCTION notify_task_outbox_new();