-- Migration 055: spawn-failure backoff for tasks (MAQ-339).
--
-- A spawn that cannot get off the ground (agents id space exhausted, worktree
-- gone, mint/insert error) used to revert the task straight to 'ready'. That
-- revert fires task_events, so the scheduler was woken by its own write and
-- re-claimed the same task at database round-trip speed — the MAQ-339 log
-- storm (~33.5k attempts in 7 minutes, one line per millisecond). The claim
-- pass now skips tasks inside a backoff window, and repeated failures park the
-- task needs-human instead of churning.
--
-- spawn_failures resets to 0 on every successful dispatch, so the counter
-- means "consecutive failures", not "lifetime failures".
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS spawn_failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS spawn_backoff_until TIMESTAMPTZ;

COMMENT ON COLUMN tasks.spawn_failures IS
  'consecutive failed spawn attempts since the last successful dispatch (MAQ-339)';
COMMENT ON COLUMN tasks.spawn_backoff_until IS
  'earliest time the scheduler may claim this task again; NULL = no backoff (MAQ-339)';

CREATE INDEX IF NOT EXISTS idx_tasks_spawn_backoff
    ON tasks (status, spawn_backoff_until);
