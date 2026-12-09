-- 051_task_status_since.sql
--
-- MAQ-321: the doctor's state-vs-artifact checks need a "time in state"
-- signal, and none existed. The silent-skip classes the doctor must now
-- card are exactly states whose premise is AGE — a task sitting
-- ready_to_merge with pr_url NULL for > X min can never be enqueued by the
-- merge pass (it requires pr_url NOT NULL, internal/pipeline/merge.go) and
-- nobody says anything; a review/pending_approval task without a PR and
-- without a live agent produces nothing forever. Both thresholds measure
-- "how long has the task sat in this inviable state", so the timestamp
-- must move whenever the status moves, regardless of which code path (or
-- human) performs the flip — a Go-side setter would miss a leg.
--
--   status_since — wall clock of the last status CHANGE (no-op writes that
--                  SET status to its current value do not bump it: the row
--                  is not "newly" anywhere). Backfilled to the migration
--                  instant: existing rows start their clock now, which is
--                  the conservative direction — an already-stuck task must
--                  wait one more grace window before carding, never card
--                  retroactively.
--
-- Second column: operator_cards.task_id. The new card kinds are ABOUT a
-- task, not an agent; agent_id is NOT NULL and its snapshot columns
-- (tmux_window, runner_type, ...) are agent-shaped. A nullable task_id
-- keeps the two card families honest without touching the existing one.
--
-- No backfill of real history (the instant a task entered its current
-- status was never recorded anywhere — that absence is the bug this
-- migration closes).

ALTER TABLE tasks
    ADD COLUMN IF NOT EXISTS status_since TIMESTAMPTZ NOT NULL DEFAULT NOW();

CREATE OR REPLACE FUNCTION tasks_bump_status_since() RETURNS trigger AS $$
BEGIN
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        NEW.status_since := NOW();
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- DROP IF EXISTS keeps the migration idempotent (re-runs after partial
-- application don't duplicate the trigger).
DROP TRIGGER IF EXISTS tasks_status_since ON tasks;
CREATE TRIGGER tasks_status_since
    BEFORE UPDATE OF status ON tasks
    FOR EACH ROW EXECUTE FUNCTION tasks_bump_status_since();

COMMENT ON COLUMN tasks.status_since IS
  'Wall clock of the last status change (trigger tasks_status_since). Time-in-state signal for the doctor''s state-vs-artifact checks (MAQ-321): ready_to_merge without pr_url and review/pending_approval stalls are carded only past their grace measured from here. Rows pre-dating migration 051 start their clock at the migration instant.';

ALTER TABLE operator_cards
    ADD COLUMN IF NOT EXISTS task_id TEXT;

COMMENT ON COLUMN operator_cards.task_id IS
  'Task the card is about (task-state card kinds, MAQ-321: doctor_ready_no_pr, doctor_stalled_no_artifact). NULL for agent cards — agent_id stays the subject there. No FK: the card outlives the row it was filed against, same law as agent_id.';
