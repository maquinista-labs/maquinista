-- 070_agents_list_keyset.sql
--
-- ADR-0029 / MAQ-457: the agents list is server-paged by the keyset
-- (last_seen, id) and reads the last outbox row only for the page's
-- agents. Support that access pattern directly instead of scanning the
-- fleet and the whole outbox.

CREATE INDEX IF NOT EXISTS idx_agents_last_seen_id
    ON agents (last_seen DESC NULLS LAST, id DESC);

CREATE INDEX IF NOT EXISTS idx_agent_outbox_agent_created
    ON agent_outbox (agent_id, created_at DESC);
