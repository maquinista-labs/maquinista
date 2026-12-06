-- 046_operator_cards.sql
--
-- ADR-0018 D5 / R-01a: the daemon-side doctor for unregistered agents.
-- A live agents row whose session_id stayed empty means the runner hook
-- (hook/hook.go) never fired — AGENT_ID/DATABASE_URL never reached the
-- pane's env — and the failure is mute: the monitor cannot find a
-- transcript, so zero outbox rows and zero errors anywhere (P0 A2A
-- incident 06/12/2026: hours of silent stall, found only by manual SQL).
--
-- The doctor (internal/doctor) sweeps at boot + on an interval and files
-- one operator card per affected agent here. ADR-0017's operator card is
-- a Linear issue carrying the `operator` label; this table is the local
-- system of record that makes the dedup deterministic (§0: Postgres is
-- the system of record) and gives the future dashboard Operator view its
-- mirror.
--
--   kind        — producer discriminator ('doctor_unregistered_session';
--                 the ADR-0017 watcher files other kinds later).
--   dedup_key   — COALESCE(handle, agent_id): one OPEN card per agent
--                 while its session stays empty (task spec: "dedup por
--                 handle enquanto vazio"). The partial unique index below
--                 IS the dedup — ON CONFLICT DO NOTHING makes the INSERT
--                 the claim, same law as ticket_issue_map.
--   agent_*     — snapshot of what the operator needs to act: handle,
--                 pane/window (tmux_session + tmux_window id +
--                 window_name), role, runner, cwd.
--   detail      — human card body (markdown) as filed to the board.
--   issue_*     — the board-side copy once filed (best-effort, retried
--                 on later sweeps while NULL).
--   status      — open | resolved. The doctor auto-resolves when the
--                 condition heals (session_id fills) or the row leaves
--                 the live set; resolved_by records who.
--
-- No FK on agents: the card outlives the row it was filed against (a
-- killed agent is exactly when the card must stay readable).

CREATE TABLE IF NOT EXISTS operator_cards (
    id           BIGSERIAL   PRIMARY KEY,
    kind         TEXT        NOT NULL,
    dedup_key    TEXT        NOT NULL,
    agent_id     TEXT        NOT NULL,
    agent_handle TEXT        NOT NULL DEFAULT '',
    tmux_session TEXT        NOT NULL DEFAULT '',
    tmux_window  TEXT        NOT NULL DEFAULT '',
    window_name  TEXT        NOT NULL DEFAULT '',
    role         TEXT        NOT NULL DEFAULT '',
    runner_type  TEXT        NOT NULL DEFAULT '',
    cwd          TEXT        NOT NULL DEFAULT '',
    detail       TEXT        NOT NULL DEFAULT '',
    issue_id     TEXT,
    issue_key    TEXT,
    issue_url    TEXT,
    status       TEXT        NOT NULL DEFAULT 'open',
       -- open | resolved
    resolved_by  TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at  TIMESTAMPTZ
);

-- The dedup: one OPEN card per (kind, agent) — the second INSERT of the
-- same pair loses the race and must never duplicate the card.
CREATE UNIQUE INDEX IF NOT EXISTS operator_cards_open_dedup
    ON operator_cards (kind, dedup_key)
    WHERE status = 'open';

CREATE INDEX IF NOT EXISTS operator_cards_open_idx
    ON operator_cards (kind, status, created_at DESC);

COMMENT ON TABLE operator_cards IS
  'Operator cards (ADR-0017) filed by the daemon doctor (ADR-0018 D5): live agents rows with empty session_id (hook never fired) become one open card per agent until the session registers or the row goes non-live.';
