# ADR-0015: Hermes as the first external client — HTTP gateway + `mqn_` tokens, MCP tools, completion webhooks

- **Status:** Accepted — Part 2 revised 01/12/2026 (lead = Option B + MCP, webhooks as the other direction); **split out of ADR-0013 on 02/12/2026**.
- **Date:** 2026-12-01 (split 2026-12-02)
- **Deciders:** repo owner
- **Scope:** the external-client surface of the maquinista for Hermes (and, by construction, any client of that class): HTTP gateway with per-client `mqn_` tokens, MCP tool wrappers over it, completion webhooks maquinista→Hermes, CLI/SSH as fallback, peer mode reserved. NOT in scope: Brisar's path as an agent (ADR-0014) and any business logic inside the gateway.
- **Type:** integration decision (ADR-0011/0012 lineage) — **part 2 of 2 of ADR-0013**; visual companion is the same PDF (v5, diagrams D1–D6), §12 = the ten decisions.
- **Amended:** 2026-12-06 — the gateway gains dashboard read/act endpoints (thin wrappers, `mqn_` scopes `dashboard:read` / `dashboard:act`) per [ADR-0019](0019-monorepo-vertical-slices.md); the k8s router becomes its first UI-facing client per [ADR-0020](0020-edge-delivery-topology.md). The transport-only law is unchanged: any route needing business logic moves into the agent core, never into the gateway
- **Contract (normative, not copied):** the **ten protocol decisions**, the turn policy and the "tasks live in Linear" rule live in [ADR-0013](0013-external-clients-brisar-agents-hermes-client.md) §Decisions and bind this ADR.
- **Depends on:** ADR-0014's phases for anything crossing the agent path (P1 conveyor, P2 envelope + `tenant_id`, P3 isolation); the gateway itself is **not** gated by the sandbox — poll v1 can start earlier, and the signed webhook receiver lands at P4 with the web channels (decision 2).
- **Context:** [ADR-0013](0013-external-clients-brisar-agents-hermes-client.md) §Context (the chasm, the two clients) stays the shared background.

## Hermes as an external client (offload + tracking)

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
(b) at class A the gateway speaks **MCP streamable natively on the same port** and the shim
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
