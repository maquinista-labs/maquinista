-- 044_gateway_clients.sql
--
-- ADR-0015 v1: the external-client HTTP gateway. Three tables:
--
--   gateway_clients  — per-client `mqn_` tokens (stored as SHA-256 hex,
--                      never the value) with scopes:
--                        inbox:write   → POST /inbox
--                        events:read   → GET /conversations/{id}[/events]
--                        ask:run       → POST /a2a/ask
--                        webhooks:manage → POST/GET/DELETE /webhooks
--                      Managed via `maquinista gateway-token add|list|revoke`
--                      (the plaintext token is shown once at add time).
--
--   gateway_audit    — one row per gateway request (decision 8: transport +
--                      authn/authz + audit only). The subject records the
--                      REQUEST — client, endpoint, agent/conversation ids,
--                      status — never payload values (ADR-0011 secrets
--                      doctrine: resolve/policy/audit the request, never
--                      the value).
--
--   gateway_webhooks — callback REGISTRATION only. v1 is poll-first
--                      (ADR-0015 §webhooks, decided 01/12): the signed
--                      maquinista→client push fires at P4, together with
--                      the web channels. Nothing writes to this table
--                      except the gateway's /webhooks endpoints; nothing
--                      reads it yet — it exists so registration done today
--                      survives until the P4 receiver lands.

CREATE TABLE IF NOT EXISTS gateway_clients (
    id           UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT        NOT NULL UNIQUE,
    token_hash   TEXT        NOT NULL UNIQUE,
    scopes       TEXT[]      NOT NULL DEFAULT '{}'::text[],
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at   TIMESTAMPTZ,
    last_used_at TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS gateway_audit (
    id        BIGSERIAL   PRIMARY KEY,
    client_id UUID        REFERENCES gateway_clients(id) ON DELETE SET NULL,
    action    TEXT        NOT NULL,
    subject   JSONB       NOT NULL,
    ok        BOOLEAN     NOT NULL,
    error     TEXT,
    ip        INET,
    ua        TEXT,
    at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS gateway_audit_client_at_idx
    ON gateway_audit (client_id, at DESC);
CREATE INDEX IF NOT EXISTS gateway_audit_action_at_idx
    ON gateway_audit (action, at DESC);

CREATE TABLE IF NOT EXISTS gateway_webhooks (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    client_id  UUID        NOT NULL REFERENCES gateway_clients(id) ON DELETE CASCADE,
    url        TEXT        NOT NULL,
    events     TEXT[]      NOT NULL DEFAULT '{turn_end}'::text[],
    enabled    BOOLEAN     NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (client_id, url)
);
