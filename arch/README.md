# Architecture

Durable truths about how maquinista works. Each file covers one concern.
These are not plans (see `plans/`) and not user docs (see `docs/`) — they
describe invariants that cut across the codebase and should stay accurate
as the system evolves.

Files may contain `## TODO` sections that reference active plans. Those
sections are stubs waiting to be filled in once the plan lands.

| File | What it covers |
|------|----------------|
| [slices.md](slices.md) | Monorepo vertical slices: `maquinista-ui` / `maquinista-router` / `maquinista-agent` mapping and gates |
| [router.md](router.md) | UI-tier edge on brisakube: operator session, rate limit, gateway REST/SSE proxy (ADR-0020) |
| [messaging.md](messaging.md) | Shared inbox/outbox model, relay fanout, Telegram vs dashboard delivery |
| [routing.md](routing.md) | Four-tier message routing ladder, topic bindings, A2A routing |
| [agent-lifecycle.md](agent-lifecycle.md) | Status model, spawn paths, reconcile loop, session resume |
| [runners.md](runners.md) | Claude / OpenCode / OpenClaude, launch command, transcript tailing |
| [soul-and-identity.md](soul-and-identity.md) | Soul schema, rendering, memory blocks, identity across restarts |
| [workspaces.md](workspaces.md) | Shared / agent / task scopes, git worktrees, workspace switching |
| [orchestration.md](orchestration.md) | Three-agent trio, task graph, orchestrator engine, job registry |
| [pipeline.md](pipeline.md) | Ticket-system↔task bridge: intake claim loop, queue-class labels (`pipeline` / `heal` / `operator`), sync board mirror (provider-neutral, ADR-0006) |
| [gateway.md](gateway.md) | External-client HTTP gateway (mqn_ tokens, scopes, audit), mcp-maquinista shim (ADR-0015) |
| [sidecar.md](sidecar.md) | Per-agent supervisor design, current transitional state, migration path |
| [dashboard.md](dashboard.md) | Stateless UI slice on brisakube, router/gateway data path, API routes, SSE, operator view |
| [database.md](database.md) | Postgres as single source of truth, migrations, NOTIFY channels, key tables |
| [outbox.md](outbox.md) | Durable obligations: outbox family (agent_outbox/channel_deliveries/task_outbox), drainer pattern, MAQ-320 ghost-card fix |
| [deploy.md](deploy.md) | `maquinista deploy` verb: preflight guards, `--wait-idle` drain, post-merge systemd path trigger, freshness alarm, §9 binary swap |
| [artifacts.md](artifacts.md) | Agent-published HTML bundles (`artifact/v1`): viewer-first sandboxed panel, publish contract, disabled-by-default hosting seam (ADR-0012 S-1a) |

**Target architecture (2026-12-06):** the owner-approved deck
(`plans/reference/target-architecture-deck.html`) restructures delivery into
three monorepo slices — `maquinista-ui` (stateless, brisakube) /
`maquinista-router` (thin edge, k8s Service) / `maquinista-agent` (engine +
gateway + Postgres, movable tier) — behind a public cloudflared named
tunnel. Decisions: [ADR-0019](../ADRs/0019-monorepo-vertical-slices.md),
[ADR-0020](../ADRs/0020-edge-delivery-topology.md). M0 scaffolding
(MAQ-85) is landed: the slice directories exist and
[slices.md](slices.md) records the mapping. The router edge (MAQ-86) is
documented in [router.md](router.md); [dashboard.md](dashboard.md) records
the post-MAQ-89 standalone UI delivery and the decommissioned embedded serve
path.

The delivery ring is engine-owned end to end (ADR-0023 M0): intake claims
`Todo`+`pipeline` cards every 60 s and `promoteBacklog` refills that intake
from `Backlog` on the same tick, capacity-gated by the motor's own live-leg
count. "Backlog → In Progress with no human push" is what the tree now does
when `MAQUINISTA_PROMOTE` is on; with the flag off the pass only observes
(candidates/slots/hold reason on the bridge heartbeat), so rollback is one env
flip. The shelves that target state is allowed to drain are intentional:
p1/p2 intake and gated p3 idle-fill are admitted, p4 is deliberately closed,
and p0 (post-G2) means "not triaged yet", never an admission lane. A card has
24 h to get a queue-class label and a real priority (or a dated
`maquinista-backlog-triage` not-runnable comment). See
[pipeline.md](pipeline.md#backlog-admission--promotebacklog-adr-0023-m0) and
[pipeline.md §Shelf contracts and daily triage](pipeline.md#shelf-contracts-and-daily-triage-g9).
