-- 071_operator_quick_actions.sql — MAQ-445.
--
-- Operator quick actions ride ONE server-side verb registry. This migration
-- supplies the two durable pieces that registry needs:
--
--   task_operator_actions — the decision log. Every executed verb records
--     actor / task / verb / result (same human-decision shape as the
--     task_context observations), plus the idempotency key derived from the
--     task's current transition. A double-tap of the same button (or a
--     Telegram redelivery) collides on the unique key and collapses to the
--     first execution; a later state change stamps a fresh key, so the same
--     verb on a NEW episode still runs.
--
--   tasks.operator_snoozed_until — the fixed-24h snooze. It is a deferral,
--     never a state transition: the task keeps its status, the card simply
--     records that the operator asked for quiet until the timestamp.

CREATE TABLE IF NOT EXISTS task_operator_actions (
    id              BIGSERIAL   PRIMARY KEY,
    task_id         TEXT        NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    verb            TEXT        NOT NULL,
    actor           TEXT        NOT NULL,
    source          TEXT        NOT NULL DEFAULT '',
    result          TEXT        NOT NULL,
    detail          TEXT,
    idempotency_key TEXT        NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (task_id, verb, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_task_operator_actions_task
    ON task_operator_actions (task_id, created_at DESC);

COMMENT ON TABLE task_operator_actions IS
  'MAQ-445 one-tap operator decision log + idempotency guard. One row per executed verb; the unique (task_id, verb, idempotency_key) is the burst guard.';
COMMENT ON COLUMN task_operator_actions.idempotency_key IS
  'Derived from the task status + status_since when the button was rendered: identical bursts on one parked episode collapse, a new transition gets a fresh key.';

ALTER TABLE tasks
    ADD COLUMN IF NOT EXISTS operator_snoozed_until TIMESTAMPTZ;

COMMENT ON COLUMN tasks.operator_snoozed_until IS
  'MAQ-445 fixed-24h operator snooze. Deferral only — task status is untouched; NULL means not snoozed.';
