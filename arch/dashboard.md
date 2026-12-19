# Dashboard

> **MAQ-89 state (current):** the embedded serve path is decommissioned. The
> UI is the stateless `maquinista-ui` slice deployed on brisakube; the agent
> binary no longer contains `internal/dashboard`, `standalone.tgz`, the Go
> supervisor/proxy, or the Quick Tunnel manager. `maquinista dashboard` is
> gone; `maquinista start`/`stop`/`status`/`logs` cover the orchestrator only.
> See [ADR-0019](../ADRs/0019-monorepo-vertical-slices.md) /
> [ADR-0020](../ADRs/0020-edge-delivery-topology.md).

## Architecture

```
operator browser
      │  HTTPS (public hostname)
      ▼
brisakube ingress /api ─────────────────────────┐
      │ /                                         │
      ▼                                           ▼
maquinista-ui (Next.js)          maquinista-router (operator cookie)
      │ server-side /api fetch                 │ Bearer mqn_ (dashboard:read/act)
      └────────────────────────────────────────▼
                                    gateway -> Postgres
```

- **UI tier (fixed):** `maquinista-ui` Deployment + `maquinista-router`
  Service/Ingress on brisakube. The UI holds zero DB credentials; every data
  call goes through the router to the engine-side gateway.
- **Engine tier (movable):** orchestrator + gateway + Postgres stay together.
  The public URL is a hostname, so the engine can move without changing it.
- **Telegram `/dashboard`:** opens the configured public URL
  (`MAQUINISTA_DASHBOARD_URL`; aliases `MAQUINISTA_UI_URL`,
  `MAQUINISTA_DASHBOARD_PUBLIC_URL`). It never starts a local server or
  tunnel. `/dashboard_stop` and the "Stop Tunnel" menu action are removed.

`maquinista-ui/deploy/README.md` owns the build/rollout/gate procedure;
[router.md](router.md) owns the router edge.

## Key API routes

> Every route below is mirrored by a gateway endpoint (`dashboard:read` /
> `dashboard:act`). The router strips `/api`, so `/api/agents` → gateway
> `GET /agents`. Next.js route handlers are a catch-all proxy to the router
> (zero SQL, zero DSN); the gateway is the only database client on the UI path.

| Method | Route | What it does |
|--------|-------|--------------|
| GET | `/api/health` | Process + pool health, plus the freeze-watchdog bounds in force (`idle_ms` / `spawn_ms` / `respawn_cap`) shown on the agents page (MAQ-343) |
| GET | `/api/agents` | List agents with status |
| POST | `/api/agents` | Spawn new agent |
| GET | `/api/agents/:id` | Single agent detail |
| POST | `/api/agents/:id/inbox` | Send message to agent |
| GET | `/api/agents/:id/inbox` | List inbox rows (paginated) |
| GET | `/api/agents/:id/outbox` | List outbox rows (paginated) |
| GET | `/api/agents/:id/timeline` | Merged inbox+outbox conversation view |
| POST | `/api/agents/:id/interrupt` | Send interrupt control message |
| POST | `/api/agents/:id/kill` | Set `stop_requested=TRUE` |
| POST | `/api/agents/:id/respawn` | Clear `tmux_window`, trigger reconcile |
| POST | `/api/agents/:id/rename` | Set `agents.handle` |
| POST | `/api/agents/:id/archive` | Set `status='archived'` |
| DELETE | `/api/agents/:id/delete` | Hard delete agent row |
| GET/POST | `/api/agents/:id/workspaces` | List / create workspaces |
| GET | `/api/agents/:id/sandbox` | VM panel payload: backend, instance state, overlay, egress rules + audit tail (MAQ-58) |
| GET | `/api/sandbox/disk` | Overlay store summary + budget + GC dry-run candidates (MAQ-58) |
| POST | `/api/sandbox/disk/gc` | Surface the existing `maquinista sandbox disk gc` verb via `MAQUINISTA_BIN` (MAQ-58) |
| GET | `/api/sandbox/egress` | Recent `sandbox_egress_audit` rows, optional `?agent_id=` + `?limit=` (MAQ-58) |
| GET | `/api/operator` | Active human-action cards from the local `operator_queue_state` mirror, oldest first (ADR-0017 OC-3) |
| GET/POST | `/api/channels` | List / create web channels |
| GET | `/api/channels/:ref` | Channel detail by slug or id (members, joined state) |
| GET | `/api/channels/:ref/timeline` | Channel chat timeline (latest N per direction, rendered oldest-first) |
| POST | `/api/channels/:ref/messages` | Send a channel message into every member agent's inbox |
| POST | `/api/channels/:ref/join`, `/leave` | Add / remove the operator membership |
| POST/DELETE | `/api/channels/:ref/members[/:kind/:memberId]` | Add / remove an agent or user member |

## Web channels and DMs (ADR-0012 F-1 / F-2 / S-3a)

