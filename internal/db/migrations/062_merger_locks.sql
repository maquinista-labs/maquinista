-- 062_merger_locks.sql — MAQ-438: one live merger leg per task.
--
-- The merge-conflict episode (MAQ-15) identifies work by task/entry/attempt,
-- but the engine only knew about merger agents through the `agents` table.
-- A row marked dead (for example by the resolve verb's stale-agent cleanup)
-- did not stop the actual tmux/VM session: it kept rebasing, pushing and
-- re-attempting merges behind the new leg's back (20/12/2026, PR #216).
--
-- The lock makes ownership explicit and observable. A merger leg acquires
-- the task's row before it spawns; transcript growth refreshes heartbeat_at
-- through the monitor. A new leg may take over only when the row is absent
-- or its heartbeat is older than MAQUINISTA_MERGER_LOCK_STALE (default 15m).
-- The resolve verb additionally sweeps lingering merger sessions before it
-- retires the task's agent rows, so an intentionally replaced leg is killed
-- rather than left running as a zombie.

CREATE TABLE IF NOT EXISTS merger_locks (
  task_id      TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
  agent_id     TEXT NOT NULL,
  heartbeat_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  acquired_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_merger_locks_heartbeat
  ON merger_locks (heartbeat_at);

COMMENT ON TABLE merger_locks IS
  'Per-task merger-leg lock (MAQ-438): acquired before spawn, heartbeat refreshed by transcript growth. A stale heartbeat lets a new merger take over; the resolve verb sweeps lingering merger sessions before spawning a replacement.';
