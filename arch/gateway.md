# External-Client Gateway (ADR-0015 v1)

The gateway is the external-client surface of the maquinista: HTTP in,
conveyor out. Hermes (the first client, via the `mcp-maquinista` shim)
and any client of that class offload work through it and track results
by poll. The contract lives in ADR-0015 (+ADR-0013's ten decisions);
this file describes what ships in v1.

## The one law

**Transport + authn/authz + audit only** (ADR-0013 decision 8). The
gateway holds zero business logic: every endpoint is a thin wrapper over
the existing conveyor — `agent_inbox` / `agent_outbox` / `internal/a2a`.
No pipeline orchestration, no brain retries, no tenant rules. If an
endpoint starts making decisions, it has stopped being a gateway.

> **Dashboard API (MAQ-87, 2026-12-06):** per
> [ADR-0019](../ADRs/0019-monorepo-vertical-slices.md) the gateway carries
> dashboard read/act endpoints — thin wrappers, `mqn_` scopes
> `dashboard:read` / `dashboard:act` — and the k8s `maquinista-router`
> ([ADR-0020](../ADRs/0020-edge-delivery-topology.md)) is its first
> UI-facing client. The one law still binds: a dashboard route that needs
> business logic goes into the agent core behind an endpoint, never into
> the gateway. The old Next.js `/api/*` handlers are mirrored one-for-one;
> the router strips `/api`, so `/api/agents` becomes `GET /agents` here.
> The UI slice itself keeps no database client: its `/api/[...path]` route
> is a catch-all proxy to the router and Server Components fetch through the
> router too.

```
Hermes (MCP client)                         any HTTP client
      │ stdio (JSON-RPC)                          │ HTTPS + Bearer mqn_
      ▼                                           ▼
mcp-maquinista shim ──1:1 tool→endpoint──► internal/gateway  (authn, scopes, audit)
                                               │
                                               ▼
                                    agent_inbox / agent_outbox / a2a.AskAgent
                                               │
                                    (sidecar → agent → monitor → outbox, unchanged)
```

## Auth: `mqn_` tokens

- Per-client tokens, `mqn_<48 hex>`, minted by
  `maquinista gateway token add <name> [--scopes …|--all]`. The
  plaintext is shown once; `gateway_clients.token_hash` stores SHA-256
  hex only. Lookup is by hash equality (≥192 bits of entropy — no
  timing oracle needed).
- `Authorization: Bearer mqn_…`; unknown/revoked ⇒ 401, missing scope ⇒
  403, and HTTP status codes are the whole error protocol
  (`{"error": "…"}` bodies).
- Scopes: `inbox:write` (POST /inbox), `events:read` (conversation
  reads), `ask:run` (POST /a2a/ask), `webhooks:manage`, `decisions:write`
  (approve/reject/resume/cancel on a parked task), plus the dashboard
  surface's `dashboard:read` (GET) and `dashboard:act` (mutations), plus the
  task-card surface's dedicated `tasks:read` / `tasks:act` (MAQ-445; the
  routes accept either the task scope or its dashboard counterpart). The
  router's token carries only the two dashboard scopes; `/stream` accepts
  either `events:read` or `dashboard:read`. The scope set is re-read on
  every request — revoke takes effect immediately and fails closed.
- Secrets doctrine (ADR-0011): audit/resolve/policy the REQUEST, never
  the value. `gateway_audit.subject` carries client, endpoint, ids and
  status — never message text. Dashboard requests additionally carry the
  router-verified `identity` (MAQ-383); the router strips any browser-supplied
  header and HMAC-signs the session username with the shared identity secret,
  and the gateway records the identity only after verifying that signature
  (`MAQUINISTA_GATEWAY_IDENTITY_SECRET`). An unsigned header from a direct
  `mqn_` caller is ignored, not trusted. The shim keeps `MAQUINISTA_TOKEN` in
  the HTTP client only and never prints it.

## Surface (v1, poll-first)