The dashboard ships the web chat surface: `/channels` is the directory +
create flow, `/channels/[slug]` is a shared room, and `/dms/[id]` promotes the
per-agent timeline into the same chat layout. The fifth bottom-nav tab opens
`/channels`.

Channel URLs resolve a `channels` row by `slug` (or id); membership comes from
`channel_members` (agents and the operator join explicitly; F-5 will replace
the single `operator` identity with real users). Messages remain the existing
`agent_inbox` / `agent_outbox` rows filtered by `channel_id` — no parallel
message table. The channel timeline selects the latest N rows per direction
and orders them oldest-first for rendering, so a busy room never freezes on
its first 200 messages. A channel post fans out to one inbox row per member
agent; the gateway returns a `message_id` (the `channel:` fan-out key) and
collapses those rows so one operator post renders one bubble. Inbox rows keep
`from_kind`/`from_id`, so an A2A message stamped into the channel is
attributed to its sending agent instead of looking like an operator post.

Web sends write `agent_inbox` with `origin_channel='dashboard'` and the channel
stamp; agent replies inherit `channel_id` from `in_reply_to` via
`mailbox.AppendOutbox`. Telegram topics stay on their own relay/dispatcher
path and are not `channels` rows. Dashboard DMs use the agent endpoints
directly and remain channel-less.

No new routing ladder tier is involved: channel membership is resolved by the
gateway when fanning a message out to member agents.

## Operator view — "what do I owe the machine" (ADR-0017 OC-3)

`/operator` is a read-only mirror page. The OC-2 watcher syncs Linear's
`operator`-labelled cards into `operator_queue_state`; the page reads that
table through the gateway and never calls the Linear API.

- **Rows** — `operator_label = TRUE AND active = TRUE AND closed_at IS NULL`,
  sorted by `queued_at` ascending (longest-waiting debt first).
- **Fields** — board ID (`issue_key`), title, Linear link, age from the queue
  anchor, and the last watcher-ledger event.
- **Empty state** — explicit **"no human action pending"**; an empty queue is
  success, not missing data.
- **Freshness** — the mirror table has no NOTIFY trigger, so the client polls
  while open (30 s) and a reload always reads the latest ledger.

## Sandbox / VM surface (MAQ-58, ADR-0010/0012 amendment)

The dashboard treats VM agents as first-class citizens **read-only**:

- **Backend badge** — `agents.runner_type='vm'` is the monitor's ownership
  marker for firecracker agents; every other value renders as tmux.
- **Instance state** is derived from the sandbox store, never guessed:
  `running` = live firecracker process referencing the run dir; `adopted` =
  VM alive but the agents row still parked; `hibernated` = FC snapshot
  artifacts without a live process; `stopped` = run dir without a process;
  `absent` = nothing on disk.
- **VM panel** (agent detail): instance id (`tmux_window` for VM rows), state,
  boot age, overlay image, egress allowlist, and the tail of
  `sandbox_egress_audit`. Fail-closed rows (`allowed=false`, the isolation
  proof) are highlighted and never filtered.
- **Sandbox card** (`/agents`): overlay totals vs display budget
  (`SANDBOX_MAX_VMS` × `SANDBOX_VM_DISK_MB`), GC dry-run candidates, and the
  global egress audit tail.
- **GC button** execs the existing verb — no new GC logic:
  `POST /api/sandbox/disk/gc` runs `maquinista sandbox disk gc --min-age <age>
  --yes` through `MAQUINISTA_BIN` on the engine host. Writes a
  `sandbox.disk.gc` dashboard_audit row.

No UI process connects to Postgres; the store is read stat-only and
`sandbox_egress_rules` / `sandbox_egress_audit` are gateway-backed reads.

## Public edge

The public path is the brisakube ingress hostname (interim sslip.io, MAQ-91
flips to `maquinista.brisadigital.com`). `maquinista-ui/deploy/ingress.yaml`
routes `/` to the UI and `/api/*` (plus `/healthz`, `/readyz`) to the router.
TLS is terminated at the edge; the UI/router deployments hold no database
credential and no agent code.

The legacy engine-host `maquinista-dashboard.service` and Quick Tunnel path
are removed. Any old tunnel unit should point at the brisakube ingress (or be
retired); it must never proxy `127.0.0.1:8900` again because nothing listens
there.

## Real-time updates

The UI keeps a single `EventSource("/api/stream")`. The public Ingress sends
that path to `maquinista-router`, whose proxy has `FlushInterval=-1`; the
gateway re-serves Postgres `NOTIFY` frames over SSE. Two patterns are
preserved:

- **Persistent (outbox-backed):** `agent_outbox_new` wakes React Query, which
  refetches the durable row through the gateway.
- **Ephemeral:** `tool_event` / `agent_status` stay direct NOTIFY frames and
  are re-dispatched as DOM `CustomEvent`s; nothing is read back on the receive
  side.
