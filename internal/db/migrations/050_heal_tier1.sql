-- 050_heal_tier1.sql
--
-- MAQ-273 doctor tier-1: deterministic heal registry + doctor seam + attempt
-- counter. (The task card said "migration 049"; 049 was taken by MAQ-287's
-- healer-envelope backfill, so this lands as 050.)
--
-- Tier-1 contract: before the doctor files a heal card for a KNOWN finding,
-- it consults the registry (internal/heal) and applies the deterministic fix
-- in place. Only unknown or persistently recurring findings escalate to the
-- heal queue (tier-2, MAQ-221). Two schema pieces:
--
--   operator_cards.metadata — the escalation card embeds the auto-heal
--   history (kind, fix id, attempt count, per-attempt outcomes) so the
--   spawned healer starts from history instead of blind retry 0. The card
--   row is the system of record; the board copy carries the same history in
--   its body.
--
--   heal_attempts — the per-finding-kind attempt counter: one row per
--   (kind, dedup_key), `attempts` incremented by the doctor seam on every
--   applied auto-heal, `history` the JSON ledger of those attempts. The
--   episode ends (row deleted) when the finding stops being detected — a
--   later recurrence of the same finding starts a fresh episode instead of
--   inheriting a stale count. No FK anywhere: findings reference agents by
--   id shape only, and the counter must outlive transient rows the same way
--   operator_cards do.

ALTER TABLE operator_cards
    ADD COLUMN IF NOT EXISTS metadata JSONB NOT NULL DEFAULT '{}'::jsonb;

COMMENT ON COLUMN operator_cards.metadata IS
  'Producer-specific metadata (ADR-0017). The doctor (MAQ-273) stores the tier-1 auto-heal history here when a finding escalates past the deterministic budget: {"auto_heal": {kind, fix, attempts, history[]}}.';

CREATE TABLE IF NOT EXISTS heal_attempts (
    id         BIGSERIAL   PRIMARY KEY,
    kind       TEXT        NOT NULL,
       -- finding kind (internal/heal Finding.Kind), NOT the operator_cards kind
    dedup_key  TEXT        NOT NULL,
       -- finding instance identity (same key as the card dedup: COALESCE(handle, agent_id))
    attempts   INT         NOT NULL DEFAULT 0,
    history    JSONB       NOT NULL DEFAULT '[]'::jsonb,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (kind, dedup_key)
);

COMMENT ON TABLE heal_attempts IS
  'Doctor tier-1 attempt counter (MAQ-273): per (finding kind, dedup key) count + JSON history of deterministic auto-heal attempts. Incremented by the doctor seam on every registry fix applied; deleted when the finding stops being detected (episode over). Reaching the budget (MAQUINISTA_DOCTOR_MAX_AUTO_HEALS, default 3) escalates to one heal card carrying the history in operator_cards.metadata.';
