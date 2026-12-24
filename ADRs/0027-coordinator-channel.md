# ADR-0027: Coordinator channel — a single ask-to-task entry under Maquinista

- **Status:** Proposed (decision requested from the repo owner)
- **Date:** 2026-12-20
- **Deciders:** Otavio (repo owner)
- **Scope:** The Telegram entry surface for debug asks, the intake path that turns an ask into a tracked task with an owner, the A2A deferral path, and the projection of task progress back into the originating thread. This ADR decides the shape and its one-way doors; it deliberately ships **no** code in `internal/**`, `cmd/**`, or applied migrations. Implementation cards follow the owner's A/B/C choice.
- **Related:** ADR-0005 (pipeline state machine), ADR-0008 (turn-end completion), ADR-0013/0014/0018 (A2A envelope), ADR-0017 (operator cards), ADR-0025 (durable worker addresses), ADR-0026 (scheduled tasks), `arch/messaging.md`, `arch/routing.md`, `arch/pipeline.md`, `arch/database.md`.

## Context

### The missing entry point

Today a debug ask is just a chat message. The four-tier routing ladder resolves it to an agent (`internal/routing/routing.go:260` — mention, owner binding, tier-3 spawn, picker), the sidecar drives it into a tmux pane, and the reply returns through `agent_outbox`. Nothing in that path creates a task row, assigns a durable owner, or makes the work visible to the task state machine. Whoever happens to see the message handles it ad hoc. That is exactly the gap this ADR closes.

The pieces already exist:

| Piece | Current state | Evidence |
|---|---|---|
| Telegram entry | Forum topics bound to agents through `topic_agent_bindings`; `topic_provisioner` creates topics for `role='user'` agents and also for the synthetic Pipeline / Operator notifiers | `internal/bot/topic_provisioner.go:122-180`, `:64-112` |
| Routing | Four-tier ladder; tier 2 is the existing topic→agent owner binding | `internal/routing/routing.go:260-320`, `:436-480` |
| Coordinator identity | `coordinator` soul template exists (`allow_delegation = TRUE`) but **no agent row is seeded** | `internal/db/migrations/028_seed_default_agents.sql:24-41` |
| Task intake | Typed task creation exists (`maquinista add`, `maquinista tasks create`); ticket intake is the provider bridge | `cmd/maquinista/cmd_add.go:23-82`, `cmd/maquinista/cmd_tasks.go:20-35`, `internal/pipeline/bridge.go:133-203` |
| A2A | Relay parses `[@handle: text]` and inserts `agent_inbox` rows with the A2A loop guard; synchronous `AskAgent` also exists | `internal/relay/relay.go:186-268`, `internal/a2a/a2a.go:67` |
| Task notifications | Pipeline events are written as outbox rows for the synthetic `pipeline` agent and land in the **Pipeline topic**, not in the thread that asked | `internal/pipeline/notify.go:22-75`, `:125-142` |
| Channel substrate | `channels` / `channel_members` and nullable channel stamps exist, but are not wired into routing or delivery | `internal/db/migrations/059_channels.sql` |

### The two structural gaps

1. **A task has no origin.** `tasks` has title, body, status, `claimed_by`, `project_id`, and JSONB metadata (`internal/db/migrations/001_initial.sql:2-17`), but no channel/chat/thread link. Even if the Coordinator creates a task, later pipeline events cannot answer “which thread asked for this?”.
2. **A task has no durable owner separate from its execution lease.** `claimed_by` is the scheduler's ephemeral worker claim. It is cleared on release and changes every round. “Owner” in the acceptance criteria means the agent responsible for the ask, not whichever implementor happened to claim it.

Both gaps are independent of A/B/C. A dedicated group, a topic, or a repo-native card all need an origin link and an owner edge if progress is to come back to the right place.

### What the owner actually asked for

Otavio posts a debug ask once, in one place. It becomes a tracked task with an owner agent. The Coordinator defers investigation/fixing to the right specialist through A2A. Progress and outcome are reported in the same thread. The channel is the entry point; Postgres remains the system of record.

## Options

### Option A — Topic-scoped Coordinator topic (recommended)

A **“Coordinator” topic inside the existing Maquinista group**, owner-bound to a persistent `coordinator` agent created from the existing soul template. A normal Telegram message in that topic is already an `agent_inbox` row; the coordinator consumes it and turns it into a task through the typed task surface. Deferrals use the existing A2A mention/AskAgent machinery.

