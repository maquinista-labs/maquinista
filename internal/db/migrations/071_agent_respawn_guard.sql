-- Migration 071: reconcile respawn guard + per-agent failure breaker (MAQ-463).
--
-- A `stopped` agent row is user intent: reconcile must never revive it just
-- because no VM/pane exists. Rows that SHOULD be booted by reconcile use the
-- explicit `provisioning` state (dashboard spawn, `agent add`, daemon restart
-- park); stopped rows are revived only through an explicit resume/adopt path.
--
-- Before this migration any non-live, non-hibernated row was respawned on
-- every ~5s reconcile tick. If the spawn failed (the 21/12 coordinator VM:
-- fork/exec /bin/sh inside the guest), the same row was retried forever with
-- no breaker. respawn_failures is a consecutive-failure counter; at the
-- breaker limit reconcile flips the row dead and emits exactly one alert.
ALTER TABLE agents ADD COLUMN IF NOT EXISTS respawn_failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS respawn_failed_at TIMESTAMPTZ;

COMMENT ON COLUMN agents.respawn_failures IS
  'consecutive failed reconcile respawns since the last successful boot (MAQ-463); resets to 0 on success';
COMMENT ON COLUMN agents.respawn_failed_at IS
  'time of the newest failed reconcile respawn attempt (MAQ-463)';

CREATE INDEX IF NOT EXISTS idx_agents_respawn_failures
    ON agents (status, respawn_failures)
    WHERE respawn_failures > 0;

-- Existing rows parked as `stopped` stay parked: that is user intent and
-- reviving them is an explicit resume (`maquinista agent spawn <id>`), not a
-- migration side effect.
--
-- The seeded coordinator is the one exception. Migration 064 used to seed it
-- `stopped` as a startup park, so an upgraded deployment can carry a
-- coordinator that no reconcile tick will ever boot. This is not user intent
-- unless an operator explicitly stopped it (`agent kill` / archive sets
-- stop_requested=TRUE); claim that row back into the explicit provisioning
-- boot state. Fresh installs already seed `provisioning`, so this is a no-op
-- for them.
UPDATE agents
SET status = 'provisioning', last_seen = NOW()
WHERE id = 'coordinator'
  AND role = 'user'
  AND task_id IS NULL
  AND status = 'stopped'
  AND stop_requested = FALSE;