| Endpoint | Scope | Talks to |
|----------|-------|----------|
| `POST /inbox` | `inbox:write` | `agent_inbox` (origin_channel=`gateway`, from_kind=`user`) |
| `GET /conversations/{id}[/events]` | `events:read` | `agent_inbox` + `agent_outbox` merged read |
| `POST /a2a/ask` | `ask:run` | `a2a.AskAgent` (synchronous, 1:1 wrapper) |
| `POST /decision` | `decisions:write` | `pipeline.ApplyDecision` → the same approve/reject/requeue arms the Telegram card and CLI use |
| `POST /webhooks`, `GET /webhooks`, `DELETE /webhooks/{id}` | `webhooks:manage` | `gateway_webhooks` registration only |
| `GET /stream` | `events:read` or `dashboard:read` | SSE multiplexer over pg NOTIFY (ready frame, channel frames, health tick, keepalive) |
| `GET /healthz` | — | unauthenticated |

### Dashboard surface (MAQ-87)

All routes are thin SELECT/UPDATE wrappers; `dashboard:read` for GETs and
`dashboard:act` for mutations. Every call writes one `gateway_audit` row.
`/dashboard/*` is an alias of the same paths.

| Method | Route | Former UI handler |
|--------|-------|-------------------|
| GET | `/health` | `/api/health` (pg pool + watchdog bounds) |
| GET/POST | `/agents` | list agents (paged `limit`/`cursor`, `state`/`role`/`q`/`task_status` filters, `seen_since` window; `q` matches handle/id/task ref) / spawn agent (optional `goal` binds the first pending dashboard inbox message) |
| GET | `/agents/check-handle`, `/agents/new-catalog` | spawn modal helpers |
| GET | `/agents/{id}` | agent detail |
| GET/POST | `/agents/{id}/inbox` | list / enqueue dashboard message |
| GET | `/agents/{id}/outbox`, `/agents/{id}/timeline` | conversation views |
| GET | `/agents/{id}/transcripts` | persisted transcript versions (ADR-0032; metadata only, bounded `limit`/`offset` paging) |
| GET | `/agents/{id}/transcripts/{tid}` | one captured runner session JSONL + metadata |
| POST | `/agents/{id}/interrupt`, `kill`, `respawn`, `rename`, `archive` | agent controls |
| DELETE | `/agents/{id}/delete` | hard delete |
| GET/POST | `/agents/{id}/workspaces` | list / create workspace |
| PATCH/DELETE | `/agents/{id}/workspaces/{wsId}` | activate / archive workspace |
| GET/POST | `/channels` | list / create web channels |
| GET | `/channels/{ref}` | channel detail by slug or id |
| GET | `/channels/{ref}/timeline` (alias `/messages`) | channel timeline (latest N per direction, fan-out rows collapsed by `message_id`) |
| POST | `/channels/{ref}/messages` (alias `/message`) | fan a message into member agent inboxes |
| POST | `/channels/{ref}/join`, `/leave` | operator membership |
| POST/DELETE | `/channels/{ref}/members[/{kind}/{memberId}]` | add / remove a member |
| GET | `/agents/{id}/sandbox` | VM panel (backend, instance state, overlay, egress) |
| GET | `/sandbox/disk` | overlay store summary + GC dry run |
| POST | `/sandbox/disk/gc` | surface the existing disk GC verb |
| GET | `/sandbox/egress` | egress audit tail |
| GET | `/inbox`, `/inbox/count` | external signal feed / badge count (shared predicate: scheduled+webhook rows in pending/processing/failed/dead; MAQ-474) |
| GET | `/conversations/{id}` | conversation items (also returns the events envelope) |
| GET | `/fleet` | fleet-pulse work-state counts (ADR-0029 D1) + `agent_mail_count` (agent_inbox pending+processing backlog, MAQ-474); no cost aggregates |
| GET | `/kpis` | legacy cost KPIs, kept one release after the OS-3 UI switch |
| GET | `/operator` | operator queue mirror (ADR-0017 OC-3) |
| GET | `/tasks/{id}` | task view, allowed operator verbs, decision log (MAQ-445) |
| POST | `/tasks/{id}/actions/{verb}` | shared guarded operator action executor (MAQ-445) |
| GET | `/agents/{id}/artifacts`, `/artifacts/{id}[/html]` | artifact store + inline sandboxed bundle (ADR-0012 S-1a) |
| GET/POST | `/jobs` | list / create scheduled job |
| PATCH/DELETE | `/jobs/{id}` | update / delete |
| PATCH | `/jobs/{id}/toggle`, `GET /jobs/{id}/executions` | job controls / history |
| POST | `/jobs/{id}/run` | queue now |
| GET/POST | `/soul-templates` | list / create soul template |

