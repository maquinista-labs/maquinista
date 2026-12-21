# Orchestration

## Soul templates

Agents are spawned on demand from soul templates, not pre-created at startup.
Three built-in templates are seeded by migration 028:

| Template | Role | Responsibility |
|----------|------|----------------|
| `coordinator` | Fleet router | Routes incoming requests, decides which agent to delegate to |
| `planner` | Specification writer | Decomposes goals into tasks, manages task graph |
| `coder` | Implementer | Executes individual coding tasks |

Templates are catalog entries only. An agent row is created when a session is
actually needed — via `/t_plan`, a scheduled job firing, or an explicit spawn
from the dashboard. No persistent agents sit idle between uses.

## Tasks

Tasks (`tasks` table) are the unit of work. An orchestrator creates tasks,
assigns them to agents, and tracks their completion.

```
tasks (
    id          UUID
    project_id  TEXT
    agent_id    TEXT    -- assigned agent (nullable = unassigned)
    task_id     TEXT    -- parent task for subtask trees (nullable)
    title       TEXT
    body        TEXT    -- full spec / instructions
    status      TEXT    -- pending | claimed | running | done | failed
)
```

Subtask agents (`agents.task_id IS NOT NULL`) are spawned by the
orchestrator for a specific task and are torn down when the task
completes. They are excluded from the regular reconcile loop.

## Orchestrator engine

`orchestrator.Run` (`internal/orchestrator/`) is an optional daemon
started with `maquinista start --orchestrate`. It:

1. Polls `tasks` for `status='pending'` rows belonging to its project.
2. Claims a task (`status='claimed'`).
3. Spawns a subtask agent with `task_id` set.
4. Sends the task body as the first inbox message.
5. Monitors the agent; on completion marks task `done`.

The engine runs alongside the bot in the orchestrator process. Max
concurrent agents is configurable (`--orchestrate-max-agents`).

## Planner

`/plan [project]` in Telegram creates a dedicated Telegram forum topic
and a planner agent window. The planner receives free-form goals and
produces structured task drafts. `/plan release` hands off to the
orchestrator for execution.

The planner is an older, higher-level UX layer on top of the same
inbox/outbox + task infrastructure.

## Job registry

`jobreg` (`internal/jobreg/`) is the declarative scheduled-job system.
Operators write YAML files under `config/schedules/` and
`config/hooks/`. On startup (and periodically), `jobreg.Reconcile`
upserts these into the `scheduled_jobs` and `webhook_handlers` tables.
The scheduler daemon (`maquinista scheduler`) fires scheduled jobs on
their cron expressions by injecting messages into agent inboxes; the
webhook HTTP server (`internal/webhooks`) routes POST /hooks/* deliveries
through the matching `webhook_handlers` row into `agent_inbox`.

Declarative registrations reference agents by logical id (`agent_id:` in
YAML), but `agents` rows are runtime state — retire paths and stale-row
sweeps delete them, and the `ON DELETE CASCADE` on
`webhook_handlers.agent_id` / `scheduled_jobs.agent_id` takes the
registration down with them. Both write paths therefore self-heal
(MAQ-39): `ensureAgentRow` recreates the referenced agent row as an inert
placeholder (`status='stopped'`, `role='hook'`, `tmux_window=''`,
`stop_requested=TRUE` — skipped by pane reconcile, sidecar manager, and
monitor) inside the same transaction as the upsert, so every boot
converges instead of dying on the FK. Spawning a real agent with the same
id later replaces the placeholder through the normal spawn path.

## Daemon-native recurring jobs (MAQ-432)

Besides the DB-driven `scheduler` (`scheduled_jobs` → agent inbox) and the
pipeline loops, the orchestrator runs a small fixed set of in-process
recurring jobs through `internal/nativejobs`: `maq-decisao-humana` (human
approve/reject polling + pending-approval aging reminder) and
`maq-vigia-stalled` (the doctor's stalled-task/state-vs-artifact sweep). Each
job has one goroutine and one `native_job_heartbeat` row; the old external
crons on playa are fallback only (run when `MAQUINISTA_NATIVE_CRONS=off` or
the heartbeat is stale past `max(3× interval, 10m)`). See
[pipeline.md](pipeline.md) for the decision-job contract and
[database.md](database.md) for the heartbeat table.

## TODO

- [ ] Document task status machine in full
- [ ] Document coordinator delegation protocol (soul-level, not code-level)
- [ ] Document planner → task graph → orchestrator handoff
- [ ] Subtask agent teardown / cleanup
- [ ] Multi-project orchestrator support
- [ ] plans/active/multi-agent-registry.md implementation status
