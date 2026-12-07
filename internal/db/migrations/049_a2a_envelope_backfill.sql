-- 049_a2a_envelope_backfill.sql
--
-- Re-issue of migration 046's guarded backfill, born of a red gate: 048
-- seeded the pipeline-healer template (MAQ-221 heal queue) AFTER 046 had
-- already run, so the healer row — and every soul cloned from it — carried
-- an empty a2a_envelope: the ADR-0018 D1 premise (protocol born with the
-- agent) silently broken for the healer class. The AC1 guard
-- (TestMigration046_A2AEnvelopeSeeded) caught it at HEAD; this migration
-- repairs the catalog and the live fleet.
--
-- Same canonical section and same guards as 046: rows already carrying a
-- custom section are left untouched; re-applying the file is a no-op —
-- both UPDATEs are guarded by the empty marker, making the migration
-- idempotent.

UPDATE soul_templates
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.'
WHERE a2a_envelope = '';

UPDATE agent_souls
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.',
    updated_at = NOW()
WHERE a2a_envelope = '';
