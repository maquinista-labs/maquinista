-- 075_board_reconciler.sql
--
-- G8 (MAQ-483): the engine is the single source of inflight and the board
-- reconciler's evidence. This migration adds the durable observability the
-- reconciler needs:
--
--   board_reconcile_runs  — one row per pass with the DB/board inflight
--                           counts, ghost findings, and what was moved. The
--                           rolling 24h ghost count is a query over this
--                           table, so a before/after deploy comparison is
--                           possible without another counter to maintain.
--   bridge_heartbeat      — the current pass's counts plus the divergence
--                           episode anchor. A non-zero divergence that
--                           persists past the grace window is logged once it
--                           crosses that window (the anchor is reset by a
--                           clean pass).
--
-- The reconciler may MOVE a card (state only) but never rewrites a body: the
-- board's mid-flight law (§9c) is preserved.

CREATE TABLE IF NOT EXISTS board_reconcile_runs (
    id                  BIGSERIAL   PRIMARY KEY,
    ran_at              TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    board_open          INTEGER     NOT NULL DEFAULT 0,
    board_inflight      INTEGER     NOT NULL DEFAULT 0,
    db_inflight         INTEGER     NOT NULL DEFAULT 0,
    inflight_divergence INTEGER     NOT NULL DEFAULT 0,
    ghost_in_progress   INTEGER     NOT NULL DEFAULT 0,
    merged_stuck_open   INTEGER     NOT NULL DEFAULT 0,
    ghosts_moved        INTEGER     NOT NULL DEFAULT 0,
    merged_moved        INTEGER     NOT NULL DEFAULT 0,
    move_failures       INTEGER     NOT NULL DEFAULT 0,
    note                TEXT        NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_board_reconcile_runs_ran
    ON board_reconcile_runs (ran_at DESC);

COMMENT ON TABLE board_reconcile_runs IS
  'G8 board reconciler evidence: one row per pass (DB vs board inflight, ghosts/moved). The 24h ghost metric is SUM(ghost_in_progress) over this table.';

ALTER TABLE bridge_heartbeat
    ADD COLUMN IF NOT EXISTS inflight_db                INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS inflight_board             INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS inflight_divergence_since  TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS board_ghost_count          INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS board_merged_stuck_count   INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS board_ghost_24h            BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS board_merged_24h           BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS board_reconciled_at        TIMESTAMPTZ;

COMMENT ON COLUMN bridge_heartbeat.inflight_divergence_since IS
  'First observation of a non-zero DB-vs-board inflight divergence in the current episode; reset by a clean pass. The reconciler logs when this ages past its grace window.';
COMMENT ON COLUMN bridge_heartbeat.board_ghost_24h IS
  'Rolling 24h sum of ghost In Progress findings (one per reconciler pass) — the before/after regression metric.';
