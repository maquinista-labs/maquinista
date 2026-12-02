# ADR-0013: External clients of the maquinista — Brisar agents inside the chassis (bridge-first, protocol citizen later) and Hermes as the first external client (HTTP gateway + MCP client as the lead, completion webhooks in both directions, CLI/SSH as fallback, peer mode reserved)

- **Status:** Accepted — Part 1 (Brisar — B1-first) decided with Otavio 01/12/2026; Part 2 revised later the same day: **lead = Option B (HTTP gateway + per-client `mqn_` tokens) consumed by Hermes through MCP tools, with completion webhooks maquinista→Hermes as a first-class half of the plan** (supersedes the earlier "CLI now, gateway at classe A" staging). **Ten decisions approved by Otavio 01–02/12/2026** (recorded under "Decisions" below; the visual PDF's §12 mirrors them — the ninth is the per-tenant migration/cutover, §9 of the PDF; the tenth is tasks-in-Linear, §4): turn-taking (mention in channel, single responder in task); Hermes v1 = poll, push at P4; NIC-less guest ⇒ text-only brain with side effects in Brisar; `tenant_id` + per-turn cost from P2; P3 gate — unisolated brain only for internal tenants until the sandbox lands; artifact pointer at P2, full R2 pipeline at P5a; three typed guard triggers; gateway with zero business logic; migration as a per-tenant switch (M0–M4) with a mirror before the flip and one-command rollback. **Tenth decision (02/12/2026): tasks live in Linear — agents create/move issues through their own skills (`linear-brisar`, `maquinista-ops`), maquinista's EXISTING intake bridge polls and claims them (ADR-0005/0006); the maquinista gains no task manager, no board and no task API — `kind='task'` conversations become the thread of the card, with `meta.ticket_issue_id`.**
- **Date:** 2026-12-01
- **Deciders:** Otavio
- **Scope:** external client surface of the maquinista (registry, inbox/outbox contract, transports: HTTP gateway with per-client tokens as the lead, MCP tool wrapper over it, completion webhooks maquinista→client, CLI/SSH as fallback), Brisar multi-tenant social agents as maquinista agents, Hermes (house agent runtime) as an offload/tracking client; UI extensions per the laze benchmark (ADR-0012); NOT in scope: porting Brisar's brain or guardrails into maquinista, migrating Brisar's social I/O
- **Type:** integration decision (ADR-0011/0012 lineage); visual companion PDF delivered in Telegram 01/12/2026 ("Brisar × maquinista — proposta de integração", 9 pages, diagrams D1–D5); PDF v2 same day reflects the Part-2 revision (B+MCP lead, bidirectional webhooks); **v4 (12 pages) adds §9 migration/cutover with the M0–M4 ladder, §12 grows to nine decisions**; **v5 (13 pages, 02/12) adds §4 "tasks live in Linear" with diagram D6 — ten decisions, and the maquinista explicitly gains no task manager**; **rev5 in-tree (02/12): phases are executed validate-first — P0 becomes a gate over six truths with evidence in `docs/run-logs/` (no build; the three-trigger guard moves to P2, where it is built)**

## Context

Otavio asked (01/12, Telegram): *assuming we implement the microVM/UI-extensions solution with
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

## Part 1 — Brisar as a maquinista agent

### Classes of integration (and the call)

| Classe | O que é | Esforço | Veredito |
|---|---|---|---|
| **A — protocol endpoint** | brain as an HTTP service speaking the A2A/AG-UI envelope inside the microVM; maquinista gains a dispatcher of agents-HTTP (Bot = endpoint, the OpenBot lesson) | 5–8 d | **ALVO FINAL (P5+)** |
| **B1 — transcript-compat bridge shim** | `brisar-bridge` CLI inside the sandbox: receives the turn, calls the brain, writes a **synthetic transcript.jsonl** + thin `TranscriptSource`; monitor/relay/dashboard untouched | 2–3 d | **COMEÇAR AQUI (P0/P1)** |
| **B2 — push-event runner** | non-interactive runner with an event stream (same class as dsh); extends `AgentRunner` | 3–5 d | **PLANO B do P0** |
| **C — relocate the brain** | port guardrails/chips/takeover into maquinista | >> 10 d | **REJEITADO** — two brains per tenant breaks Brisar's single-source law (published editor) |

Why B1 first: it is the only path that delivers the **complete** integration (conversations,
mentions agent↔agent, relay to Telegram topics, dashboard visibility, transcript audit) with a
single new binary and zero changes to the maquinista's existing conveyor. A stays the target —
at classe A the Brisar bridge becomes a protocol citizen and the shim retires into the transport
layer.

### Envelope v1 (A2A, Brisar mapping)

- `type=text | event | handoff | artifact`; `loop_seq` per conversation; `meta.route` for
  observability (never changes brain behavior); `meta.tenant_id` on **every** event;
  `meta.turn_policy=mention|single|pair` (see turn-taking below).
- Brisar brain reply → `type=text` in outbox → relay answers the origin channel
  (`in_reply_to`); takeover (`/fim`, marcado) ↔ **`handoff` ↔ ADR-0005 `needs_human`** — same
  event, three surfaces (TG topic, dashboard, Brisar console).
- Chips/CTA/links **stay OUT of the envelope** (house law: links never travel in brain text;
  Brisar's porteiros stamp them at the edge).
- **Turn-taking (decided 01/12):** channel (`kind='channel'`) wakes an agent only by explicit
  @mention — no mention, no wake, linear thread; task (`kind='task'`) has a **single responder**
  (the assignee) — other members observe and replies don't fan out; a direct A2A pair is counted
  ping-pong. The policy lives in the envelope (`turn_policy`) so every runner honors the same rule.
- **Loop guard — three typed triggers (decided 01/12; a bare counter doesn't cover the loop
  modes):** `counter` (pair seq ≥ `loop_max`, default 12, `MAQUINISTA_A2A_LOOP_MAX`),
  `no-mention` (agent-to-agent reply without a fresh mention / pair alternating with no human),
  `replay` (duplicate `external_msg_id` or repeated `in_reply_to` chain). Each trip emits a
  system event **naming the reason**, silences the pair, escalates handoff — port of the laze
  benchmark's guard into `internal/a2a` (explicitly requested by ADR-0012). Broadcast from the
  owner's fleet = `conversations kind='broadcast'`, one envelope, fanout by members.
- **Tenant & cost (from P2, decided 01/12):** every event carries `tenant_id`; projection
  `turn_cost(conversation_id, msg_id, usd, tokens_in, tokens_out)` attributes spend per turn;
  dashboard aggregates per tenant; the per-tenant cap lands at P5b. Without this there is no
  billing and no fleet brake.
- Idempotency at the door: `origin_channel='brisar'`, `external_msg_id=<tenant msg id>`.
  New version published → `type=event` recycles the agent's pane (persona change = new session;
  30 s brain cache in the bridge).

### Runner contract (B1)

- Registry: `runner_type='brisar-bridge'`, one agent per tenant persona (`agent_id` maps
  `account_id` ig/wa). CLI: `brisar-bridge --serve` reads the prompt from argv/stdin, calls the
  tenant brain (published snapshot via Brisar's API, 20-msg window), prints the reply, exit 0.
- `TranscriptSource` bridge writes synthetic system/user/assistant per turn — monitor and outbox
  extraction work unmodified.
- Sandbox: `MAQUINISTA_SANDBOX=firecracker|tmux` (ADR-0010 seam). Firecracker: guest with **NO
  NIC** — all egress via the **credential proxy on the host (vsock 5001)**, default-deny +
  allowlist (tenant LLM + Brisar API). **Tenant tokens are never baked into the image** — read
  from the proxy at boot. tmux fallback for P0.
- **Text-only brain (hard consequence of the NIC-less guest — decided 01/12):** inside the guest
  the brain performs **no side effect** — no DM send, no button press, no publish. Effects stay in
  Brisar, executed by Brisar's own infra from the text + `meta.route`. That boundary is what makes
  the isolation real: if the brain needed the network to act, default-deny would break it; since
  it only produces text, the allowlist stays minimal (tenant LLM + snapshot read).
- Secrets doctrine (ADR-0011): the gateway resolves, decides against policy, audits the
  *request* not the value; secrets never enter the transcript.

### UI extensions (laze shape, ADR-0012)

`kind='channel'` + `channel_members` (agent members with durable context), SSE into the
dashboard, Brisar console gets its tenant filtered view; artifacts: **P2 ships the pointer**
(`type='artifact'` with `name`/`sha256`/`url`; dashboard link-preview) — the full pipeline
(upload to R2 through Brisar's existing boto3 seam, preview card, managed SHA-256 manifest) is
**P5a** (decided 01/12: pointer ≠ pipeline); Vault policies per agent; onboarding token+CLI per
tenant — the same lzl_-style onboarding ADR-0012 receipts showed.

### Phases (approved 01/12 — mirrors PDF §8; supersedes the earlier draft numbering; **rev5 02/12 reads them validate-first**)

**How a phase is executed (validate-first — rule added 02/12/2026).** A phase in this ADR is a
**gate over truths**, not a build list. Running a phase means walking its checklist against what
already runs and recording evidence; code is written **only for the gap**, and only up to the
phase's budget — if the gap is bigger than the budget, the phase is re-planned, never silently
grown. A phase is done when its rows are green *with evidence*, not when code merged. When the
phase is **already running live** — as this one is, in the Telegram topic *Maquinista revamp*,
with run-logs in `docs/run-logs/` (`2026-11-30-sandbox-p0.md` and `2026-12-01-sandbox-p3.md` are
the model: probe, verdict, stop-if-red) — the job is to **collect the evidence and close the
rows**, not to re-implement the path. The one build always allowed inside a gate:
**instrumentation that makes a truth observable.**

- **P0 — premise gate (validation only, no build; ~½ day of walking, revised 02/12):** the A2A
  path already exists in the tree (`internal/relay` fanout + mention parsing, `internal/a2a`,
  `agent_inbox`/`agent_outbox`, dashboard reads `agent_outbox` directly). P0 writes **no feature**:
  it runs the rehearsal **in the live topic** and closes the six rows below; verdict + evidence go
  to `docs/run-logs/<date>-p0-a2a-premise.md`, linked from here. Guard fires are **not** a P0
  row: the three-trigger guard is built at P2 and does not exist yet — P0 validates only what it
  claims.

| # | Truth that must exist | Where it is observed | If red |
|---|----------------------|----------------------|--------|
| 1 | two agents hold **one conversation**, ≥ 6 turns, with no hand-written DB row | the topic + `conversations`/`agent_inbox` | not a rehearsal — small patch to the path and re-run; never build a fixture |
| 2 | every turn shows **who spoke** and under which turn policy | dashboard + transcript | attribution is P1/P2 input, not a P0 patch |
| 3 | every turn reaches `agent_outbox` and the channel, 100 % delivered, no duplicate | `agent_outbox` + `channel_deliveries` | the conveyor is not real — first gap of P1 |
| 4 | per-turn latency measured (p50/p95) in the run-log | run-log CSV, same shape as the sandbox bench | instrument it — the allowed build |
| 5 | the **single-pass-brain premise** is confirmed or falsified, naming the turn where context/memory broke | run-log notes | feeds P1/P2 scope: what the brain actually needs |
| 6 | the rehearsal is **re-runnable from the topic in one step**, no manual SQL | the topic's own commands | it is a demo, not a gate — record it as such and stop |

P0 exits when the six rows carry a verdict. A red row that needs more than a patch means the
premise fails and the phase order is re-planned — that is what a gate is for.

- **P1 — bridge runner (2–3 d):** `brisar-bridge` + `BridgeRunner` + `TranscriptSource`; real
  Brisar agents in Telegram/dashboard; tmux fallback.
- **P2 — envelope + guard + budget (1–2 d, parallel to P1):** envelope v1 with typed renderer;
  three-trigger guard + system event + handoff; `tenant_id` + `turn_cost`; artifact pointer;
  turn-taking policy in the envelope.
- **P3 — brain microVM (GATE, 2–3 d):** guest image + vsock credential proxy + allowlist;
  text-only brain (effects in Brisar). **Gate (decided 01/12):** until the P3 sandbox worktree
  lands, the unisolated brain (tmux) runs **internal tenants only** — external tenants wait for
  the microVM.
- **P4 — web channels + webhook (3–4 d):** web dispatcher + SSE + Slack-shaped chat +
  memberships; Hermes webhook receiver (signed push) — **only now**, with the channel, not in v1.
- **P4.5 — per-tenant cutover (M0–M4, 2–3 d):** mirror → internal dual-run → external canary →
  flip by binding → decommission the pane after 7 clean days. Gates: text parity ≥ 95%,
  delivery 100%, p95 ≤ legacy + 1 s, rollback < 5 min. See *Migration* below.
- **P5a — full artifacts (1–2 d):** R2 upload + preview + managed SHA-256; pointer mode ends.
- **P5b — vault/scopes/cap (1–2 d):** per-agent scopes naming the rule on refusal; per-tenant
  cap; proxy audit (request, never value).
- **P5c — onboarding + classe A (3–5 d):** `mqn_` onboarding CLI for Brisar tenants;
  bridge `--http` mode (agents-HTTP dispatcher).

## Migration — when an agent actually moves (M0–M4)

The cutover is **not a date in the plan, it is a per-tenant switch** — and it only unlocks when
four doors are true. Until then every Brisar agent stays in its tmux pane. Answer to "is this
part of the plan?": it wasn't explicit in v3; it is now (phase P4.5, decision 9).

| Door | Truth that must exist | Phase | If missing |
|------|----------------------|-------|------------|
| Conveyor | turn enters `agent_inbox`, leaves `agent_outbox`, brain called by `brisar-bridge`, synthetic transcript published | P1 | the agent goes mute |
| Decide/act boundary | DM, chips, stamp, buttons, publishing run in the **Brisar process** from the returned text; nothing inside the brain | P1 (Brisar refactor) | a brain in a NIC-less guest cannot act; the reply lands without its effect |
| Observability | `tenant_id` + `turn_cost` per turn, guard visible on the dashboard | P2 | blind cutover: no cost, error or loop per tenant |
| Isolation | Firecracker guest + credential proxy + allowlist, with a network-cut rehearsal | P3 | decision 5: external tenant cannot move; the rehearsal is what proves the brain is text-only |

Door two is the underestimated one — it is not infra, it is a Brisar refactor. While the brain
needs a socket to answer, moving it into an egress-denied guest breaks the service.

**The ladder.** Each rung carries one proof before the next:

- **M0 — mirror (shadow).** The same stimulus hits both paths: the legacy pane answers *and
  delivers*; the new path runs the whole turn and delivers nothing (ghost text). Nothing changes
  for the lead by construction. Evidence: 30–50 replayed real turns, normalised text diff,
  latency, cost.
- **M1 — internal dual-run.** One internal tenant answers from the new path; the legacy pane
  stays warm in standby. Catches what the mirror cannot: stuck queue, retry, lost NOTIFY.
- **M2 — external canary.** **One** external tenant, chosen by Adriana (not the vó first), 48 h
  under the gates. First moment a real lead receives a guest-produced reply.
- **M3 — flip by tenant.** The switch is a binding line
  (`MAQUINISTA_ROUTE_<tenant>=maquinista|legacy`), not a deploy. Rollback = change the word,
  reload the binding: target < 5 min, rehearsed and timed before M2.
- **M4 — decommission the pane.** After 7 days with no fallback fired, that tenant's pane becomes
  debug only (same `brisar-bridge`, `tmux` backend). The old path is never deleted — it is the
  house's permanent plan B.

**Gates (invisible is measured, not believed):**

| Proof | How | Pass only if |
|-------|-----|--------------|
| Text parity | 50 real turns replayed on both paths, normalised diff | ≥ 95% identical; the rest explained by temperature, never by missing context |
| Delivery | `agent_outbox` rows vs channel ACK over 48 h | 100%, zero dropped, zero duplicated (idempotency on `origin_channel` + `external_msg_id`) |
| Latency | p95 of the full turn (inbox → ACK) vs legacy at the same hour | ≤ legacy + 1 s |
| Context | 10-turn thread that **crosses** the cutover mid-conversation | zero context loss (history comes from Brisar each turn, never from the guest) |
| Economy | cost per turn + guard fires | inside the tenant cap; guard fires only in tests, never in the canary |
| Rollback | timed rehearsal back to legacy | < 5 min, one command, no deploy, no message stuck in the queue |

**Six invariants of invisibility.** Identity (same account, same `agent_id`, same published
persona — the guest reads the editor snapshot, there is no second copy). Address (same @, same
channel). History (brain is stateless; history arrives per call; no guest-local memory to
migrate — that is why the flip can happen mid-conversation). Effects (Brisar still sends; equal
text + equal `meta.route` = equal experience). Timing (relay already delivers at turn end; no
new streaming). Failure (every path has a way back — bridge down ⇒ pane takes over, proxy denies
⇒ refusal names the rule, guest won't boot ⇒ queue holds via `SKIP LOCKED` + retry; nothing is
lost because the record is the table, never the notification).

**When not to cut over.** Tenant with a flow mid-review in the editor (freeze until published —
a moving snapshot hides copy regressions behind a runtime change); campaign week / tenant peak
(canary runs in a warm window); P3 sandbox not landed (external tenant stays put — decision 5;
internal may run M1 on `tmux`). Dual-run doubles that tenant's cost for the canary window — it is
migration budget with an end date, kept as a separate cap line so it doesn't pollute the P2
economy metric.

## Part 2 — Hermes as an external client (offload + tracking)

Two roles exist and must not be confused:

- **Client (offload):** Hermes dispatches a task and watches it. The accepted default.
- **Peer (participant):** Hermes joins agent↔agent conversations as a registered agent.
  Reserved for when product asks for it (see option C).

The task record is **the Linear issue**, not the conversation (revised 02/12/2026 — decision 10):
the card is the source of truth for intent and state, and it is created by whoever wants the work
done — a human in the Linear UI, a Brisar agent, Hermes, or a maquinista agent — through the
ordinary ticket-system skill (`linear-brisar` for team BRI, `maquinista-ops` for team MAQ, label
`pipeline`, state `Todo`). Maquinista does **not** grow a task manager, a board, or a task API: its
**existing intake bridge** (ADR-0005/0006: 60 s poll, atomic claim via `ticket_issue_map`, `tasks`
row = execution record) is the whole integration — the same polling pattern already used with the
Archgentic integration. `conversations kind='task'` is the **thread of the card**, carrying
`meta.ticket_issue_id`; `conversation_id` is still the handle Hermes keeps for events, and the sync
loop remains the single writer of the card state (agents and clients never move a column mid-turn).
A completion webhook is a notification, never the record (ADR-0011 doctrine). **v1 tracks by poll**
(`GET events` + the card's state in Linear); the signed webhook receiver is **P4**, built together
with the web channels (decided 01/12 — no receiver before the channel). If native task management
ever comes back to the table, it lands as another `TicketProvider` behind the ADR-0006 seam — a
later conversion, not part of this plan.

### Option B — HTTP gateway + per-client tokens, consumed via MCP (LEAD — accepted)

Maquinista exposes a thin HTTP gateway: `POST /inbox`, `GET /conversations/{id}/events`,
`POST /a2a/ask` (AskAgent), `POST /webhooks` (callback registration); `mqn_<token>` per client
with scopes (`inbox:write`, `events:read`, `ask:run`, `webhooks:manage`) — laze-style
onboarding. The dashboard's read routes (`/api/inbox`, `/api/conversations/[id]`, `/api/jobs`,
`/api/stream` — born in the volta era, see References) already prove the HTTP-over-records
pattern; the gateway generalizes it with token auth instead of cookie sessions.

Hermes consumes the gateway **through MCP**: a thin MCP server (`mcp-maquinista`) whose tools
are 1:1 wrappers over the gateway endpoints — `mq_ask_agent`, conversation read/append and
`GET events`; **task creation is deliberately not a tool** (revised 02/12 — decision 10): the
client's own ticket-system skill writes the Linear card, and the intake bridge picks it up.
`MAQUINISTA_URL` + `MAQUINISTA_TOKEN` come from env/config and are never
printed into transcripts. Two shapes: (a) **stdio shim** on the Hermes host translating tool
calls → HTTPS calls (maquinista stays protocol-pure — REST is the contract, MCP is a skin);
(b) at classe A the gateway speaks **MCP streamable natively on the same port** and the shim
retires. Start with (a); (b) is an evolution, not a rewrite — the tool schemas survive the
move, and the same tools later serve any other house MCP client.

- **Pros:** protocol citizenship (ADR-0011); works from any network; per-client authn/authz
  and audit at the door; the same port serves the future agents-HTTP dispatcher (classe A) —
  one investment, two consumers; MCP gives Hermes **typed tools** instead of shell
  conventions (no skill drift, no CLI binary dependency); natural home for the completion
  webhook.
- **Cons:** a new always-on surface to run and protect (TLS, token rotation, rate limits);
  the MCP shim is one more small binary to keep; discipline required to keep it thin so it
  doesn't become a second platform.

### Webhooks — the other direction (maquinista → Hermes), at P4 — v1 is poll

v1 ships **poll** (`GET /conversations/{id}/events` + the card's state in Linear); the push receiver lands at
**P4** together with the web channels (decided 01/12). Callbacks remain a first-class
deliverable, not an afterthought:

- **What fires:** on turn-end (ADR-0008 contract) the gateway POSTs a signed event to the
  client's registered webhook — `conversation_id`, `status`, `loop_seq`, pointer to the
  transcript tail. Completion, `handoff`/`needs_human`, and loop-guard trips all notify.
- **Who receives:** Hermes' webhook gateway (already connected for inbound triggers) gains a
  receiver route that validates the HMAC signature (derived from the same client token),
  resolves the client, and delivers into the originating topic/thread.
- **Semantics:** at-least-once delivery + idempotency key (`conversation_id` + `event_seq`);
  retries with backoff; dead-letter after N attempts.
- **The law (ADR-0011):** a webhook is a **notification, never the record** — if a callback
  is lost, Hermes reconciles with `GET /conversations/{id}/events`. Poll is the fallback;
  webhook is the accelerator.

### Option A — CLI `mqn` over house SSH/Tailscale (fallback/debug)

Hermes shells out (`mqn task new|ls|show <id>`); the `maquinista-ops` skill already uses this
pattern from the outside.

- **Pros:** contract = CLI flags, not schema; auth = house SSH identity
  (tailscale-house-ssh); zero new services; works today.
- **Cons:** polling only — no push; the binary must exist wherever Hermes runs (or every call
  pays an ssh hop to barceloneta); sync `AskAgent` over SSH is awkward for long waits; exit
  codes as the error protocol. **Kept as the fallback path** (gateway down, local debug), not
  the lead.

### Option C — Hermes as a registered maquinista agent (`runner_type='hermes'` + bridge)

Invert the direction: a small resident bridge on the Hermes host consumes Hermes-agent mentions
and executes them inside the Hermes runtime; replies flow through outbox → relay like anyone.

- **Pros:** ONE mechanism for every client (human, Brisar, Hermes); the conversation container,
  loop guard, and transcript audit come free; Hermes gains a durable task trail; symmetric with
  the Brisar design (both are bridge runners).
- **Cons:** Hermes is an agent *platform*, not a worker — role blur (who orchestrates whom);
  needs a resident bridge process; Hermes availability becomes a routing dependency for tasks
  assigned to it; heavier for fire-and-forget offload than a CLI call.

### Option D — direct Postgres client (debug only)

- **Pros:** zero new surface; `NOTIFY` works natively.
- **Cons:** schema-as-contract (unstable); production credentials on the client; no per-client
  authz. **Not acceptable as a stable integration path** — ops/debug with read-only creds only.

### Recommendation (revised 01/12/2026 — B + MCP is the lead; push at P4, decided)

1. **Now (lead, v1):** build the thin gateway (Option B) + the `mcp-maquinista` MCP shim.
   Delivery v1 is **poll-first**: offload through the client's Linear skill (card in `Todo` with
   label `pipeline`; intake claims it within 60 s), tracking via the `conversation_id` handle
   (`GET /events` + the card's state). The signed completion webhook
   (maquinista→Hermes) is the accelerator and lands at **P4**, with the web channels — not before.
2. **At classe A (P5c):** the gateway lands the agents-HTTP dispatcher (Brisar classe A) and
   optionally speaks MCP streamable natively; the shim retires into the transport layer —
   tool schemas unchanged, `conversation_id` handle unchanged.
3. **Option A (CLI)** stays alive as fallback/debug.
4. **Option C (peer)** only when Hermes should participate in agent conversations as a peer;
   keep it out of the fire-and-forget path. **Option D** never as a stable path.

## Decisions (approved by Otavio 01–02/12/2026 — mirrors PDF §12)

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
  `internal/a2a` gains `loop_seq` + guard and (at classe A) HTTP envelopes.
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
