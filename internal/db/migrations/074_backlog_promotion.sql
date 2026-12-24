-- 074_backlog_promotion.sql
--
-- ADR-0023 M0: Backlog promotion moves into the bridge tick (promoteBacklog,
-- right after claimReady) behind MAQUINISTA_PROMOTE (default off). Two durable
-- facts move out of the Hermes cron/JSON state file into Postgres here:
--
--   promotions                  — the audit log + 24h no-repeat window. One row
--                                 per card the engine promotes, with the
--                                 priority/reason that admitted it. Actor is
--                                 'engine'; a dry run writes nothing.
--   bridge_heartbeat.promote_*  — the admission counters and the starvation
--                                 episode ledger. candidates/promoted/
--                                 free_slots/hold_reason are overwritten every
--                                 pass; no_candidates_since is the episode
--                                 anchor and alarm_at the exactly-once note.
--
-- `promote_intake_empty_since` is the idle-fill anchor: how long the claimable
-- intake has been empty (the p3 anti-starvation gate activates after
-- MAQUINISTA_PROMOTE_IDLE_FILL). It is separate from last_ok_at because a
-- healthy bridge can poll an empty intake indefinitely.

CREATE TABLE IF NOT EXISTS promotions (
    id          BIGSERIAL   PRIMARY KEY,
    issue_id    TEXT        NOT NULL,
    issue_key   TEXT        NOT NULL DEFAULT '',
    task_id     TEXT,       -- null at promotion time: the claim creates the task next tick
    from_state  TEXT        NOT NULL,
    to_state    TEXT        NOT NULL,
    priority    INTEGER     NOT NULL,
    reason      TEXT        NOT NULL,
    actor       TEXT        NOT NULL DEFAULT 'engine',
    promoted_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_promotions_issue_recent
    ON promotions (issue_id, promoted_at DESC);

COMMENT ON TABLE promotions IS
  'ADR-0023 backlog promotion audit + repeat window: one row per Backlog->Todo move by the engine (never a JSON file). The 24h no-repeat check reads the newest row per issue.';

ALTER TABLE bridge_heartbeat
    ADD COLUMN IF NOT EXISTS promote_candidates        INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_promoted          INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_free_slots        INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_hold_reason       TEXT    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS promote_intake_empty_since TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS promote_no_candidates_since TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS promote_alarm_at          TIMESTAMPTZ;

COMMENT ON COLUMN bridge_heartbeat.promote_hold_reason IS
  'Why promoteBacklog admitted nothing: no_candidates | leg_path_hold | repeat_window | no_capacity (empty = no hold, or promotions disabled/dry-run).';
