-- 067_operator_snooze_episodes.sql — MAQ-445.
--
-- operator_snoozed_until belongs to ONE parked episode. The quick-action
-- contract says a transition starts a fresh episode, which may be snoozed
-- again; it must not inherit the previous episode's deferral (a new human
-- decision cannot be hidden by a stale timestamp).
--
-- The status_since trigger already owns "the status moved" for every path
-- (Go, SQL, a human). Clear the snooze in that same BEFORE UPDATE branch so
-- there is no second setter to keep in sync.

CREATE OR REPLACE FUNCTION tasks_bump_status_since() RETURNS trigger AS $$
BEGIN
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        NEW.status_since := NOW();
        NEW.operator_snoozed_until := NULL;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMENT ON COLUMN tasks.operator_snoozed_until IS
  'MAQ-445 fixed-24h operator snooze. Deferral only — task status is untouched; NULL means not snoozed. Cleared on every status change (the next parked episode must not inherit it).';