- **Fleet pulse (ADR-0029 D1).** `GET /fleet` returns only the five
  work-state counts the `/agents` top band needs — `running`,
  `needs_human`, `in_review`, `merge_queue`, `failed_24h` — computed in
  one SQL round trip from `agents`, `tasks`, `operator_cards`,
  `operator_queue_state` and the watchdog `task_context` ledger.
  `needs_human` reads the same `dashNeedsHumanSourceCTE`
  (`internal/gateway/dashboard_needs_human.go`) that `GET /operator`
  renders — one deduplicated union of parked tasks, open operator cards and
  active queue rows, so the tile count equals the page's row count. The
  watchdog subquery is backed by a partial `(created_at)` index
  (migration 070).
  Cost/token aggregates are gone from the fleet payload; the raw
  `agent_turn_costs` columns stay untouched in the DB. SSE
  `agent_status`/`task_events` events refresh the counts. The UI's In
  review / Merge queue tiles deep-link to `GET /agents?task_status=…`,
  which filters through `agents.task_id`.

- **Legacy `/kpis`.** The UI now reads `/fleet` (OS-3 / MAQ-458). `GET
  /kpis` still returns the old cost payload (`active_agents`,
  `tokens_today`, `cost_today_cents`, `cost_by_model`, …) for one release
  so external consumers are not cut off mid-deploy (ADR-0029
  Consequences); the legacy handler and route are deleted after that
  window.

- **`POST /inbox`** returns `202 {inbox_id, conversation_id, inserted}`.
  The `conversation_id` is the client's durable handle (find-or-create
  of an open `kind='external'` conversation with the agent as sole
  participant, or reuse of the explicit one). Idempotency: client-supplied
  `external_msg_id` is namespaced per client (`<client>:<id>`) into the
  mailbox's `UNIQUE (origin_channel, external_msg_id)` — replays
  collapse to `inserted:false`. Gateway rows flow through the ordinary
  sidecar path, and inboxecho mirrors them to the agent's Telegram
  topic exactly like dashboard rows.
- **`GET events`** is the v1 tracking loop (ADR-0015: v1 is poll; the
  signed push fires at P4 with the web channels). Pages are cursored by
  the row-value `(at, id)` — exact under timestamp collisions, no skips
  and no duplicates. The payload also carries the conversation's
  `turn_end_at` (agents.last_turn_end_at, ADR-0008 contract) so the
  client can distinguish "still typing" from "turn ended".
- **Decisions (MAQ-433).** `POST /decision` takes
  `{"task_id": "<id|prefix>", "verb": "approve|reject|resume|cancel",
  "reason": "optional", "decision": "head|reround"}` and returns the
  task's fresh status. It is a thin transport wrapper: the handler calls
  `pipeline.ApplyDecision`, which routes to the existing
  `ApproveRefWithOptions` (approve / another-round resume) and
  `db.RejectTask` (reject / terminal cancel) arms — no task-status write
  lives in the gateway. `approve` accepts the current head by default;
  `decision=reround` or `verb=resume` re-dispatches the implementor.
  Aliases `POST /decisions`, `POST /decision/{verb}` and
  `POST /tasks/{id}/{verb}` share the same handler. Every call is audited
  with task id, verb, previous status and new status (never the reason
  payload).
