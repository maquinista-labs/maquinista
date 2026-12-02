-- 043_sandbox_egress.sql
--
-- Sandbox P4-6 (plans/draft/sandbox-deployment.md §7): the per-agent egress
-- allowlist and the audit trail of the host-side egress proxy.
--
-- sandbox_egress_rules: what a guest may reach. One row per (agent, host,
-- scheme). credential_ref names a credential the HOST resolves (env
-- MAQUINISTA_EGRESS_CRED_<REF>); the secret itself never enters the DB and
-- never enters the guest — the whole point of the proxy (plan §10: "same
-- snapshot, same secrets" — credentials live in the host proxy, never the
-- guest).
--
-- sandbox_egress_audit: one row per allowed host and per block, written by
-- the proxy. Deliberately NO foreign key on agent_id and no cascade: this is
-- a security log — deleting an agent row must not erase the record of what
-- it tried to reach (same reasoning as cost_ledger's snapshot-at-turn-time).

CREATE TABLE IF NOT EXISTS sandbox_egress_rules (
    agent_id       TEXT        NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
    host           TEXT        NOT NULL,             -- hostname only, no scheme/port
    scheme         TEXT        NOT NULL DEFAULT 'https', -- upstream scheme the HOST uses
    credential_ref TEXT,       -- NULL = anonymous host (CONNECT tunneling allowed)
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (agent_id, host, scheme)
);

CREATE TABLE IF NOT EXISTS sandbox_egress_audit (
    id       BIGSERIAL   PRIMARY KEY,
    agent_id TEXT        NOT NULL,
    ts       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    host     TEXT        NOT NULL,
    method   TEXT        NOT NULL,
    path     TEXT        NOT NULL,
    allowed  BOOLEAN     NOT NULL,
    reason   TEXT        NOT NULL,   -- ok|not_allowlisted|connect_refused|redirect_blocked|db_error|no_credential
    status   INTEGER,                -- HTTP status returned to the guest (200 for tunnels)
    bytes    BIGINT                  -- response bytes delivered to the guest
);

CREATE INDEX IF NOT EXISTS sandbox_egress_audit_agent_ts_idx
    ON sandbox_egress_audit (agent_id, ts DESC);

COMMENT ON TABLE sandbox_egress_rules IS
'Sandbox P4-6: per-agent egress allowlist (host-side proxy reads it per request). credential_ref names a host-side credential (MAQUINISTA_EGRESS_CRED_<REF>); secrets never enter the DB or the guest.';
COMMENT ON TABLE sandbox_egress_audit IS
'Sandbox P4-6: egress audit trail — one row per allowed request/tunnel and per block, written by internal/egress.Proxy. No FK on agent_id: the security log outlives agent rows.';
