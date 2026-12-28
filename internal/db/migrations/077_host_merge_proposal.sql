-- 077_host_merge_proposal.sql
--
-- MAQ-491: the host owns the merge-proposal PR comment. A merger/resolve
-- session's final reply IS the proposal text; the orchestrator posts it on
-- the task's PR through its own GhRunner. Guests run in a VM without a
-- GitHub credential, so the old instruction to post the proposal themselves
-- silently failed at the last step. The merged (conflict) and resolve
-- verdict passes and the vsock completion path now call
-- pipeline.PostMergeProposalComment; the soul must stop asking the guest to
-- do host work (and stop a stale session from posting a duplicate).
--
-- Append-only and idempotent: re-applying a migration by hand must not
-- concatenate the same rules twice.

UPDATE soul_templates SET
    goal = goal || ' Your final reply is the merge proposal: what you resolved, the proofs you ran, and the branch you pushed.',
    core_truths = core_truths || E'\n' ||
     '- The HOST posts your final reply as the merge-proposal comment on the PR — you have no GitHub credential and must not post it yourself.',
    boundaries = boundaries || E'\n' ||
     '- Never post PR comments and never call gh: the host owns the merge-proposal comment. Write the proposal as your final reply instead.'
WHERE id = 'pipeline-merger'
  AND position('HOST posts' in goal) = 0;
