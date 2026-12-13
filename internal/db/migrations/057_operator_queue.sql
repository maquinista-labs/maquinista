-- 057_operator_queue.sql
--
-- ADR-0017 §2/§4 (OC-2): the operator-watcher leg needs a durable local
-- state machine so the Operator queue topic can announce each human debt
-- exactly once (queue-entry, 48 h re-ping, closure) instead of replaying the
-- whole board on every bridge tick. The watcher syncs the local mirror here;
-- the upcoming dashboard Operator view (OC-3) reads this table, never Linear.
--
-- One row per observed Linear issue. We only persist the cards the watcher
-- acts on: operator-labelled cards (any state) and untyped Todo cards (the
-- anomaly guard). Machine-labelled Todo cards are observed but not stored
-- unless they were previously untyped (the row then records the typing).
--
--   board_state       — provider workflow state name at the last observation
--   operator_label    — the card carries ADR-0017's human-action label
--   pipeline_label    — the card carries a machine queue label (pipeline|heal)
--   active            — not terminal (Done/Cancel): the debt is still open
--   queued_at         — anchor for the 48 h aging re-ping (state entry)
--   entry_announced_at— exactly-once ledger for the queue-entry announcement
--   last_ping_at      — aging re-ping ledger (one per aging window)
--   anomaly_since     — anchor for the untyped-Todo grace window
--   anomaly_announced_at — exactly-once ledger per anomaly episode
--   closed_at         — closure event already emitted (Done/Cancel)
--
-- The state rows outlive their Linear cards: a deleted card keeps the last
-- observation, matching operator_cards' no-FK law.

CREATE TABLE IF NOT EXISTS operator_queue_state (
    issue_id             TEXT        PRIMARY KEY,
    issue_key            TEXT        NOT NULL DEFAULT '',
    title                TEXT        NOT NULL DEFAULT '',
    url                  TEXT        NOT NULL DEFAULT '',
    board_state          TEXT        NOT NULL DEFAULT '',
    operator_label       BOOLEAN     NOT NULL DEFAULT FALSE,
    pipeline_label       BOOLEAN     NOT NULL DEFAULT FALSE,
    active               BOOLEAN     NOT NULL DEFAULT FALSE,
    queued_at            TIMESTAMPTZ,
    entry_announced_at   TIMESTAMPTZ,
    last_ping_at         TIMESTAMPTZ,
    anomaly_since        TIMESTAMPTZ,
    anomaly_announced_at TIMESTAMPTZ,
    closed_at            TIMESTAMPTZ,
    last_seen_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS operator_queue_state_active_idx
    ON operator_queue_state (active, queued_at)
    WHERE operator_label = TRUE;

COMMENT ON TABLE operator_queue_state IS
  'Operator-queue watcher state (ADR-0017 OC-2): one row per observed Linear card, driving exactly-once queue-entry / 48h re-ping / closure / untyped-Todo-anomaly announcements on the Operator queue topic. Local mirror for the OC-3 dashboard view.';

-- The dedicated notifier agent for the Operator queue topic. Same synthetic
-- shape as migration 036's 'pipeline' agent (role='notifier',
-- status='stopped') so reconcile/sidecar/monitor/close-orphans all ignore it.
INSERT INTO agents (id, tmux_session, tmux_window, handle, role, status)
VALUES ('operator', 'operator', 'operator', 'Operator', 'notifier', 'stopped')
ON CONFLICT (id) DO NOTHING;
