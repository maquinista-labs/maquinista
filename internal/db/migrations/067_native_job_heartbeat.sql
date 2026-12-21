-- 067_native_job_heartbeat.sql
--
-- MAQ-432: the orchestrator daemon owns the recurring jobs that used to run
-- as external crons on playa (human-decision polling, stalled-task watchdogs).
-- One heartbeat row per in-daemon job makes "the daemon owns cadence" a
-- queryable fact and lets the old external crons degrade to a graceful
-- fallback: they run only when the corresponding native job is disabled or
-- its heartbeat is stale.
--
-- last_attempt_at is refreshed on every attempt; the liveness anchor is
-- COALESCE(last_ok_at, born_at) — a job that ticks but keeps failing is up and
-- blind, not healthy (same contract as bridge_heartbeat, MAQ-93).

CREATE TABLE IF NOT EXISTS native_job_heartbeat (
    job_name          TEXT        PRIMARY KEY,
    interval_seconds  BIGINT      NOT NULL DEFAULT 60,
    last_attempt_at   TIMESTAMPTZ,
    born_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_ok_at        TIMESTAMPTZ,
    last_error        TEXT,
    last_error_at     TIMESTAMPTZ,
    runs_total        BIGINT      NOT NULL DEFAULT 0,
    last_duration_ms  BIGINT,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE native_job_heartbeat IS
  'In-daemon recurring job heartbeat (MAQ-432): one row per native job. External crons are the fallback and only act when the native job is disabled (MAQUINISTA_NATIVE_CRONS=off) or COALESCE(last_ok_at, born_at) is stale past max(3x interval, 10m).';
