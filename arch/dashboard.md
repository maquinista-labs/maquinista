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
| GET | `/api/agents` | List agents, server-paged by `(last_seen, id)`; `limit` (default 30, max 100), `cursor`/`before`, `state=`, `role=`, `q=`, `task_status=` filters, `seen_since=` active window (`7d`/`24h`/RFC3339); returns `agents`, `next_cursor`, filtered `total` (ADR-0029 / MAQ-457, UI window MAQ-459, task-centric tiles MAQ-458) |
| GET | `/api/fleet` | Fleet Pulse work-state counts (running, needs human, in review, merge queue, failed 24h); no cost aggregates (ADR-0029 D1 / MAQ-458) |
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
| GET | `/api/tasks/:id` | Task view + operator quick actions + decision log (MAQ-445) |
| GET/POST | `/api/tasks/:id/actions[/:verb]` | Read the allowed verb set / execute one guarded operator action (MAQ-445) |
| GET | `/api/agents/:id/artifacts` | Published bundles for the agent (artifact/v1, ADR-0012 S-1a) |
| GET | `/api/artifacts/:id` | Artifact metadata + URL stub/hosting state |
| GET | `/api/artifacts/:id/html` | Inline HTML bundle, served with the sandbox CSP for the iframe viewer |

## Agents list paging (ADR-0029 OS-4, MAQ-459)

The `/agents` list opens on the **last 7 days of non-stopped sessions**
(`state=running,idle,failed,frozen&seen_since=7d`). SSR fetches page 1
(`limit=50`); the client appends keyset pages through an
`IntersectionObserver` sentinel and an explicit **Load more** fallback. The
render cap is 600 cards; at the cap the list stops fetching and shows
`showing X of Y — refine filters` plus a back-to-top affordance. Selecting a
state/role or typing a search drops the default time window; search spans all
states (archived included) so a terminated session is one query away. Filters
live in the URL, so the Fleet Pulse tiles are real deep-links: Running opens
`state=running,idle` (the same live set the tile counts), Failed 24h opens
`state=failed,frozen`, and In review / Merge queue open
`task_status=review|ready_to_merge`, which joins through `agents.task_id`. SSE
invalidations refetch only the pages currently in the query cache.

## Web channels (substrate, ADR-0012 F-1 / S-1b)

The dashboard has no channel routes or UI yet. Migration `059_channels.sql` lands the
object the S-3a chat surface will consume: `channels`, `channel_members`, and a nullable
`channel_id` destination stamp on `agent_inbox` / `agent_outbox`. Telegram remains the
live channel surface; the dashboard still reads per-agent timelines directly and the
relay/dispatcher paths ignore the stamp.

The mapping for S-3a is intentionally direct: a channel URL resolves a `channels` row
(by `slug`), membership comes from `channel_members` (agents are already members; humans
join when F-5 supplies real users), and the timeline is the existing inbox/outbox query
filtered by `channel_id`. No new message table, no gateway route, and no routing change
is part of this substrate slice.

## Operator view — "what do I owe the machine" (ADR-0017 OC-3)

`/operator` is a read-only mirror page. The OC-2 watcher syncs Linear's
`operator`-labelled cards into `operator_queue_state`; the page reads that
table through the gateway and never calls the Linear API.

- **Rows** — `operator_label = TRUE AND active = TRUE AND closed_at IS NULL`,
  sorted by `queued_at` ascending (longest-waiting debt first). A task with an
  active MAQ-445 `operator_snoozed_until` is joined out until the deferral
  expires; snooze never mutates the board card.
- **Fields** — board ID (`issue_key`), title, Linear link, age from the queue
  anchor, and the last watcher-ledger event.
- **Empty state** — explicit **"no human action pending"**; an empty queue is
  success, not missing data.
- **Freshness** — the mirror table has no NOTIFY trigger, so the client polls
  while open (30 s) and a reload always reads the latest ledger.

## Artifacts viewer (ADR-0012 S-1a, MAQ-382)

The agent detail has an **Artifacts** tab: published bundles are listed on the
left and the selected one renders in a right-panel iframe with
`sandbox="allow-scripts"` (no `allow-same-origin`). The gateway response also
carries `Content-Security-Policy: sandbox allow-scripts; default-src 'none'; …
connect-src 'none'`, so host-origin access fails closed even if the frame
attribute is removed. Viewer-first: this works with hosting disabled. See
[artifacts.md](artifacts.md).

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

## Identity and auth modes (MAQ-383)

Membership identities live in `users` (migration 059): Telegram users, the
baseline `owner`, and dashboard operators as `dashboard:<username>` linked to
`operator_credentials`. Creating an operator via `/dashboard_user add` writes
both rows atomically, so identity mode never invents a second credential
store. `agents.owner_user_id` is the canonical agent→owner edge.

The dashboard auth edge is the router (see [router.md](router.md)):

- `ROUTER_AUTH_MODE=none` — no auth (loopback/single-operator posture).
- `ROUTER_AUTH_MODE=password` — today's operator password + signed cookie.
- `ROUTER_AUTH_MODE=identity` — the same signed session gate, forwarding the
  verified username to the gateway as `X-Maquinista-Identity`, signed with the
  shared `ROUTER_IDENTITY_SECRET` / `MAQUINISTA_GATEWAY_IDENTITY_SECRET` under
  `X-Maquinista-Identity-Signature`. The gateway audits the identity only after
  verifying the HMAC and ignores unsigned or browser-supplied claims. Password
  remains the credential fallback until the Telegram/widget session mint is
  wired.

With identity off (`none`/`password`), dashboard behavior is exactly the
pre-MAQ-383 path.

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
