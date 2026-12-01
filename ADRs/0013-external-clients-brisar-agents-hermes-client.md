# ADR-0013: External clients of the maquinista — Brisar agents inside the chassis (bridge-first, protocol citizen later) and Hermes as the first external client (CLI today, HTTP gateway at classe A, peer mode reserved)

- **Status:** Accepted for Part 1 (Brisar — B1-first decided in conversation with Otavio, 01/12/2026); Proposed for Part 2 (Hermes — options presented, staged recommendation pending pick)
- **Date:** 2026-12-01
- **Deciders:** Otavio
- **Scope:** external client surface of the maquinista (registry, inbox/outbox contract, transports: CLI/SSH, HTTP gateway, webhooks), Brisar multi-tenant social agents as maquinista agents, Hermes (house agent runtime) as an offload/tracking client; UI extensions per the laze benchmark (ADR-0012); NOT in scope: porting Brisar's brain or guardrails into maquinista, migrating Brisar's social I/O
- **Type:** integration decision (ADR-0011/0012 lineage); visual companion PDF delivered in Telegram 01/12/2026 ("Brisar × maquinista — proposta de integração", 9 pages, diagrams D1–D5)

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
  observability (never changes brain behavior).
- Brisar brain reply → `type=text` in outbox → relay answers the origin channel
  (`in_reply_to`); takeover (`/fim`, marcado) ↔ **`handoff` ↔ ADR-0005 `needs_human`** — same
  event, three surfaces (TG topic, dashboard, Brisar console).
- Chips/CTA/links **stay OUT of the envelope** (house law: links never travel in brain text;
  Brisar's porteiros stamp them at the edge).
- **Loop guard: seq ≥ 12 silences the pair, emits a system event, escalates handoff** — port of
  the laze benchmark's guard into `internal/a2a` (explicitly requested by ADR-0012). Broadcast
  from the owner's fleet = `conversations kind='broadcast'`, one envelope, fanout by members.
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
- Secrets doctrine (ADR-0011): the gateway resolves, decides against policy, audits the
  *request* not the value; secrets never enter the transcript.

### UI extensions (laze shape, ADR-0012)

`kind='channel'` + `channel_members` (agent members with durable context), SSE into the
dashboard, Brisar console gets its tenant filtered view; artifacts via Cloudflare/R2 (SHA-256
manifest); Vault policies per agent; onboarding token+CLI per tenant — the same lzl_-style
onboarding ADR-0012 receipts showed.

### Phases

- **P0 (2–3 d):** runner + bridge + registry + transcript shim, tmux sandbox, tenant on CLI.
- **P1 (2 d):** Firecracker guest SEM NIC + credential proxy allowlist ( Brisar API + tenant LLM).
- **P2 (1 d):** handoff ↔ `needs_human` event + takeover in dashboard.
- **P3 (1–2 d):** loop guard seq≤12 in `internal/a2a` + system event + handoff escalation.
- **P4 (2 d):** web channel (dashboard) + Brisar console supervision view; broadcasts.
- **P5+ (5–8 d):** classe A — agents-HTTP dispatcher; bridge becomes transport.

## Part 2 — Hermes as an external client (offload + tracking)

Two roles exist and must not be confused:

- **Client (offload):** Hermes dispatches a task and watches it. Recommended default.
- **Peer (participant):** Hermes joins agent↔agent conversations as a registered agent.
  Reserved for when product asks for it (see option C).

The task record is **the conversation itself** (`kind='task'`): `conversation_id` is the
handle Hermes keeps; tracking reads that conversation's events. A completion webhook is a
notification, never the record (ADR-0011 doctrine).

### Option A — CLI `mqn` over house SSH/Tailscale (recommended now)

Hermes shells out (`mqn task new|ls|show <id>`) — thin wrapper over the inbox/outbox, same
pattern the `maquinista-ops` skill already uses from the outside.

- **Pros:** the contract is the CLI surface (flags), not the schema; auth = house SSH identity
  (tailscale-house-ssh); zero new services; days of work; matches laze's token+CLI onboarding
  shape; a Hermes skill can wrap it immediately.
- **Cons:** the binary must exist wherever Hermes runs (or every call pays an ssh hop to
  barceloneta); sync `AskAgent` over SSH is awkward for long waits; progress = polling; exit
  codes as the error protocol.

### Option B — thin HTTP gateway with per-client tokens (recommended at classe A)

Maquinista exposes `POST /inbox`, `GET /conversations/{id}/events`, `POST /a2a/ask`, callback
webhook registration; `mqn_<token>` per client with scopes (laze-style).

- **Pros:** protocol citizenship (ADR-0011); works from any network; per-client authn/authz and
  audit at the door; the same port serves the future agents-HTTP dispatcher (classe A) — one
  investment, two consumers; natural home for the completion webhook.
- **Cons:** a new always-on surface to run and protect (TLS, token rotation, rate limits);
  largest up-front effort; discipline required to keep it thin so it doesn't become a second
  platform.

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

### Recommendation (staged)

1. **Now:** Option A (CLI `mqn` + SSH) — offload and tracking work end-to-end in days; the
   `maquinista-ops` skill already documents the outside-request pattern.
2. **At classe A (P5+):** Option B — the gateway lands with the agents-HTTP dispatcher; Hermes
   switches transport without changing its task model (conversation_id handle unchanged).
3. **Peer mode (option C):** only when Hermes should participate in agent conversations as a
   peer; keep it out of the fire-and-forget path.
4. **Completion webhooks** compose with A/B for proactive tracking (Hermes gateway already
   connected); the notification is never the record.

## Consequences

- Maquinista becomes the conversation substrate for house agents (Brisar tenant agents now,
  Hermes tasks next) without owning their brains — the single-brain-per-tenant law holds.
- The `TranscriptSource` seam and the sandbox provider seam (ADR-0010) absorb the new runners;
  `internal/a2a` gains `loop_seq` + guard and (at classe A) HTTP envelopes.
- Brisar keeps: social I/O, porteiros, chips/CTA stamping, takeover UX, editor of record.
  Maquinista gains: tenant agents, agent↔agent conversations with guard, dashboard surfaces.
- Hermes keeps its session model; maquinista tasks are external conversations with a handle.
- Non-goals: no chip/CTA semantics in the maquinista envelope; no social channel drivers here;
  no schema contract for external clients (CLI/HTTP only); Hermes never a hard dependency of
  maquinista routes.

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
- Hermes: gateway/webhook connected; `maquinista-ops` (outside-operation pattern),
  `tailscale-house-ssh` (house SSH identity), Telegram topic delivery.
- Visual companion: "Brisar × maquinista — proposta de integração" PDF (9 pages, diagrams
  D1 chasm, D2 target architecture, D3 agent↔agent sequence with loop guard, D4 microVM
  placement, D5 Hermes↔maquinista doors), delivered via Telegram 01/12/2026.
