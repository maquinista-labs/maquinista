-- 046_a2a_envelope_soul.sql
--
-- ADR-0018 D1 / R-01b: the A2A envelope discipline is soul-level, never
-- transport-level. The P0 premise walk (06/12/2026) died at T2 because
-- the envelope rules lived nowhere: the relay delivers only the inner
-- mention text (internal/relay/mentions.go), so nothing in the receiving
-- agent's identity knew the contract. Protocol has to be born with the
-- agent — a fixed envelope section in every soul (template seed +
-- per-agent instantiation), and the relay stays a dumb pipe that never
-- injects protocol instructions into routed content.
--
-- The section text carries the three rules from ADR-0014 as restated by
-- D1: exactly one envelope per reply except the final turn, self-mention
-- dropped, chain dies on a missing envelope.
--
--   soul_templates.a2a_envelope — catalog-wide section seed ('' = absent
--                                 from the rendered prompt)
--   agent_souls.a2a_envelope    — per-agent copy, cloned verbatim by
--                                 CreateFromTemplate and the subagent
--                                 soul clone
--
-- Re-issue semantics: this migration backfills existing agent_souls rows
-- (the live P0 walk fleet included) so a re-spawn is enough to put the
-- rules in force. Rows already carrying a custom section are left
-- untouched; re-applying the file is a no-op — both UPDATEs are guarded
-- by the empty marker, making the migration idempotent.

ALTER TABLE soul_templates ADD COLUMN IF NOT EXISTS a2a_envelope TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_souls   ADD COLUMN IF NOT EXISTS a2a_envelope TEXT NOT NULL DEFAULT '';

-- Canonical section — keep in sync with internal/soul/envelope_seed_test.go.
UPDATE soul_templates
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.'
WHERE a2a_envelope = '';

-- Same canonical section for souls already instantiated (live agents).
UPDATE agent_souls
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.',
    updated_at = NOW()
WHERE a2a_envelope = '';
