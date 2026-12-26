-- 076_chain_hold_alarms.sql
--
-- ADR-0033 D2.5/D2.6: an unreadable relation graph and a blocker cycle are
-- operator-actionable chain holds, not ordinary starvation. Each gets one
-- Pipeline-topic note per episode. The *_since columns are the episode
-- anchors (set while the condition is present, cleared when it recovers);
-- the *_alarm_at columns are the exactly-once claim ledgers. A new episode
-- re-arms when its anchor advances past the last alarm.

ALTER TABLE bridge_heartbeat
    ADD COLUMN IF NOT EXISTS promote_relations_unavailable_since TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS promote_blocked_cycle_since         TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS promote_relations_alarm_at          TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS promote_cycle_alarm_at              TIMESTAMPTZ;

COMMENT ON COLUMN bridge_heartbeat.promote_relations_unavailable_since IS
  'Start of the current relations_unavailable episode (NULL when the last pass read the relation graph successfully).';
COMMENT ON COLUMN bridge_heartbeat.promote_blocked_cycle_since IS
  'Start of the current blocked_cycle episode (NULL when the last pass saw no cycle).';
COMMENT ON COLUMN bridge_heartbeat.promote_relations_alarm_at IS
  'Last Pipeline-topic note for a relations_unavailable episode; alarm_at < since re-arms.';
COMMENT ON COLUMN bridge_heartbeat.promote_cycle_alarm_at IS
  'Last Pipeline-topic note for a blocked_cycle episode; alarm_at < since re-arms.';
