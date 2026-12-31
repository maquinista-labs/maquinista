-- 081_proof_literal_completion.sql
--
-- MAQ-534: the merge-boundary proof gate now scans the recent result window
-- for a literal `PROOF:` line, because a fixer round can close with
-- self-referential prose ("the completion now carries a valid named PROOF
-- line") and the literal line lives in an earlier result. The prompt contract
-- stays strict: the builder/fixer must EMBED the literal line in the
-- completion summary; describing the protocol or claiming the line exists is
-- never proof.
--
-- Idempotent: the marker in the WHERE clause keeps a re-applied migration from
-- stacking the block twice.

DO $$
DECLARE
    block text := E'\n- Literal PROOF line (MAQ-534): embed the literal `PROOF: <protocol> ...` line in the completion summary itself. Prose that merely says a PROOF line exists, or describes the protocol, is not proof; the merge-boundary gate reads literal lines only.';
BEGIN
    UPDATE soul_templates
       SET core_truths = core_truths || block
     WHERE id IN ('pipeline-worker', 'pipeline-fixer')
       AND core_truths NOT LIKE '%Literal PROOF line (MAQ-534)%';

    UPDATE agent_souls
       SET core_truths = core_truths || block
     WHERE template_id IN ('pipeline-worker', 'pipeline-fixer')
       AND core_truths NOT LIKE '%Literal PROOF line (MAQ-534)%';
END $$;