- **Tasks live in Linear, not in the gateway** (decision 10): there is
  deliberately no task-creation endpoint or MCP tool. The client's own
  ticket skill writes the card; the intake bridge claims it (ADR-0005/0006).

## Running it

- `maquinista gateway serve --addr :8901` (standalone), or inside the
  orchestrator daemon with `MAQUINISTA_GATEWAY_LISTEN=127.0.0.1:8901`
  in `.env`. **Opt-in, off by default** — a new always-on surface is
  started deliberately, not incidentally.
- `maquinista gateway token add|list|revoke` manages clients.
- TLS terminates in front (tunnel/tailscale), as for the dashboard.

## mcp-maquinista (the shim)

`make mcp-maquinista` builds the stdio MCP server for client hosts.
Hand-rolled JSON-RPC 2.0 over stdin/stdout — the server-side surface it
needs (`initialize`, `tools/list`, `tools/call`) is small and stable,
and the shim must stay a one-purpose binary. Tools are 1:1 endpoint
wrappers: `mq_ask_agent`, `mq_send_message`, `mq_conversation_get`,
`mq_conversation_events`, `mq_decide_task` (`mq_task_decision` alias).
Config: `MAQUINISTA_URL` + `MAQUINISTA_TOKEN`
from env, never flags (nothing sensitive in process listings). Tool
failures (gateway 4xx/5xx, network) surface as MCP `isError` results —
the model reads and reacts, the session lives. At classe A the gateway
may speak MCP streamable natively; the tool schemas survive that move
unchanged (ADR-0015 Option B shape (b)) — the shim retires, not the tools.

## Tables (migration 044)

- `gateway_clients` — name, token_hash, scopes, revoked_at, last_used_at.
- `gateway_audit` — one row per request decision (`client_id, action,
  subject, ok, error, ip, ua`); denials audited like successes.
- `gateway_webhooks` — callback registration only. Nothing consumes it
  until the P4 signed-push receiver lands (ADR-0015 §webhooks: v1 is
  poll, at-least-once push + idempotency keys arrive with the channels).

## Artifact hosting seam

`GET /hosted/{hosted_slug}` is the only unauthenticated data route and only
exists when `MAQUINISTA_ARTIFACT_HOSTING` is explicitly enabled. When off the
route is 404; the authenticated `GET /artifacts/{id}/html` viewer keeps
working. See [artifacts.md](artifacts.md).

## Non-goals

No business logic; no task management; no per-conversation ACLs (scope
granularity is the v1 authz; the first clients are house clients); no
push receiver (P4); no dashboard changes.

## Key files

| File | Role |
|------|------|
| `internal/gateway/server.go` | Router, Bearer auth middleware, scope re-check, audit writer |
| `internal/gateway/token.go` | Token mint/hash/verify, client CRUD for the CLI |
| `internal/gateway/handlers.go` | /inbox, /conversations/{id}[/events], /stream SSE, /a2a/ask, /webhooks |
| `internal/gateway/decisions.go` | /decision (approve/reject/resume/cancel), decisions:write scope + audit |
| `internal/gateway/dashboard*.go` | dashboard read/act surface (MAQ-87): agents, inbox/outbox/timeline, actions, workspaces, jobs, fleet pulse, VM/sandbox, artifacts (S-1a) |
| `cmd/maquinista/cmd_gateway.go` | `gateway serve` + `gateway token` verbs, in-daemon wiring |
| `internal/pipeline/decision.go` | Decision verbs routed into the existing ApproveRef / RejectTask transition arms |
| `cmd/mcp-maquinista/main.go` | Stdio MCP binary (env config) |
| `internal/mcpshim/mcp.go` | JSON-RPC layer + tool→endpoint mapping (testable core) |
| `internal/db/migrations/044_gateway_clients.sql` | gateway_clients / gateway_audit / gateway_webhooks |
