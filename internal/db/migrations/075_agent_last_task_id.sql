-- 075_agent_last_task_id.sql — ADR-0032 capture association.
--
-- db.MarkDone/RecordFailure and the pane completion script release a
-- task-scoped agent to idle by clearing agents.task_id before the monitor's
-- capture sweep can read it. Snapshot the association in the same UPDATE so
-- the post-mortem transcript row still carries the leg's task_id (and
-- ordinary executor rows are captured at all, not only the pipeline-role
-- allow-list). The trigger keeps every release path — Go and psql script —
-- in lockstep without either having to remember the extra assignment.
--
-- The column has no FK for the same reason transcripts.task_id has none: the
-- attribution must outlive the ephemeral agent/task rows it came from.

ALTER TABLE agents
    ADD COLUMN IF NOT EXISTS last_task_id TEXT;

CREATE OR REPLACE FUNCTION agents_snapshot_last_task_id()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.task_id IS NULL AND OLD.task_id IS NOT NULL THEN
        NEW.last_task_id := OLD.task_id;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS agents_snapshot_last_task_id ON agents;

CREATE TRIGGER agents_snapshot_last_task_id
BEFORE UPDATE OF task_id ON agents
FOR EACH ROW EXECUTE FUNCTION agents_snapshot_last_task_id();

COMMENT ON COLUMN agents.last_task_id IS
'ADR-0032: task_id snapshotted by agents_snapshot_last_task_id when a release clears task_id; the transcript capture sweep reads it after the clear.';
