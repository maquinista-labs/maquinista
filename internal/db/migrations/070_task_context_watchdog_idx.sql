-- 070_task_context_watchdog_idx.sql
--
-- ADR-0029 OS-1: /fleet's failed_24h count scans the watchdog retirement
-- ledger (task_context rows whose content starts with 'watchdog:') for the
-- last 24 hours. The existing task_context indexes are (task_id, created_at)
-- and a full-text GIN index, neither of which bounds that fleet-wide time
-- scan. This partial index contains only watchdog observations, so the
-- per-poll query reads the recent retirement slice instead of the whole
-- ledger. The predicate matches the fleet query exactly; if the note prefix
-- changes, update both.

CREATE INDEX IF NOT EXISTS task_context_watchdog_created_idx
    ON task_context (created_at DESC)
    WHERE kind = 'observation' AND content LIKE 'watchdog:%';

COMMENT ON INDEX task_context_watchdog_created_idx IS
'ADR-0029: recent watchdog retirement observations for the fleet-pulse failed_24h count.';
