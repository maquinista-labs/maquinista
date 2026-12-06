-- 047_bridge_heartbeat.sql
--
-- MAQ-93 (root cause D — "bridge stall" false positive): the intake bridge
-- used to be invisible. Its only trace was stdout logs, so every validator
-- had to infer bridge health from the board — and a ticket sitting in Todo
-- without a task read as a stall. MAQ-60 (ADR-0017 operator card, no
-- `pipeline` label) proved the inference wrong: intake claims
-- `Todo + pipeline` ONLY, so an operator card queued in Todo is the designed
-- resting state, not an outage. A real stall (bridge goroutine dead, Linear
-- outage, claim tx failing in a loop) was indistinguishable from that.
--
-- The heartbeat makes bridge health a FACT, not an inference. One singleton
-- row, upserted on every poll:
--
--   last_poll_at      — this tick was ATTEMPTED (any outcome, incl. errors)
--   born_at           — the row's birth (first poll attempt): stamped once
--                       and never refreshed — the staleness anchor for a
--                       bridge that has never succeeded
--   last_ok_at        — the last tick that fetched the intake queue cleanly
--                       (the liveness signal; a bridge that polls but keeps
--                       failing is up and blind — still a stall)
--   issues_seen       — claimable intake issues on the last good poll
--   claims_total      — cumulative claims since the row was born
--   last_error(_at)   — the failing tick's diagnosis, kept across ticks
--   stall_notified_at — the stall alarm's exactly-once ledger (the guarded
--                       UPDATE that claims one 🆘 per stall episode)
--
-- THE PREMISE-GATE CONTRACT (what a validator checks instead of guessing):
-- a bridge stall is `NOW() - COALESCE(last_ok_at, born_at)` past the stall
-- bound (max 3× poll interval, floor 10m) — NEVER a Todo issue's age.
-- The fallback is born_at, deliberately NOT last_poll_at: last_poll_at is
-- refreshed on every attempt, so anchoring on it would keep a live bridge
-- that fails every fetch (bad token from boot, wrong team id, egress
-- blocked) perpetually fresh — up and blind, never alarming, contradicting
-- the liveness-signal line above. born_at is immutable, so the never-
-- succeeded bridge goes stale per the bound measured from birth; a bridge
-- with at least one success anchors on last_ok_at, which failing ticks
-- leave alone. Operator cards (ADR-0017) are invisible to intake by
-- construction and may sit in Todo indefinitely.
--
-- Row absent = the bridge is disabled (no provider credentials configured):
-- a healthy state, not a stale one.

CREATE TABLE IF NOT EXISTS bridge_heartbeat (
    id                BIGINT     PRIMARY KEY CHECK (id = 1),
    provider          TEXT       NOT NULL DEFAULT '',
    poll_interval     BIGINT     NOT NULL DEFAULT 60,  -- seconds
    last_poll_at      TIMESTAMPTZ,
    born_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),  -- row birth (first attempt), never refreshed
    last_ok_at        TIMESTAMPTZ,
    issues_seen       INTEGER    NOT NULL DEFAULT 0,
    claims_total      BIGINT     NOT NULL DEFAULT 0,
    last_error        TEXT,
    last_error_at     TIMESTAMPTZ,
    stall_notified_at TIMESTAMPTZ,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE bridge_heartbeat IS
  'Ticket-bridge intake heartbeat (MAQ-93): one singleton row upserted per poll; a bridge stall is COALESCE(last_ok_at, born_at) past the stall bound (max 3x poll interval, floor 10m) — a bridge that has never succeeded goes stale from its immutable born_at, not from the per-tick-refreshed last_poll_at. An operator card (ADR-0017) sitting in Todo is the designed resting state — never a stall signal.';
