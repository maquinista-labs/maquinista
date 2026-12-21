-- 068_decision_reminder_unique.sql
--
-- MAQ-432: the daemon-native decision loop reminds a pending_approval task
-- once per waiting episode. The reminder marker is a task_context row
-- (kind='decisionreminder', content=status_since), and the external fallback
-- cron may tick beside the native job during a takeover. A NOT EXISTS insert
-- was only best-effort atomic; this partial unique index makes the marker's
-- INSERT ... ON CONFLICT DO NOTHING claim exactly-once even under concurrent
-- ticks, so an overlapping tick can never double-notify.
--
-- Scoped to the decisionreminder kind so it does not constrain the free-form
-- observation/result context rows written elsewhere.

CREATE UNIQUE INDEX IF NOT EXISTS uq_context_decisionreminder
    ON task_context(task_id, content)
    WHERE kind = 'decisionreminder';
