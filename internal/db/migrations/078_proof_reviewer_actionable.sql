-- 078_proof_reviewer_actionable.sql
--
-- MAQ-494 review round 1 fix: make the reviewer-side proof gate actionable.
-- Migration 077 told the reviewer to reject a round whose builder/fixer
-- PROOF line is missing or improvised, but the review prompt carried no
-- worker completion summary and the reviewer soul forbade judging from the
-- builder summary. The review prompt now ships the newest builder/fixer
-- result in a clearly labelled PROOF-contract-only section; this migration
-- narrows the soul boundary so the reviewer may validate that contract field
-- while still verifying implementation claims from the diff and spec
-- artifacts. The gate is conditional: review entries with no builder/fixer
-- result (silent-success retire, manual MarkReview, PR-comment round, purged
-- agent) and non-builder roles (healer) carry no PROOF line and must not be
-- rejected for one.

UPDATE soul_templates SET
    core_truths = core_truths || E'\n' || $truth$When the review prompt supplies a builder/fixer completion summary, it includes that round's `PROOF:` line. Treat that section as PROOF-contract input only: validate the named PROOF line against the protocol, never as authority for code correctness.$truth$,
    boundaries = boundaries || E'\n' || $boundary$Do not base the verdict on the builder summary alone — the diff and the spec artifacts are the only authority for implementation claims. When a builder/fixer completion summary is supplied, the supplied PROOF line IS a contract field you must judge: reject the round (request_changes) when it is missing, names an unknown protocol, lacks required fields, or uses forbidden improvised evidence. Review entries with no builder/fixer summary carry no such contract field; do not request_changes for its absence.$boundary$
WHERE id = 'pipeline-reviewer';
