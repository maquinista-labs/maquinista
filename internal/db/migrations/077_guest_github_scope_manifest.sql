-- 077_guest_github_scope_manifest.sql
--
-- MAQ-496: document the relay/workflow-scope limit where a guest can see it.
-- The git relay refuses any push that changes .github/** (the host token has
-- no GitHub workflow scope, so GitHub would reject it upstream anyway). A
-- guest that rediscovers this while improvising a proof workflow burns a
-- branch + commands for nothing.
--
-- The durable enforcement lives in internal/sandbox/gitrelay (github_guard.go).
-- This keeps the same rule in the write-back roles' cloned souls; the rootfs
-- also bakes /etc/maquinista/environment.md for agents whose souls predate
-- this migration.

UPDATE soul_templates
SET core_truths = COALESCE(core_truths, '') || E'\n' ||
    '- Never push .github/** changes: the git relay refuses them because workflow/CI files are host-managed and the relay token has no GitHub workflow scope. Push code only; ask the operator for a workflow change.'
WHERE id IN ('pipeline-worker', 'pipeline-fixer', 'pipeline-merger');
