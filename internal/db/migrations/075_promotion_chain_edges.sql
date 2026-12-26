-- 075_promotion_chain_edges.sql
--
-- ADR-0033 (G2): promotion eligibility gains the native `blocked by` guard.
-- These are the counters the bridge heartbeat records every pass so a chain
-- hold is visible instead of looking like ordinary starvation. A nonzero
-- relations_unavailable means the pass failed closed and promoted nothing.

ALTER TABLE bridge_heartbeat
    ADD COLUMN IF NOT EXISTS promote_blocked               INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_relations_unavailable INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_blocker_canceled      INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_blocked_cycle         INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS promote_blocked_unknown       INTEGER NOT NULL DEFAULT 0;

COMMENT ON COLUMN bridge_heartbeat.promote_hold_reason IS
  'Why promoteBacklog admitted nothing: no_candidates | leg_path_hold | repeat_window | no_capacity | blocked | relations_unavailable | blocker_canceled | blocked_cycle | blocked_unknown (empty = no hold, or promotions disabled/dry-run).';
