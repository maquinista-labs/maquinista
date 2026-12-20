-- 061_membership_foundation.sql
--
-- MAQ-383 (ADR-0012 F-5 / slice S-4a): the membership foundation.
--
-- This closes the long-standing `arch/routing.md` defer — "agents has no
-- user_id column; owner bindings are the user→agent link". It lands the
-- substrate only: additive schema, no behavior change — in particular it
-- does NOT change cost-ledger attribution (see below).
--
--   * `users` is the identity row for a human (Telegram, dashboard operator).
--   * `agents.owner_user_id` is the canonical agent→owner edge. Owner topic
--     bindings remain the Telegram (user, thread)→agent mapping; they no
--     longer have to be re-derived to answer "who owns this agent?".
--   * Existing agents are backfilled to the owner user (and to the user named
--     by their most recent owner binding when one exists).
--
-- The cost-ledger triggers from migration 042 are deliberately left untouched:
-- their turn-time attribution (inbox origin user, else owner binding) must not
-- change in this substrate PR. `agents.owner_user_id` is for session caps and
-- future per-agent permissions, not a rewrite of historical cost attribution.
--
-- Humans and agents share one membership universe: the S-1b substrate
-- (059_channels.sql) supplies `channel_members`, and this migration adds the
-- identity table both sides reference.

CREATE TABLE IF NOT EXISTS users (
    -- Raw Telegram user id for human members, "owner" for the house owner,
    -- and "dashboard:<username>" for dashboard operator identities. Keeping
    -- the Telegram value unprefixed preserves every existing caller's userID
    -- (routing/session-cap/cost-ledger) during the backfill.
    id               TEXT        PRIMARY KEY,
    handle           TEXT        NOT NULL UNIQUE,
    display_name     TEXT,
    kind             TEXT        NOT NULL DEFAULT 'human',
    telegram_user_id BIGINT      UNIQUE,
    operator_id      UUID        UNIQUE REFERENCES operator_credentials(id) ON DELETE SET NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

ALTER TABLE users DROP CONSTRAINT IF EXISTS users_kind_chk;
ALTER TABLE users ADD CONSTRAINT users_kind_chk
    CHECK (kind IN ('human', 'agent'));

-- The pre-membership single-operator identity. The column default below and
-- the backfill both point at it, so agents with no owner binding stay owned
-- (rather than dangling NULL) through the transition.
INSERT INTO users (id, handle, display_name, kind)
VALUES ('owner', 'owner', 'Owner', 'human')
ON CONFLICT (id) DO NOTHING;

-- Dashboard operators already have an identity row in operator_credentials;
-- link it to the membership universe. The router/UI can continue to use the
-- password fallback when the identity mode is off.
INSERT INTO users (id, handle, display_name, kind, operator_id)
SELECT 'dashboard:' || c.username,
       'dashboard:' || c.username,
       c.username,
       'human',
       c.id
FROM operator_credentials c
ON CONFLICT (id) DO UPDATE SET operator_id = EXCLUDED.operator_id;

-- Materialize a user for every Telegram identity that already owns a topic.
INSERT INTO users (id, handle, display_name, kind, telegram_user_id)
SELECT DISTINCT
       b.user_id,
       'user-' || b.user_id,
       'Telegram ' || b.user_id,
       'human',
       CASE WHEN b.user_id ~ '^[0-9]+$' THEN b.user_id::BIGINT ELSE NULL END
FROM topic_agent_bindings b
WHERE b.binding_type = 'owner'
  AND b.user_id IS NOT NULL
  AND b.user_id <> ''
ON CONFLICT (id) DO NOTHING;

-- Every existing agent maps to an owner user. NOT NULL + DEFAULT 'owner'
-- makes the column self-backfilling for all rows written before the
-- membership path flips on.
ALTER TABLE agents
    ADD COLUMN IF NOT EXISTS owner_user_id TEXT NOT NULL DEFAULT 'owner'
    REFERENCES users(id);

CREATE INDEX IF NOT EXISTS idx_agents_owner_user_id ON agents (owner_user_id);

-- Preserve the real owner where a topic binding already recorded one.
UPDATE agents a
SET owner_user_id = b.user_id
FROM (
    SELECT DISTINCT ON (agent_id) agent_id, user_id
    FROM topic_agent_bindings
    WHERE binding_type = 'owner'
      AND user_id IS NOT NULL
      AND user_id <> ''
    ORDER BY agent_id, created_at DESC
) b
WHERE a.id = b.agent_id;

COMMENT ON COLUMN agents.owner_user_id IS
  'MAQ-383 membership: canonical agent→owner edge (users.id). Ownership is sticky across owner-binding deletion/demotion (session caps, future permissions); topic bindings remain the current Telegram (user,thread)→agent map. Cost-ledger attribution is unchanged and still snapshots inbox origin / owner binding at turn time.';

-- New owner bindings keep the canonical edge fresh for every existing write
-- path (tier-3 spawn, picker, topic provisioner, legacy state.go). The
-- trigger only promotes owner bindings; observer bindings never confer
-- ownership. When an agent has multiple owner bindings, the most recent
-- owner-binding write wins (matching the migration backfill's created_at
-- ordering).
--
-- Lifecycle contract: ownership is deliberately sticky. Deleting an owner
-- binding, or changing it to observer, does NOT clear agents.owner_user_id.
-- The canonical edge is the agent's historical owner; the binding table
-- remains the live Telegram routing map. Reassigning ownership requires an
-- explicit future membership operation, not an unbind side effect.
CREATE OR REPLACE FUNCTION membership_sync_agent_owner()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO users (id, handle, display_name, kind, telegram_user_id)
    VALUES (
        NEW.user_id,
        'user-' || NEW.user_id,
        'Telegram ' || NEW.user_id,
        'human',
        CASE WHEN NEW.user_id ~ '^[0-9]+$' THEN NEW.user_id::BIGINT ELSE NULL END
    )
    ON CONFLICT (id) DO NOTHING;

    UPDATE agents
    SET owner_user_id = NEW.user_id
    WHERE id = NEW.agent_id;

    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS membership_agent_owner ON topic_agent_bindings;
CREATE TRIGGER membership_agent_owner
    AFTER INSERT OR UPDATE OF user_id, agent_id, binding_type
    ON topic_agent_bindings
    FOR EACH ROW
    WHEN (NEW.binding_type = 'owner' AND NEW.user_id IS NOT NULL AND NEW.user_id <> '')
    EXECUTE FUNCTION membership_sync_agent_owner();

-- Intentionally no cost_ledger_on_turn()/cost_ledger_on_agent() override here.
-- Migration 042 owns ledger attribution; MAQ-383 must not reassign historical
-- cost from the new canonical owner edge.
