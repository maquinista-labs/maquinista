-- 045_task_run_logs.sql
--
-- ADR-0016 R-08: the run-log becomes Postgres state, not a PR (decision 7).
-- The run-log is pipeline process evidence — authored and reviewed, but
-- state nonetheless; ADR-0005's law says the DB is the system of record.
-- One row per task, captured by the pipeline at the guarded done
-- transition (exactly-once: UNIQUE(task_id) + ON CONFLICT DO NOTHING — the
-- first capture wins, retries and duplicate transitions are no-ops, the
-- same law as the EX-06 notifications whose emission sits inside the
-- guarded transition).
--
--   task_id    — one run-log per task (done is terminal; one guarded
--                transition per task).
--   repo_slug  — owner/repo derived from the task worktree's origin remote;
--                '' = deployment repo default (ADR-0016 R-02 registry will
--                supply the canonical slug once it lands).
--   pr_url     — the deliverable PR. Foreign task: the target repo's PR —
--                the maquinista side stays links-only (ZERO maquinista PRs).
--   branch     — the merged branch (merge_queue entry; '' when unknown).
--   verdict    — review timeline summary ("2 rounds: request_changes →
--                approve").
--   body       — the generated markdown document. Source of truth for
--                `maquinista runlog export` (native tasks: the file riding
--                the code PR is generated from this column, so row and file
--                cannot drift). Existing docs/run-logs/ files are a frozen
--                archive; no backfill.
--
-- Read paths: `maquinista runlog list|show|export`; dispatch feeds the row
-- to the reviewer context (same channel as task_context); the dashboard
-- task-detail render is the MAQ-58 hook point.

CREATE TABLE IF NOT EXISTS task_run_logs (
    id         BIGSERIAL   PRIMARY KEY,
    task_id    TEXT        NOT NULL UNIQUE REFERENCES tasks(id) ON DELETE CASCADE,
    repo_slug  TEXT        NOT NULL DEFAULT '',
    pr_url     TEXT        NOT NULL DEFAULT '',
    branch     TEXT        NOT NULL DEFAULT '',
    verdict    TEXT        NOT NULL DEFAULT '',
    body       TEXT        NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS task_run_logs_created_at_idx
    ON task_run_logs (created_at DESC);
