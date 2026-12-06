# ADR-0013: External clients of the maquinista — Brisar agents inside the chassis (bridge-first, protocol citizen later) and Hermes as the first external client (HTTP gateway + MCP client as the lead, completion webhooks in both directions, CLI/SSH as fallback, peer mode reserved)

- **Status:** Accepted — **split 02/12/2026: Part 1 → [ADR-0014](0014-brisar-agents-inside-maquinista.md), Part 2 → [ADR-0015](0015-hermes-external-client.md); this document keeps the shared context and the ten protocol decisions, which both children inherit.** Part 1 (Brisar — B1-first) decided with the owner 01/12/2026; Part 2 revised later the same day: **lead = Option B (HTTP gateway + per-client `mqn_` tokens) consumed by Hermes through MCP tools, with completion webhooks maquinista→Hermes as a first-class half of the plan** (supersedes the earlier "CLI now, gateway at class A" staging). **Ten decisions approved by the owner 01–02/12/2026** (recorded under "Decisions" below; the visual PDF's §12 mirrors them — the ninth is the per-tenant migration/cutover, §9 of the PDF; the tenth is tasks-in-Linear, §4): turn-taking (mention in channel, single responder in task); Hermes v1 = poll, push at P4; NIC-less guest ⇒ text-only brain with side effects in Brisar; `tenant_id` + per-turn cost from P2; P3 gate — unisolated brain only for internal tenants until the sandbox lands; artifact pointer at P2, full R2 pipeline at P5a; three typed guard triggers; gateway with zero business logic; migration as a per-tenant switch (M0–M4) with a mirror before the flip and one-command rollback. **Tenth decision (02/12/2026): tasks live in Linear — agents create/move issues through their own skills (`linear-brisar`, `maquinista-ops`), maquinista's EXISTING intake bridge polls and claims them (ADR-0005/0006); the maquinista gains no task manager, no board and no task API — `kind='task'` conversations become the thread of the card, with `meta.ticket_issue_id`.**
- **Date:** 2026-12-01
- **Deciders:** repo owner
- **Scope:** external client surface of the maquinista (registry, inbox/outbox contract, transports: HTTP gateway with per-client tokens as the lead, MCP tool wrapper over it, completion webhooks maquinista→client, CLI/SSH as fallback), Brisar multi-tenant social agents as maquinista agents, Hermes (house agent runtime) as an offload/tracking client; UI extensions per the laze benchmark (ADR-0012); NOT in scope: porting Brisar's brain or guardrails into maquinista, migrating Brisar's social I/O
- **Type:** integration decision (ADR-0011/0012 lineage); visual companion PDF delivered in Telegram 01/12/2026 ("Brisar × maquinista — proposta de integração", 9 pages, diagrams D1–D5); PDF v2 same day reflects the Part-2 revision (B+MCP lead, bidirectional webhooks); **v4 (12 pages) adds §9 migration/cutover with the M0–M4 ladder, §12 grows to nine decisions**; **v5 (13 pages, 02/12) adds §4 "tasks live in Linear" with diagram D6 — ten decisions, and the maquinista explicitly gains no task manager**; **rev5 in-tree (02/12): phases are executed validate-first — P0 becomes a gate over six truths with evidence in `docs/run-logs/` (no build; the three-trigger guard moves to P2, where it is built)**

## Context

The owner asked (01/12, Telegram): *assuming we implement the microVM/UI-extensions solution with
laze as in the maquinista ADRs, how do we integrate the Brisar agents so they run INSIDE the
maquinista, and generate agent↔agent conversations in a format similar to openbot/grokbot/laze —
what should the protocol/communication and suggested extensions look like; produce a PDF with
diagrams.* Hours later he directed: *add this as an ADR on external client connection, also cover
launching/communicating with maquinista agents THROUGH Hermes ("this conversation, for example")
— offloading tasks to maquinista and tracking them from Hermes — think through the different
possible ways and their pros/cons.*

Two external clients, two different roles:

1. **Brisar** (multi-tenant Instagram/WhatsApp agent platform, `~/code/brisar`) wants its
   tenant agents to BE maquinista agents: same inbox, same panes, same relay, same dashboard,
   same transcript audit trail — while keeping its own brain, guardrails, chip ladder, human
   takeover, and social I/O.
2. **Hermes** (the house agent runtime this conversation runs on) wants the opposite direction:
   remain where it is, but **offload tasks** to maquinista agents and **track** them without
   leaving the Hermes session.

### The chasm (PDF diagram D1)

- Maquinista speaks **pane TUI longevo + transcript JSONL**: dispatcher writes to a PTY, a
  monitor tails the transcript, `agent_outbox` feeds the relay (Telegram topics / dashboard /
  future web channels). State is canonical in Postgres; tmux holds zero durable state.
- Brisar speaks **single-pass brain calls with no transcript**: a published snapshot (system
  prompt + last 20 messages) goes in, one reply comes out. No session, no JSONL.
- Benchmarks already decided the direction: ADR-0011 (OpenBot ×2) — *the bot is any endpoint
  speaking the protocol; governance rides the protocol, not the framework; state canon is an
  event log + projections; a notification is never the record*. ADR-0012 (laze) — web channels
  (Slack-shape), agents as channel members, **loop guard of 12** on agent↔agent turns, artifacts
  as published apps, onboarding via **token + CLI**. ADR-0001 (dsh) already mapped a third
  runner class — job-style, non-interactive — that doesn't fit the pane-TUI `AgentRunner`
  without an interface extension; the Brisar brain is exactly that class.

House heuristics apply: a harness that **reuses the TUI + transcript format** costs ≈ 1 dev day;
owning TUI/store costs multi-day. `internal/a2a/a2a.go` + `arch/messaging.md` + migration 018
(idempotency: `origin_channel`, `external_msg_id`, conversations with participants,
mentions→inbox, `NOTIFY agent_inbox_new`, `SKIP LOCKED` consumer) are the substrate to build on.

## Parts (split 02/12/2026 — two clients at two speeds)

This ADR carried two decisions moving at different speeds, so on 02/12/2026 it was split. It stays
here as the **origin and the shared contract** — not as history: both children are normative only
against the ten decisions in §Decisions below, defined once, here.

- **Part 1 → [ADR-0014](0014-brisar-agents-inside-maquinista.md)** — Brisar as a maquinista agent:
  classes of integration, envelope v1, runner contract (B1), UI extensions, the phase ladder
  (P0 gate → P5c) and the migration ladder M0–M4.
- **Part 2 → [ADR-0015](0015-hermes-external-client.md)** — Hermes as the first external client:
  gateway + `mqn_` tokens, MCP tools, completion webhooks at P4, CLI/SSH fallback, options C/D.

Why split, and why not further: Brisar's path is gated by the runner contract and by its own
P0–P3, so it cannot start anywhere else; Hermes's path rides the same gateway but can begin before
the sandbox lands. Two execution tracks, one contract. Below this size a split would only mint
cross-references.

## Decisions (approved by the owner 01–02/12/2026 — mirrors PDF §12)

1. **Turn-taking:** channel = wake only by explicit @mention; task = single responder (whoever
   claimed the card); A2A pair = counted ping-pong. (`turn_policy` in the envelope.)
2. **Hermes:** v1 = poll (`GET events`); push (signed webhook receiver) at P4, with the channels.
3. **NIC-less guest ⇒ text-only brain:** no side effects inside the microVM; effects in Brisar.
4. **`tenant_id` + per-turn cost** (`turn_cost`) in the record from P2.
5. **P3 gate:** unisolated brain (tmux) runs internal tenants only until the sandbox P3 lands.
6. **Artifact pointer at P2; full R2/SHA-256 pipeline at P5a.**
7. **Guard with three typed triggers:** `counter` · `no-mention` · `replay`.
8. **Gateway non-goal:** zero business logic — transport + authn/authz + audit only.
9. **Migration is a per-tenant switch, not an event:** mirror before the flip, external canary on
   one tenant, rollback in one command, legacy pane decommissioned only after 7 clean days
   (M0–M4, phase P4.5). Derived from the cutover question, 01/12.
10. **Tasks live in Linear, not in the maquinista** (02/12): every actor creates/moves the card
    through its ticket-system skill (`linear-brisar` BRI, `maquinista-ops` MAQ, label `pipeline`);
    the existing intake bridge polls and claims (ADR-0005/0006), the sync loop stays the single
    writer of the card state, and `kind='task'` conversations are the thread (`meta.ticket_issue_id`).
    No task manager, no board, no task API — native task management is a later `TicketProvider`,
    outside this plan.

## Consequences

- Maquinista becomes the conversation substrate for house agents (Brisar tenant agents now,
  Hermes tasks next) without owning their brains — the single-brain-per-tenant law holds.
- The `TranscriptSource` seam and the sandbox provider seam (ADR-0010) absorb the new runners;
  `internal/a2a` gains `loop_seq` + guard and (at class A) HTTP envelopes.
- Brisar keeps: social I/O, porteiros, chips/CTA stamping, takeover UX, editor of record.
  Maquinista gains: tenant agents, agent↔agent conversations with guard, dashboard surfaces.
- Hermes keeps its session model; maquinista tasks are external conversations with a handle, while
  the tasks themselves live in Linear — the maquinista holds conversations and execution claims,
  never a backlog. Hermes-side artifacts are small and standard: an MCP shim (env-configured, no secrets in
  transcripts) and a webhook receiver behind the existing Hermes gateway.
- Cutover is invisible by measurement, not by hope: identity, address, history, effects, timing
  and failure each have an invariant and a gate (text parity, delivery 100%, p95 vs legacy,
  mid-conversation flip, timed rollback). The legacy pane survives as the permanent plan B.
- Non-goals: no chip/CTA semantics in the maquinista envelope; no social channel drivers here;
  no schema contract for external clients (gateway HTTP/MCP only); Hermes never a hard dependency of
  maquinista routes. **Gateway stays logic-free (decided 01/12):** transport + authn/authz + audit
  only — no pipeline orchestration, no brain retries, no tenant rules; every decision lives in the
  maquinista or in the client.

## References

- ADR-0011 (OpenBot ×2 benchmark — protocol citizens, event log, governed gateway,
  "a notification is never the record"); ADR-0012 (laze benchmark — web channels, agent
  members, loop guard 12, artifacts, token+CLI onboarding); ADR-0010 (sandbox provider seam);
  ADR-0005 (VERDICT + needs_human); ADR-0001 (runners; dsh job-style class); ADR-0008
  (turn-end completion contract).
- `internal/a2a/a2a.go`, `arch/messaging.md`, migration 018 (inbox idempotency, conversations,
  mentions), `references/sandbox-firecracker-p3.md` (boot 747 ms, vsock 5001, CONNECT/OK).
- Brisar: `brisar-agent-editor` skill (single-pass brain without tools — owner decision
  12/11; chip ladder; takeover), published-editor snapshot doctrine.
- Hermes: gateway/webhook already connected (inbound triggers today — gains the maquinista
  webhook receiver + `mcp-maquinista` shim); `maquinista-ops` (outside-operation pattern,
  now the fallback path), `tailscale-house-ssh` (house SSH identity), Telegram topic delivery.
- Dashboard read routes (`internal/dashboard/web/src/app/api/*` — inbox, conversations, jobs,
  stream; born in the volta era): existing proof that HTTP-over-records works inside the
  binary; the gateway generalizes the pattern with per-client token auth.
- Visual companion: "Brisar × maquinista — proposta de integração" PDF **v4** (12 pages, diagrams
  D1 chasm, D2 target architecture, D3 agent↔agent sequence with loop guard, D4 microVM placement,
  D5 Hermes↔maquinista doors with poll v1 / webhook P4, plus the M0–M4 cutover ladder), §9 =
  migration/cutover, §12 = the ten approved decisions (02/12 adds D6 — tasks in Linear, intake by
  polling, no task manager), delivered via Telegram 01/12/2026.
