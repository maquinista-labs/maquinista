-- 074_transcripts.sql — ADR-0032 transcript persistence.
--
-- The monitor forwards only assistant text/thinking events to agent_outbox;
-- the full runner session JSONL (tool calls, tool results, user turns,
-- intermediate model turns) lives only on the bounded-lifetime VM/box disk
-- (ADR-0022). At a leg end / stop / freeze / archive transition the daemon
-- copies each host-side transcript file into this table. Capture is
-- idempotent per (agent_id, path, sha256): an unchanged file is a no-op.
--
-- agent_id and task_id are text without FKs so a transcript survives the
-- ephemeral agents row it came from (post-mortem record). Compaction,
-- retention and size caps are explicitly out of scope (later ADR); byte_size
-- is recorded to make that decision measurable.

CREATE TABLE IF NOT EXISTS transcripts (
    id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id       TEXT        NOT NULL,
    task_id        TEXT,
    runner         TEXT        NOT NULL DEFAULT '',
    round          INTEGER,
    path           TEXT        NOT NULL,
    byte_size      BIGINT      NOT NULL,
    sha256         TEXT        NOT NULL,
    content        BYTEA       NOT NULL,
    captured_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    capture_reason TEXT        NOT NULL,
    UNIQUE (agent_id, path, sha256)
);

CREATE INDEX IF NOT EXISTS transcripts_agent_idx
    ON transcripts (agent_id, captured_at DESC);
CREATE INDEX IF NOT EXISTS transcripts_task_idx
    ON transcripts (task_id) WHERE task_id IS NOT NULL;

COMMENT ON TABLE transcripts IS
'ADR-0032: full runner session JSONL persisted at leg end / stop / freeze / archive. One row per (agent_id, path, sha256); capture is idempotent. Compaction/retention deferred.';
