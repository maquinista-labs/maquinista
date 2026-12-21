-- 066_monitor_persisted_messages.sql
--
-- MAQ-443: the monitor's outbox writer is the durability boundary for VM
-- chat history. Before this table, the VM source advanced its byte offset as
-- soon as it read a mirror; a crash between that advance and the agent_outbox
-- insert lost the conversation permanently (the mirror is consumed
-- destructively-by-offset). The offset now advances only after the outbox
-- write commits, and this ledger makes the replay idempotent: each transcript
-- message id is recorded in the same transaction as the outbox row that
-- carries it, so a restart/reconciliation replay skips what already landed.
--
-- Keyed by the monitor session key (e.g. "vm:<agent-id>") plus the source
-- message id. No FK to agents: post-mortem replay must be able to retain
-- ledger rows for an agent row that a human/retirement already removed.

CREATE TABLE IF NOT EXISTS monitor_persisted_messages (
    source_key   TEXT        NOT NULL,
    message_id   TEXT        NOT NULL,
    agent_id     TEXT        NOT NULL DEFAULT '',
    outbox_id    UUID,
    persisted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (source_key, message_id)
);

CREATE INDEX IF NOT EXISTS idx_monitor_persisted_agent
    ON monitor_persisted_messages (agent_id);

COMMENT ON TABLE monitor_persisted_messages IS
  'MAQ-443 replay ledger: transcript message ids already written to agent_outbox, inserted atomically with the outbox row. Makes the VM persist-before-advance watermark replay idempotent.';