- **Surface:** one new topic, existing group, existing auth, existing routing tier 2.
- **Intake:** coordinator agent + a narrow task-intake helper. The agent may ask one clarifying question; otherwise it creates a `ready` task with origin metadata and an owner.
- **Deferral:** `[@fixer: …]` / `[@agent: …]` outbox mentions, or `AskAgent` for a bounded diagnostic question. No new transport.
- **Progress:** a deterministic projector reads task events and writes explicit `channel_deliveries` back to the task's origin `(chat_id, thread_id)`. The Pipeline topic keeps its existing copy.
- **Cost:** lowest. Reuses topic provisioning, routing, mailbox, relay, A2A, task CLI, and notification plumbing. New work is mainly the intake contract, origin/owner fields, and the origin-thread projector.
- **One-way doors:** the task origin/owner schema and the coordinator agent id/handle. The topic itself is easy to rename or move.
- **Risks:** the coordinator is an LLM in the intake path (pane down ⇒ asks stay durable in `agent_inbox` but are not converted until it returns); the shared group is noisier than a dedicated one.

### Option B — Dedicated “Coordinator” group

Same flow as A, but provision a **separate Telegram group**. This buys a cleaner notification and membership surface at the cost of a second group lifecycle.

- **Surface:** new group, new topic/binding, new membership/auth surface.
- **Wiring delta over A:** multi-group provisioning (the topic provisioner currently assumes `AllowedGroups[0]`, `internal/bot/topic_provisioner.go:78,124`), group-specific bindings and health checks, group-scoped operator onboarding, and a second place where echo/notification routing must be reasoned about.
- **Cost:** medium. The task/A2A/reporting core is identical to A.
- **One-way doors:** the group id and its membership contract; moving later means recreating bindings and history.
- **When it wins:** if Coordinator traffic must be isolated from every other Maquinista notification, or if non-engineering stakeholders need access without seeing the rest of the fleet. Neither is a stated requirement today.

### Option C — Repo-native intake; the channel is a mirror

Asks become **engine tasks/cards directly**; the channel only displays the task journal. There is no conversational coordinator in the critical path.

- **Surface:** either a deterministic Telegram ingest (message → task row) or the existing board/repo as the real entry, with the Coordinator surface as a read-only projection.
- **Intake:** deterministic parser/watcher writes the task, assigns an owner by policy, and starts the workflow. Ambiguity is resolved by a templated follow-up, not free-form chat.
- **Deferral:** the same A2A path, triggered by the task's assigned owner/role rather than by an agent reading a message.
- **Progress:** the same origin-thread projector, but it is now the primary interface rather than a courtesy copy.
- **Cost:** highest for M0. It needs a new non-chat ingest path, task-authoring conventions for ad-hoc debug asks, and a projection that is good enough to replace conversation. It also needs the same origin/owner schema as A.
- **One-way doors:** the task-authoring path and the “channel is derived” semantics. Moving back to a conversational coordinator later means adding an agent at the edge, which is cheap; moving from A to C is the expensive direction.
- **When it wins:** once ask volume is high and most asks are well-structured, or once the web/dashboard is the primary surface and Telegram is only a notification leg (ADR-0009 Rev 6).

## Comparison

| Criterion | A — topic | B — group | C — repo-native |
|---|---|---|---|
| New Telegram surface | 1 topic | 1 group + topic | none or mirror topic |
| Wiring in M0 | **Lowest** | Medium | Highest |
| Works with current routing/topic provisioning | Yes | Needs multi-group work | Needs new ingest |
| Clarify ambiguous asks | Natural (chat) | Natural (chat) | Template/policy only |
| Coordinator pane down | Ask queues durably; no task yet | Same | Ask already a task |
| A2A deferral | Existing relay/AskAgent | Existing | Existing |
| Progress back to same thread | Needs origin projector | Needs origin projector | Needs origin projector |
| One-way door | Task origin/owner schema | Group membership + schema | Task-authoring path |
| Path to engine-native | Coordinator is an adapter; can be replaced later | Same as A | Already there |

**Recommendation: Option A.** It is the only option that matches the literal ask (“a Coordinator channel under the Maquinista group”) while reusing every existing mechanism. The key design constraint is that **the Coordinator is an adapter, not the source of truth**: it must create a task row immediately, and every later surface must read task state from Postgres. That keeps a later move to C a replacement of the edge, not a rewrite of the workflow.

If the owner prefers to start engine-native, the same task-origin/owner work and the same projector are prerequisites; only the ingest conversation changes.

## Decision (if A is accepted)

