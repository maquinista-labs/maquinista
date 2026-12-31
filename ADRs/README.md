# ADRs

Architecture Decision Records for maquinista. Each ADR captures one decision
with its context, options, and consequences at the time it was made. ADRs are
never deleted; superseded ones link to their replacement.

Status lifecycle: Proposed → Accepted → Deprecated/Superseded.

| ADR | Title | Status |
|---|---|---|
| [0001](0001-deepseek-harness-integration.md) | DeepSeek harness integration (thin claude-compatible runner) | Proposed |
| [0002](0002-executor-port.md) | Executor port — decouple agent session I/O from tmux (ports & adapters) | Proposed |
| [0003](0003-substrate-hetzner-multitenant.md) | Substrate/AX executor on dedicated Hetzner box, multi-tenant | Superseded (by 0004, 0010, 0012-amendment) |
| [0004](0004-barceloneta-nuc-execution-box.md) | Barceloneta NUC as execution box — owned silicon first, Robot as scale-out | Accepted |
| [0005](0005-linear-pr-iteration-pipeline.md) | Linear-driven PR iteration pipeline — tlc-spec-lean execution via maquinista agent sessions | Accepted |
| [0006](0006-ticket-provider-abstraction.md) | Ticket-provider abstraction — vendor-neutral pipeline core behind a TicketProvider seam | Proposed |
| [0007](0007-kagent-benchmark.md) | kagent benchmark — stay the course; adopt OTel tracing, checkpoint/fork, temporal verdict guards | Proposed |
| [0008](0008-turn-end-completion-contract.md) | Turn-end completion contract for pipeline agents — watchdog demoted to backstop | Accepted |
| [0009](0009-grok-bot-coding-product-mvp-and-pricing.md) | Grok-bot-style coding product on maquinista — landscape, gaps, MVP, pricing | Accepted (Rev 6 — web-app-first, 2026-12-18) |
| [0010](0010-sandbox-provider-seam.md) | sandbox.Provider — execution-substrate seam with tmux as first backend | Accepted (05/12/2026) |
| [0011](0011-openbot-x2-benchmark.md) | OpenBot ×2 benchmark — stay the course on chat-native execution; adopt ACP runner adapter, task lifecycle verbs, spec'd product API | Proposed |
| [0012](0012-laze-benchmark.md) | Laze benchmark — keep chassis and web UI; evolve toward web channels, agent members with durable context, permissions, collaboration, artifact apps | Proposed (amended 2026-12-18 — trigger check) |
| [0013](0013-external-clients-brisar-agents-hermes-client.md) | External clients of the maquinista — origin + shared contract (ten protocol decisions); split 02/12/2026 into 0014 (Brisar) and 0015 (Hermes) | Accepted (split) |
| [0014](0014-brisar-agents-inside-maquinista.md) | Brisar agents inside the maquinista — classes, envelope v1, runner contract, phases (P0 gate → P5c), migration M0–M4 | Accepted |
| [0015](0015-hermes-external-client.md) | Hermes as first external client — HTTP gateway + `mqn_` tokens, MCP tools, completion webhooks at P4, CLI fallback | Accepted |
| [0016](0016-repo-generic-pipeline.md) | Repo-generic pipeline — the target repo becomes task data (repos registry, per-task worktrees, gate profiles, run-log state) | Proposed |
| [0017](0017-operator-cards.md) | Operator cards — human-action tickets get a type (`operator` label), a channel (Operator queue topic), and a view (dashboard Operator page) | Accepted (2026-12-06) |
| [0018](0018-a2a-envelope-in-the-soul.md) | A2A envelope lives in the soul — P0 premise-walk verdict and mailbox hygiene (relay dedupe, EOF anchor, conversation backfill, doctor) | Accepted |
| [0019](0019-monorepo-vertical-slices.md) | Monorepo vertical slices — `maquinista-ui` / `maquinista-router` / `maquinista-agent`; dashboard splits out of the binary, zero DB cred in the UI tier | Proposed |
| [0020](0020-edge-delivery-topology.md) | Edge & delivery topology — public HTTPS via cloudflared named tunnel, fixed k8s UI tier, movable engine tier | Proposed |
| [0021](0021-task-worktree-guest-boundary.md) | The task worktree does not cross the guest boundary — pipeline roles stay host-bound through P7; SpawnFresh provider-aware with a default-deny pin | Accepted (2026-12-07) |
| [0022](0022-sandbox-disk-lifecycle.md) | Bounded sandbox VM lifetime, client-configurable gate workspace root, per-round disk diet | Accepted (2026-12-10) |
| [0023](0023-backlog-promotion-in-engine.md) | Backlog promotion inside the engine — capacity-triggered admission behind `MAQUINISTA_PROMOTE`, idle-fill for p3, starvation counters | Accepted (M0 implemented, MAQ-478; amended by 0033 — chain edges + blocked guard) |
| [0024](0024-post-merge-deploy.md) | Post-merge deploy via systemd path unit + hourly binary-freshness alarm; retires the external deploy-sync cron | Accepted (2026-12-14) |
| [0025](0025-worker-names-and-addressing.md) | Worker names and cross-conversation addressing — durable `(task, role)` aliases over ephemeral pipeline legs | Proposed |
| [0026](0026-scheduled-tasks.md) | Scheduled tasks — engine-owned cadence, M0 admission reuse (single board admission writer), unattended microVM runs, RT-01 guard rails | Proposed |
| [0027](0027-coordinator-channel.md) | Coordinator channel — ask-to-task entry under Maquinista; topic vs dedicated group vs repo-native, durable task origin/owner, A2A deferral, progress mirror | Proposed |
| [0028](0028-brisar-ui-ideas-snapshot.md) | Brisar UI ideas port — snapshot adoptions (PWA shell done, mobile shell patterns, tokens artifact, WIG pass); never a canonical tracking dependency | Accepted (2026-12-21) |
| [0029](0029-fleet-pulse-and-paged-agents-list.md) | Fleet pulse replaces cost KPIs — server-paged, filtered, searchable agents list; readable identity, honest status, chat prompt rendering | Proposed |
| [0031](0031-objective-round-completion-gates.md) | Objective round-completion gates — sound dirty-tree veto at done, pseudo-assertion + assertion-removal tripwires at merge, shadow-mode first (arXiv 2612.31933) | Proposed |
| [0032](0032-transcript-persistence.md) | Transcript persistence — full agent conversations stored in Postgres, UI-visible post-mortem; `MAQUINISTA_TRANSCRIPT_PERSIST` default off, compaction deferred | Accepted (2026-12-24) |
| [0033](0033-legible-chain-edges-and-successor-promotion.md) | Legible chain edges + successor-on-Done promotion — native Linear `blocks`/`blocked by` relations gate `promoteBacklog`; hard fail-closed on unreadable relations; VG-4/VG-5 migrate off manual p0 | Implemented (2026-12-26, MAQ-480) |
| [0034](0034-native-task-board-behind-provider-seam.md) | Native task board behind the provider seam — Postgres projects/issues, canonical state vocabulary, machine/human ownership, native `IssueRelations.BlockedBy`, Linear as an optional external provider with one-shot importer, zero-drift gate and switchover/rollback runbook | Proposed |
| [0036](0036-operator-keyed-rate-limiting.md) | Operator-keyed, split read/mutation rate limiting at the router — per-operator budgets, SSE-primary conversation polling, visible rejections | Accepted (2026-12-30, MAQ-520) |
| [0037](0037-agent-instance-ref.md) | Backend-agnostic agent instance handle — canonical `agents.instance_ref` (`"<backend>:<id>"`), respawn/reconcile/drive/kill read it instead of overloading `tmux_window` | Accepted (2026-12-30, MAQ-521) |
| [0035](0035-specular-model-checking-pilot.md) | Specular pilot — push-button model checking of the scheduler-claim and outbox-delivery seams; offline, trace-validated against real rows, shadow report + replay tests only, nothing blocks CI | Proposed |
| [0038](0038-outbox-nul-sanitization.md) | Outbox NUL-byte sanitization at the mailbox sink — scrub `\u0000` from `AppendOutbox` payloads (content + mentions), kill the 22P05 transcript replay storm | Accepted (2026-12-31) |
