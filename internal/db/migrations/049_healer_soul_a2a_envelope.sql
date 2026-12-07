-- 049_healer_soul_a2a_envelope.sql
--
-- MAQ-271 heal follow-up: migration 048 seeded the pipeline-healer soul
-- template without the A2A envelope section that 046 (ADR-0018 R-01b)
-- made a catalog-wide invariant — every soul template carries the
-- envelope, and internal/soul's TestMigration046_A2AEnvelopeSeeded fails
-- on any template with an empty section. From the heal-queue merge
-- (e75e425) onward every `go test ./...` gate was red on exactly that
-- assertion, which blocked the completion verb for every healer round
-- working from a current checkout (the MAQ-271 wedge heal included).
--
-- Same canonical section and re-issue semantics as 046: guarded by the
-- empty marker, idempotent, leaves custom sections untouched, and
-- backfills agent_souls clones (healer souls are cloned fresh per heal
-- task, so clones minted between 048 and this migration also get the
-- section — a re-spawn is enough to put the rules in force).

UPDATE soul_templates
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.'
WHERE id = 'pipeline-healer' AND a2a_envelope = '';

UPDATE agent_souls
SET a2a_envelope =
    '- Reply to another agent with exactly one envelope — `[@agent_id: message]` — except the final turn of a chain, which carries none.' || E'\n' ||
    '- A self-mention is dropped by the relay; never envelope yourself.' || E'\n' ||
    '- A reply without an envelope kills the chain: the peer receives nothing to answer.',
    updated_at = NOW()
WHERE a2a_envelope = '';