1. **One persistent coordinator agent**, created from the `coordinator` soul template and bound to a `Coordinator` topic in the existing group. Its soul contract is narrowed to: classify the ask, ask at most one clarifying question, create exactly one task, assign an owner, and defer. It does not implement fixes itself.
2. **The task row is created before any deferral.** The ask's origin (`channel`, `chat_id`, `thread_id`, `inbox_id`) and a durable `owner_agent_id` are stored on the task. `claimed_by` remains the execution lease and is never used as the owner.
3. **Owner assignment is explicit.** The Coordinator sets the owner to the specialist it defers to. An owner-addressed `ready` task is reserved for that A2A hand-off: the autonomous task scheduler skips it (and journals the skip) instead of dispatching a fresh implementor twice. After the owner round ends, an explicit requeue clears the live `owner_agent_id` so the scheduler may claim the task with a different implementor; the historical owner edge stays in the task journal (`task_context`) for reporting and re-entry. A failed first hand-off releases the pre-set owner as well, so a task is never reserved for a delivery that never existed.
4. **A2A deferral uses the existing envelope.** `[@handle: text]` outbox mentions (or `AskAgent` for a bounded question) — no new transport, no new loop guard, no bypass of the state machine. The A2A message carries the task id in its text so the specialist can inspect the task.
5. **Progress is projected deterministically.** On task lifecycle events (created, claimed, review, parked/pending_approval, done, failed), a projector writes `channel_deliveries` to the task origin thread. The Pipeline topic remains the fleet-wide audit surface. This projector must be idempotent and must not be the only record — task state is authoritative.
6. **The channel never owns state.** If the coordinator pane dies, the inbox row survives; if the relay dies, task state survives; if Telegram is unavailable, the task continues and the projection retries through the existing delivery machinery.

### Minimal schema shape (not implemented here)

- `tasks.origin_channel TEXT`, `tasks.origin_chat_id BIGINT`, `tasks.origin_thread_id TEXT`, `tasks.origin_inbox_id UUID REFERENCES agent_inbox(id)`; nullable because ticket-bridge and CLI tasks have no chat origin.
- `tasks.owner_agent_id TEXT REFERENCES agents(id)`; nullable, set explicitly by the Coordinator or a policy, never by `claimed_by` inference.
- Index `(origin_thread_id, created_at)` for the projector and thread history.
- No new message table: task events still ride `channel_deliveries`; task state still lives in `tasks` / `task_context`.

If a one-origin-per-task assumption proves too narrow, promote the fields to a `task_origins` table later. The reverse migration (single row → columns) is the harder direction, so the first implementation should decide this deliberately rather than storing the origin only in free-form `metadata`.

## Consequences

- **Positive:** one entry point; every ask becomes queryable state; the same task can be inspected from the dashboard, the ticket board, and the originating thread; specialists are addressed by their existing handles; a later C-style ingest reuses the task and projection core.
- **Negative / accepted:** the coordinator is an LLM and can misclassify an ask (mitigation: task creation is explicit and visible; a bad task can be parked/requeued through the existing state machine); every task event now has two notification destinations (origin thread + Pipeline topic), so dedupe and noise control matter; origin/owner columns add schema surface.
- **Not decided here:** whether the coordinator should create a ticket-provider card in addition to the task row (recommend: no for M0 — the task is the engine object; board mirroring follows the existing ticket bridge conventions).

## Decisions needed from Otavio

Answer these before an implementation card exists. Each answer selects or blocks the option named.

1. **Which architecture: A (topic), B (dedicated group), or C (repo-native)?** Blocks all implementation.
2. **If A/B: should the coordinator be one persistent agent with the `coordinator` soul, or a deterministic watcher process with a narrow parser?** Recommendation: persistent agent for M0 (chat clarification is the point), with task creation through a typed helper rather than free-form shell parsing.
3. **Owner semantics: is `owner_agent_id` the specialist the Coordinator defers to, while `claimed_by` remains the transient worker?** Recommendation: yes. Blocks the schema in §Minimal schema shape.
4. **Origin storage: first-class `tasks` columns or a `task_origins` table?** Recommendation: columns for M0; promote only if multiple origins per task become real.
5. **Progress scope: which events must reach the origin thread — created, claimed, review, parked, done/failed — and should the Pipeline topic keep every copy?** Recommendation: all terminal and human-action events to the origin; Pipeline keeps its existing audit copy.
6. **If B: which Telegram group and membership set?** Blocks group provisioning and auth work.
7. **If C: what is the non-chat authoring path (Telegram ingest vs dashboard/board), and does the channel remain writable for follow-up questions?** Blocks C's ingest and mirror design.

## Out of scope

- Changing existing pipeline verbs or the task status machine.
- A new agent runtime or a new A2A transport.
- Per-message costs, billing, or UI redesign beyond the origin-thread projection.
- Backfilling historical chat asks into tasks.
