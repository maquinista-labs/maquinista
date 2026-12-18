-- 059_artifacts.sql — MAQ-382 / ADR-0012 S-1a artifact falsifier.
--
-- One row per published agent artifact. The bundle is stored inline so the
-- dashboard viewer keeps working with hosting disabled (viewer-first). A
-- separate hosted_slug + url_stub is written at publish time for the optional
-- hosting seam (Cloudflare Pages/Workers); the gateway only serves /hosted/*
-- when MAQUINISTA_ARTIFACT_HOSTING is enabled.
--
-- agent_id is text without an FK: ADR-0012 wants durable artifact URLs, so a
-- published bundle must survive the ephemeral agents row (agents are minted
-- and deleted per session). The publish command verifies the agent exists at
-- publish time; the viewer is the durable record.
--
-- Contract: artifact/v1. (agent_id, slug) is the stable update key: publishing
-- the same slug again replaces the bundle and keeps the same artifact id/URL.

CREATE TABLE IF NOT EXISTS artifacts (
    id             UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id       TEXT        NOT NULL,
    slug           TEXT        NOT NULL,
    hosted_slug    TEXT        NOT NULL UNIQUE,
    title          TEXT        NOT NULL,
    bundle         TEXT        NOT NULL,
    content_type   TEXT        NOT NULL DEFAULT 'text/html; charset=utf-8',
    sha256         TEXT        NOT NULL,
    bytes          INTEGER     NOT NULL,
    url_stub       TEXT        NOT NULL,
    hosting_enabled BOOLEAN    NOT NULL DEFAULT FALSE,
    contract       TEXT        NOT NULL DEFAULT 'artifact/v1',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (agent_id, slug)
);

CREATE INDEX IF NOT EXISTS artifacts_agent_idx
    ON artifacts (agent_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS artifacts_updated_idx
    ON artifacts (updated_at DESC);

COMMENT ON TABLE artifacts IS
'MAQ-382 / ADR-0012 S-1a: agent-published self-contained HTML artifacts (artifact/v1). Inline bundle = viewer-first; hosted_slug/url_stub = optional hosting seam written at publish time.';
