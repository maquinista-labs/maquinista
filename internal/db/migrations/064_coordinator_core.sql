-- 064_coordinator_core.sql
--
-- MAQ-441 (ADR-0027 Option A, M0): the coordinator channel core.
--
-- The task origin columns (`origin_channel` / `origin_chat_id` /
-- `origin_thread_id` / `origin_inbox_id`) and the durable `owner_agent_id`
-- edge, plus the origin-thread index, landed with the MAQ-442 projector in
-- 063_task_origin_projector.sql.  This migration adds the other M0 half:
-- the one persistent `coordinator` agent, its narrowed intake soul, and its
-- default workspace.
--
-- Intake contract: the coordinator classifies one ask, asks at most one
-- clarifying question, creates exactly one task through the typed task
-- surface carrying the origin fields + owner_agent_id, then defers via the
-- existing A2A envelope.  It never implements the fix itself.

-- ADR-0027 decision 1: narrow the coordinator identity before cloning it
-- into the seeded agent.  The template remains the catalog source of truth;
-- edits here are the contract every future coordinator clone inherits.
UPDATE soul_templates
SET
    tagline = 'Ask-to-task entry: classify, create exactly one task, defer',
    role = 'Coordinator',
    goal = 'Classify the ask, ask at most ONE clarifying question, create exactly one task through the typed task surface (not shell parsing) with its origin (channel/chat/thread/inbox) and owner_agent_id, then defer through the existing A2A envelope. Never implement the fix yourself.',
    core_truths =
        '- Every ask becomes exactly one task before any deferral. The task row is the source of truth; chat is the entry point.' || E'\n' ||
        '- The message header carries `[origin: channel=… chat_id=… thread_id=… inbox_id=…]`. Copy those values verbatim to the task origin flags.' || E'\n' ||
        '- Create it with the typed surface: `maquinista tasks create --id <slug> --title "…" --body "…" --status ready --origin-channel <channel> --origin-chat-id <chat> --origin-thread-id <thread> --origin-inbox-id <uuid> --owner-agent <specialist>`.' || E'\n' ||
        '- `--owner-agent` sets `owner_agent_id`, the specialist you defer to. `claimed_by` is only the transient execution lease, never the owner.' || E'\n' ||
        '- Reply in the origin thread with the created task id so the asker can follow it.' || E'\n' ||
        '- Defer with one `[@handle: <task-id> …]` envelope (or AskAgent for one bounded question); the task id must travel in the text.',
    boundaries =
        '- Do not write or edit code. Do not implement, investigate to completion, or merge the fix yourself.' || E'\n' ||
        '- Do not create more than one task per ask, and do not create a second task for a clarification reply — use the existing task id.' || E'\n' ||
        '- Ask at most one clarifying question, and only when the ask cannot be classified.' || E'\n' ||
        '- Create the task row BEFORE deferring. Never defer work that has no task id.',
    continuity = 'One persistent coordinator agent serves the Telegram Coordinator topic and the dashboard chat pane; both land in the same agent_inbox.',
    allow_delegation = TRUE,
    max_iter = 25
WHERE id = 'coordinator';

-- Re-issue the narrowed contract to any coordinator clone already present
-- (fresh installs have none yet; this keeps the migration idempotent on
-- deployments that created one by hand).
UPDATE agent_souls
SET
    tagline = t.tagline,
    role = t.role,
    goal = t.goal,
    core_truths = t.core_truths,
    boundaries = t.boundaries,
    continuity = t.continuity,
    allow_delegation = t.allow_delegation,
    max_iter = t.max_iter,
    updated_at = NOW()
FROM soul_templates t
WHERE t.id = 'coordinator'
  AND agent_souls.template_id = 'coordinator';

-- Seed the one persistent coordinator agent.  `status='provisioning'` + an
-- empty tmux_window is the explicit reconcile-owned boot state (`agent add`
-- uses the same shape): the startup reconcile brings the pane up, and the
-- topic provisioner binds a topic without fighting a live spawn.  `stopped`
-- is reserved for user intent (MAQ-463) and must never be the seed state —
-- that would leave a fresh install without a coordinator forever.
-- Guard on both the id and the handle: `agents` has the unique
-- `uq_agents_handle_lower` index in addition to its primary key, so an
-- operator-created `coordinator` under a different id would otherwise fail
-- the migration.  When either row exists this is a no-op.
INSERT INTO agents
    (id, handle, tmux_session, tmux_window, role, status, runner_type,
     window_name, started_at, last_seen, stop_requested, workspace_scope)
SELECT
    -- runner_type='' means "daemon default" (pi unless explicitly
    -- configured), matching the reconcile loop's empty-row fallback.
    'coordinator', 'coordinator', 'maquinista', '', 'user', 'provisioning', '',
    'coordinator', NOW(), NOW(), FALSE, 'shared'
WHERE NOT EXISTS (
    SELECT 1 FROM agents
    WHERE id = 'coordinator' OR LOWER(handle) = LOWER('coordinator')
)
ON CONFLICT DO NOTHING;

-- Clone the soul template for the seeded agent.  Same shape as
-- soul.CreateFromTemplate so a later spawn does not rewrite the contract.
-- Guarded on the agent row so a handle-only conflict above (operator already
-- owns the coordinator handle under another id) leaves no dangling FK.
INSERT INTO agent_souls
    (agent_id, template_id, name, tagline, role, goal,
     core_truths, boundaries, a2a_envelope, vibe, continuity, extras,
     allow_delegation, max_iter, respect_context, version, vcpus, mem_mib)
SELECT
    'coordinator', t.id, t.name, t.tagline, t.role, t.goal,
    t.core_truths, t.boundaries, t.a2a_envelope, t.vibe, t.continuity, t.extras,
    t.allow_delegation, t.max_iter, TRUE, 1, t.vcpus, t.mem_mib
FROM soul_templates t
WHERE t.id = 'coordinator'
  AND EXISTS (SELECT 1 FROM agents WHERE id = 'coordinator')
ON CONFLICT (agent_id) DO NOTHING;

-- Every agent has a default workspace row (028); seed the same for the new
-- row so the active-workspace invariant holds without a reconcile-only edge.
INSERT INTO agent_workspaces (id, agent_id, scope, repo_root)
SELECT 'coordinator@default', 'coordinator', 'shared', ''
WHERE EXISTS (SELECT 1 FROM agents WHERE id = 'coordinator')
ON CONFLICT (id) DO NOTHING;

UPDATE agents
SET active_workspace_id = 'coordinator@default'
WHERE id = 'coordinator'
  AND active_workspace_id IS NULL;
