-- 075_legpath_hold_state.sql
--
-- G4 (MAQ-481): the engine's leg-path hold is now native. Its announcement
-- ledger lives on bridge_heartbeat beside the admission counters:
--
--   promote_hold_since        — when the CURRENT engine-native hold episode
--                               began (NULL = no hold). Cleared automatically
--                               when the parked p1/p2 task(s) leave Needs
--                               Human.
--   promote_hold_notified_at  — the exactly-once-per-window note. A hold is
--                               re-announced at most once per 24h (ADR-0023
--                               convention), never silently renewed.
--
-- No board column is read for the decision: the evidence is the motor's own
-- task_context.cause / metadata infra stop / dispatch-liveness marker.

ALTER TABLE bridge_heartbeat
    ADD COLUMN IF NOT EXISTS promote_hold_since       TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS promote_hold_notified_at TIMESTAMPTZ;

COMMENT ON COLUMN bridge_heartbeat.promote_hold_since IS
  'Start of the current engine-native leg-path hold (NULL = cleared). Set by promoteHoldPass when a recent p1/p2 Needs Human task carries a freeze/egress/prompt park cause; cleared when those tasks leave Needs Human.';
COMMENT ON COLUMN bridge_heartbeat.promote_hold_notified_at IS
  'Last leg-path hold announcement. Guarded UPDATE in promoteHoldPass claims the note at most once per 24h (ADR-0023 repeat-window convention).';
