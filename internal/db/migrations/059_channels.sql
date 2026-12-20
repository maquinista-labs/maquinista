-- Migration 059: channels substrate (ADR-0012 F-1 / S-1b).
--
-- Adds the first-class channel object without wiring it into routing or
-- delivery. Telegram topics remain the live channels; the dashboard keeps
-- reading agent_inbox / agent_outbox directly. The S-3a UI is the first
-- consumer that may set the nullable channel stamps added below.
--
-- Shape follows F-1: humans and agents are members of the same channel
-- universe, and a channel message is still an agent_inbox / agent_outbox row
-- with a channel destination. No rows are backfilled here — the existing
-- Telegram bindings are not rewritten into channels.

-- --------------------------------------------------------------------
-- Channels: the durable object the dashboard chat surface will list.
--
-- member identity is TEXT on purpose: channel_members must hold agents today
-- and humans before the F-5 users table exists. member_kind keeps the two
-- namespaces distinct without a foreign key that would prejudice F-5.
-- --------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS channels (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    slug        TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    kind        TEXT        NOT NULL DEFAULT 'channel'
                    CHECK (kind IN ('channel', 'dm')),
    description TEXT,
    created_by  TEXT,
    archived_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE channels IS
  'First-class channel object (ADR-0012 F-1). Telegram topics stay live until the S-3a web UI consumes these rows.';

-- --------------------------------------------------------------------
-- Channel membership: one row per (channel, human/agent) pair.
--
-- role is the channel-level membership role, not a permission grant: F-6
-- owns the permissions tables. The primary key is the membership identity,
-- so re-joining is an upsert, not a duplicate row.
-- --------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS channel_members (
    channel_id  UUID        NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    member_kind TEXT        NOT NULL CHECK (member_kind IN ('user', 'agent')),
    member_id   TEXT        NOT NULL,
    role        TEXT        NOT NULL DEFAULT 'member'
                    CHECK (role IN ('owner', 'member')),
    joined_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_read_at TIMESTAMPTZ,
    PRIMARY KEY (channel_id, member_kind, member_id)
);

CREATE INDEX IF NOT EXISTS idx_channel_members_member
    ON channel_members (member_kind, member_id);

COMMENT ON TABLE channel_members IS
  'Channel membership universe (ADR-0012 F-1/F-5): humans and agents as members. member_id is namespaced by member_kind until users lands.';

-- --------------------------------------------------------------------
-- Message rows gain a nullable channel stamp. Existing rows and every
-- current writer keep channel_id = NULL; relay, dispatcher and dashboard
-- reads are unchanged. S-3a can write/read this without a second message
-- table — the timeline stays one inbox/outbox query.
-- --------------------------------------------------------------------
ALTER TABLE agent_inbox
    ADD COLUMN IF NOT EXISTS channel_id UUID REFERENCES channels(id) ON DELETE SET NULL;

ALTER TABLE agent_outbox
    ADD COLUMN IF NOT EXISTS channel_id UUID REFERENCES channels(id) ON DELETE SET NULL;

-- Only channel-scoped rows are indexed; Telegram/dashboard/A2A traffic keeps
-- its existing indexes untouched.
CREATE INDEX IF NOT EXISTS idx_agent_inbox_channel
    ON agent_inbox (channel_id, enqueued_at)
    WHERE channel_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_agent_outbox_channel
    ON agent_outbox (channel_id, created_at)
    WHERE channel_id IS NOT NULL;
