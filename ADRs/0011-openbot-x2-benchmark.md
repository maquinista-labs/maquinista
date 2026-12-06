# ADR-0011: OpenBot ×2 benchmark — stay the course on chat-native execution; adopt an ACP runner adapter, task lifecycle verbs, and a spec'd product API

- **Status:** Proposed (pending owner approval)
- **Date:** 2026-11-30
- **Deciders:** repo owner
- **Scope:** runner subsystem (ADR-0002 port), pipeline task lifecycle, product API seam (ADR-0009 fase gate); positions maquinista against the two unrelated products named "OpenBot" and the Aug-2026 wave of harness runners / AI-coworker workspaces
- **Type:** benchmark (ADR-0007 lineage); the reading half lives in the reader note of 30/11 — this file carries the decision

## Context

The owner asked (30/11, Telegram) for an ADR-style research doc comparing maquinista — backend,
frontend product features, and protocols — against OpenBot, to decide what to incorporate and
what not. He linked two share.google items that resolved to **two unrelated products sharing
one name**, both born mid-August 2026, both ~13–14k★:

- **CopilotKit/OpenBot** (`github.com/CopilotKit/OpenBot`, [open.bot](https://open.bot)) —
  14,119★, TypeScript, MIT app template + **separately-licensed CopilotKit Intelligence**,
  created 2026-08-17, release v1.2.3. Self-hostable enterprise AI-coworker workspace: Docker
  Compose on a laptop, Helm + Kubernetes for teams.
- **nightly-labs/openbot** ([openbot.run](https://openbot.run)) — 12,960★, TypeScript,
  **PolyForm Noncommercial 1.0.0** (versions ≤ 0.1.11 remain Apache-2.0; commercial licenses
  sold in-app: Starter 1 user / Team 2–25 users), created 2026-08-12, release v0.81.3, daily
  releases. Local-first Electron desktop workspace for persistent agent teammates.

Both position against xAI's Grok Bot — CopilotKit's Product Hunt badge reads "OpenBot - Grok
Bot alternative"; nightly-labs ships a Grok Bot export/import agent ("Export my agents for
OpenBot" preserves agents as memories). ADR-0009 already mapped that product landscape
(Grok Bot, Slack-native coding agents, OSS Telegram bridges); this ADR reads both OpenBots
from the **platform** side. The nightly-labs product is the closest structural cousin
maquinista has been measured against yet — it even publishes an
[OpenBot vs Hermes Agent comparison](https://openbot.run/compare/hermes-agent) (checked 29/11).

Receipts (all fetched 30/11): CK README + `docs/{architecture,how-openbot-works,approvals,
agent-frameworks,coworkers}.md` + `api/README.md` from raw.githubusercontent; NL README +
`docs/ARCHITECTURE.md` + LICENSE likewise; both GitHub API star/license receipts in the
reader note.

### What each actually is

**CopilotKit/OpenBot — the governed org workspace.** Three parts: frontends (Mac, Windows,
web, iOS, Android, Slack, Teams), a backend ("Runs the workspace API and built-in Bots …
enforces identity, permissions, action policies, and audit at its API"), and CopilotKit
Intelligence ("Durable conversations, memory, Automatic Learning … Separately licensed; runs
on Kubernetes alongside OpenBot"). A Bot is a protocol citizen, verbatim: "A Bot is any
endpoint speaking AG-UI, the open protocol for agent-to-user interaction" — LangGraph,
Mastra, CrewAI, Pydantic AI, Google ADK, or handwritten, "and the governance rides the
protocol rather than the framework." Every acting tool call goes through one gateway:
"resolves the target, decides it against your policy, records an audit row, and only then
acts, or refuses and names the rule" — CEL policies, fail-closed, deny-before-allow,
initiator-aware (`initiator.*` lets a rule refuse a scheduled routine what it allows a
person). Computers: one container per person/Bot with its own Chromium, logins and workspace,
gVisor via `COMPUTER_RUNTIME=runsc`, loopback bind + per-container token. A Bot's surface is
eight fixed things, always in this order: Conversations, Routines, Memory, Skills, Apps,
Computer, Approvals, Activity — each configurable in at most three places (one Bot / every
Bot / Admin). API discipline: OpenAPI 3.1, one file per area, generated client, redocly CI
with deprecation rules; every write takes an `Idempotency-Key`; errors as
`application/problem+json`; cursor paging; AsyncAPI 3.1 describes the WebSocket channels
(run streaming, live screen, terminal). Replicas coordinate over PostgreSQL LISTEN/NOTIFY
(`channel_activity`, `action_policy_changed`, `openbot_work_offered`) with the doctrine,
verbatim: "A notification is never the record: the listener re-reads the row or the queue."
Human handover is a first-class event family (`computer.help_requested` /
`computer.control_taken` / `computer.control_released`); while a person drives, Bot actions
are refused, not queued. Secrets never enter the transcript — audit records that one was
requested and its length, not its value. Routines: server-fired schedules with a 15-minute
floor, a cap of 20 enabled per person, and auto-off after ten consecutive failures.

**nightly-labs/openbot — the desktop harness runner.** Electron main hosts provider CLIs as
child processes: Codex App Server (stdio JSONL), Claude Agent SDK (stream JSON), plus Grok,
OpenCode, Gemini, Cursor, Cline, Kimi, Devin, GitHub Copilot, Mistral CLIs and **Hermes
Agent over ACP**; custom OpenAI-compatible endpoints; local Ollama/LM Studio detection;
provider runtimes downloaded and pinned in one store. Canonical state is a SQLite event log
+ read projections (`userData/openbot.db`), per-agent workspaces at `~/OpenBot/Agents/<id>`
with provider homes (`~/.codex`, `~/.claude`, `~/.grok`, `~/.hermes`) left untouched. FIFO
message queues with pause/resume/cancel and crash-safe persistence; agent-to-agent messages,
replies, reactions, and managed file transfers with SHA-256 manifests; shared channel chats
with one task owner and Stop / Resume / Reassign / Archive / Restore controls; a persistent
sandboxed embedded browser; Computer Use via a `cua-driver` child process; skills in the
Codex `SKILL.md` folder format with a versioned local library and a Marketplace
(Agents/Skills/Apps); per-agent context monitoring with automatic compaction before window
exhaustion; optional accounts on Cloudflare Workers + D1 (one-time email codes) with team
tunnels; i18n in 15 languages. Session binding solved at the product level: "OpenBot keeps
one stable local conversation when an agent changes between Codex, Grok, and Claude." And
the anti-boundary, explicit: agents run `danger-full-access` with `approvalPolicy: never`;
"Full local access is an explicit current product decision, not a security boundary."

### Layer map: two OpenBots ↔ maquinista

| Concern | CopilotKit/OpenBot | nightly-labs/openbot | maquinista |
|---|---|---|---|
| State locus | PostgreSQL (audit, credentials, policy, work queue) + Intelligence threads | SQLite event log + projections | Postgres SoR (arch/database.md); tmux holds zero durable state (ADR-0002) |
| Agent protocol | AG-UI — any HTTP endpoint is a Bot; managed LangGraph/Mastra harness images | ACP + per-CLI child-process adapters (Codex stdio JSONL, Claude stream JSON, …) | `AgentRunner` port: claude, openclaude, opencode, pi, custom (`internal/runner/pi.go` registers `pi`) |
| Session binding | one Intelligence thread per channel; group chats get per-bot threads | one stable conversation across provider switches | binding v2: sticky/mtime/duplicate-claim re-pair (migration 015) |
| Human channel | seven frontends over one API | desktop app; web/mobile as companions | Telegram-first + embedded Next.js dashboard; ADR-0009 Rev 2 splits the dashboard out as the product's own IDE/app |
| Approvals / governance | gateway-only-way-in; CEL fail-closed; audit-first; refusals name the rule | **none** — danger-full-access by explicit product decision | VERDICT contract (approve/request_changes/needs_human) + MAQUINISTA.md binding criteria + guarded transitions (`dispatch.go:257`) |
| Isolation | container per person/Bot, `runsc` gVisor option, loopback + tokens | none; local user perms | substrate microVM/gVisor on barceloneta (ADR-0003/0004; sandbox P0 measured 30/11, Firecracker rev 2) |
| Task lifecycle | approvals queue; handover as control events | FIFO queues + Stop/Resume/Reassign/Archive/Restore | pipeline states + verdict episodes; review rounds re-mint (no reassign/archive verbs) |
| Scheduling | Routines: 15-min floor, cap 20, 10-fail auto-off | routines + routine flows | no product surface yet |
| Skills | instructions only, `/`-invoked, `skill-creator` | Codex-format `SKILL.md`, versioned library, Marketplace | harness-side house skills; no product surface |
| A2A | `@Name` handover under the same grants/caps/audit | first-class messages, reactions, managed transfers | A2A mentions → same `agent_inbox` (routing.md ladder) |
| API contract | OpenAPI 3.1 + AsyncAPI 3.1, generated clients, `Idempotency-Key`, redocly CI | Team API compatibility boundary doc | none public — dashboard Go routes, ad-hoc |
| Multi-tenancy | organizations, RBAC, SCIM, SAML/OIDC | optional accounts (CF D1); per-tenant macOS users for shared hosts | per-tenant substrate namespaces (ADR-0003); product is B2C-only (ADR-0009 Rev 4) |
| License | MIT template; Intelligence separately licensed (free laptop / trial / production) | PolyForm NC, commercial in-app; ≤ 0.1.11 Apache | proprietary house |

### The three structural reads

1. **The chassis is consensus — validation, not news.** All three keep durable state in a
   database and never in agent-owned files ("Postgres is the system of record" is NL's
   "canonical OpenBot event log and projections" is CK's "Decisions land in PostgreSQL …
   a notification is never the record"). All three give each agent its own computer (CK
   containers, NL per-agent dirs + pinned runtimes, our substrate microVMs). All three hit
   the agent↔session binding problem (NL's cross-provider stable conversation is our
   binding v2 with a GUI). Nothing here reopens an ADR; the invariant list survives contact.

2. **The fork is where the boss sits.** CK assumes the boss is an org (Slack/Teams/web/mobile
   through one governed API). NL assumes the boss sits at the same desktop (the app is the
   surface; mobile is a remote control). maquinista assumes the boss lives in chat (Telegram
   topics; agents headless on a box). NL is the strongest evidence yet that the desktop
   harness-runner lane is commercially real — 13k★ in 3.5 months, a release almost daily, a
   Grok Bot import path to pull chat-native users onto the desktop — but its PolyForm NC
   license is license-sale, not SaaS, and its explicit no-boundaries stance keeps it out of
   the hosted-B2C quadrant ADR-0009 targets. CK serves the team/enterprise lane ADR-0009
   Rev 4 rejected outright (B2C only, ever). The wedge holds against both.

3. **Governance is the differentiator, and NL proves it by omission.** NL ships zero
   approvals and zero isolation — and says so verbatim. CK ships the policy gateway as a
   product layer for enterprises. maquinista's substrate (microVM/gVisor, default-deny
   egress) + verdict pipeline is the hosted answer to what CK productized and NL refused.
   The comparison strengthens ADR-0009's empty quadrant rather than threatening it.

## Options Considered

| Option | Description | Verdict | Effort |
|---|---|---|---|
| A | Rebuild on CK's backend (AG-UI + Intelligence) or embed NL as the execution layer | Rejected — wrong boss-location bet (org/desktop vs chat); Intelligence is separately licensed with a signed-command management agent; AG-UI inverts the executor port; loses Telegram wedge, Postgres SoR, and the pipeline | weeks, negative ROI |
| B | Stay the course; adopt four targeted patterns (ACP runner adapter, task lifecycle verbs, spec'd API surface, routines guardrails as a recorded product pattern) | **Chosen** | 5–8 dev days |
| C | Stay the course; adopt nothing | Rejected — ACP demand is now market-proven by a 13k★ product (the ADR-0002 growth rule's "second real implementation demand" has arrived); the API contract is ADR-0009's product prerequisite; lifecycle verbs are pipeline debt already felt in the re-mint pattern | 0 d, debt stays |

## Decision

Option B, in falsifier-first order:

### S-10a — ACP runner adapter spike (falsifier, 1 d)

**The load-bearing assumption to falsify:** an ACP-speaking agent (Hermes, OpenCode, Gemini
CLI, …) can drive a maquinista task turn end-to-end through the existing port — spawn via
`AgentRunner`, transcript/turn events land in the same inbox/outbox pipeline, and the
turn-end completion contract (ADR-0008) fires from ACP's session/update stream. NL's provider
list is the demand proof: they ship Hermes, OpenCode, Gemini, Cursor, Cline, Kimi, Devin,
Copilot, and Mistral through ACP or child-process adapters. Implementation: an `acp` runner
behind the port — deepseek (ADR-0001) was the first product-driven growth of the port; a
13k★ product betting on ACP is the second demand signal. If the turn-end contract cannot be
expressed over ACP's stream, report and stop; fork-adjacent ideas (CK-01) inherit the
verdict.

### TL-01 — Task lifecycle verbs: reassign, archive/restore (1–2 d)

NL's shared-chat controls map onto pipeline states we lack. **Reassign** = move a live task
to a different agent row (binding v2 re-pair does the hard part; dispatcher picks up the new
binding). **Archive/Restore** = a terminal state beyond cancel for completed-but-kept
episodes. Same family as CK-01 (checkpoint/fork, ADR-0007): branching, reassignment, and
re-minting are three answers to "what do we mean when a review round changes the worker."
Guarded transitions only, `dispatch.go:257` pattern; no new tables.

### AP-01 — Spec'd API surface for the product seam (3–5 d, gated on the ADR-0009 fase ADR)

CK's discipline is the receipt: per-area OpenAPI 3.1 files, generated client, redocly CI
enforcing deprecation rules, `Idempotency-Key` on every write, AsyncAPI 3.1 for streams. Our
dashboard routes are ad-hoc Go handlers — fine for an embedded operator UI, wrong as the
contract ADR-0009 Rev 2 composes on (Telegram leg + own IDE/app over maquinista execution).
First spec'd areas: conversations/tasks/inbox read paths + the TL-01 verbs. Not started
before the fase ADR defines the seam.

### RT-01 — Routines guardrails pattern (recorded only, 0 d now)

When chat-scheduled tasks become a product surface (ADR-0009 fase), copy CK's guardrails
wholesale: a schedule floor (15 min), a per-user cap on enabled routines (20), and auto-off
after ten consecutive failures — "switch a routine off rather than burn model spend forever."
Server-fired, nothing extra to run. Pattern recorded; nothing built.

### Non-adoptions (each with the why)

- **AG-UI as the agent protocol:** a server-endpoint contract; our agents are local CLI
  processes whose transcript files are the truth (ADR-0002). ACP is the compatible direction
  (local process, stdio); AG-UI would invert the executor port we fought to keep thin.
- **CopilotKit Intelligence / the enterprise lane:** separate license, a management agent
  phoning home over mutual TLS and restarting workloads "on commands CopilotKit signs," an
  org/SSO/SCIM stack — the exact lane ADR-0009 Rev 4 rejected. The governance *patterns*
  (CEL fail-closed, initiator-aware policy, refusal names the rule) are receipts for guard
  work already in flight, not a reason to adopt the stack.
- **Desktop-first surface:** contradicts the chat-native wedge. NL's own Grok Bot import
  path shows chat-native agents are the contested market — we are already there.
- **danger-full-access execution:** the opposite of ADR-0003/0004. NL can afford it because
  one user owns the machine; a hosted multi-user product cannot, ever.
- **Marketplace / skills-as-product:** skills are house harness convention, not a product
  surface. Revisit only if the B2C product grows user-authored skills.
- **Per-agent auto-compaction (NL):** our runners own their context windows
  (harness-native); compaction inside maquinista would duplicate the harness. Revisit only
  for A2A mailbox threads that grow unbounded across agents — none today.

## Effort Estimate

| ID | Task | Effort |
|---|---|---|
| S-10a | ACP runner adapter spike (falsifier first) | 1 d |
| TL-01 | Reassign + archive/restore verbs | 1–2 d |
| AP-01 | OpenAPI/AsyncAPI surface, first areas | 3–5 d (gated) |
| RT-01 | Routines guardrails pattern | recorded only |
| | **Total (buildable items)** | **5–8 dev days** |

Sequencing: S-10a and TL-01 are independent; AP-01 waits on the ADR-0009 fase ADR.

## Revisit Triggers

- nightly-labs ships hosted multi-tenant service **with** approvals/isolation (their
  "Hosted servers" + shared-macOS-hosts pattern is the early form of exactly that) → the
  desktop lane starts competing with ADR-0009's IDE/app surface; re-open the landscape.
- The PolyForm license re-opens (Apache again) or NL ships a Telegram channel → their runner
  zoo becomes directly reusable code; re-evaluate embedding.
- CK open-cores Intelligence, or AG-UI v2 absorbs ACP semantics → recheck Option A premises.
- ACP consolidates (most harness CLIs speak it natively) → S-10a graduates from spike to
  the default runner path, and custom per-CLI adapters become the exception.

## References

- CK README + docs (architecture, how-openbot-works, approvals, agent-frameworks, coworkers,
  api/README) — `github.com/CopilotKit/OpenBot`, raw.githubusercontent, fetched 30/11/2026
- NL README + docs/ARCHITECTURE.md + LICENSE — `github.com/nightly-labs/openbot`, fetched
  30/11/2026; openbot.run/compare/hermes-agent via r.jina.ai 30/11/2026
- Reader note 30/11 — "Two products named OpenBot, read against maquinista"
  (wiki/Readings/2026/2026-11 November.md, commit `7919ea1`)
- ADR-0001 (deepseek runner), ADR-0002 (executor port), ADR-0003/0004 (substrate,
  barceloneta), ADR-0005 (pipeline), ADR-0007 (kagent benchmark — CK-01 fork, DG-01
  guards), ADR-0008 (turn-end contract), ADR-0009 (product MVP, Rev 2–4)
- `internal/runner/{runner,pi,claude,opencode}.go`, `internal/pipeline/dispatch.go:257`,
  `arch/{database,messaging,routing,dashboard}.md`
