-- 049_healer_a2a_envelope.sql
--
-- MAQ-287 heal: migration 048 (PR #89, heal queue) seeded the
-- pipeline-healer template without an a2a_envelope — the only catalog row
-- migration 046 (ADR-0018 D1) leaves empty. D1 is soul-level protocol:
-- the envelope rules must be born with the agent ("protocol has to be
-- born with the agent"); a healer spawned from the 048 seed rendered
-- without the section (soul.Render omits empty envelopes), exactly the
-- contract gap 046 exists to close. Found because TestMigration046_
-- A2AEnvelopeSeeded (AC1: every template carries the section) went red
-- on main after #89 — the same deploy whose broken spawn cohort produced
-- the doctor storm; no healer could run the suite to catch it.
--
-- Same canonical section and guarded-reissue semantics as 046: both
-- UPDATEs fire only on the empty marker, making the migration idempotent.
-- The agent_souls backfill repairs healer clones already instantiated
-- (the running heal fleet); rows carrying a custom section are untouched.
-- Note: the section lands in the DB row — a RUNNING healer picks it up on
-- its next spawn (rendered prompt is baked at launch), same as 046.

UPDATE soul_templates
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.'
WHERE id = 'pipeline-healer'
  AND a2a_envelope = '';

UPDATE agent_souls
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.',
    updated_at = NOW()
WHERE a2a_envelope = '';
