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

In `password`/`telegram` auth modes the sticky header carries an account chip
(identity from `GET /api/auth/session`) whose menu opens `/settings` and posts
`POST /api/auth/logout` before landing on `/auth`. Auth mode `none` renders no
account UI. `/settings` reports the auth mode, signed-in identity, and cookie
expiry; theme remains the only client-side preference, and gateway token
management stays on `maquinista gateway token`.

## Key API routes

> Every route below is mirrored by a gateway endpoint (`dashboard:read` /
> `dashboard:act`). The router strips `/api`, so `/api/agents` → gateway
> `GET /agents`. Next.js route handlers are a catch-all proxy to the router
> (zero SQL, zero DSN); the gateway is the only database client on the UI path.

| Method | Route | What it does |
|--------|-------|--------------|
| GET | `/api/health` | Process + pool health, plus the freeze-watchdog bounds in force (`idle_ms` / `spawn_ms` / `respawn_cap`) shown on the agents page (MAQ-343) |
| GET | `/api/agents` | List agents, server-paged by `(last_seen, id)`; `limit` (default 30, max 100), `cursor`/`before`, `state=`, `role=`, `q=`, `task_status=` filters, `seen_since=` active window (`7d`/`24h`/RFC3339); `q` matches handle, agent id, task id, or ticket key; returns `agents`, `next_cursor`, filtered `total` (ADR-0029 / MAQ-457, UI window MAQ-459, task-centric tiles MAQ-458, identifier search MAQ-499) |
| GET | `/api/fleet` | Fleet Pulse work-state counts (running, needs human, in review, merge queue, failed 24h) plus `agent_mail_count` (pending+processing agent_inbox backlog across all agents); no cost aggregates (ADR-0029 D1 / MAQ-458, MAQ-474) |
| POST | `/api/agents` | Spawn new agent. Optional `goal` is bound as the agent's first pending `agent_inbox` message (operator, `origin_channel=dashboard`, `origin_user_id` = authenticated gateway client), visible on the timeline after boot; omitted/empty goal keeps the idle spawn unchanged (MAQ-498). |
| GET | `/api/agents/:id` | Single agent detail |
| POST | `/api/agents/:id/inbox` | Send message to agent |
| GET | `/api/agents/:id/inbox` | List inbox rows (paginated) |
| GET | `/api/agents/:id/outbox` | List outbox rows (paginated) |
| GET | `/api/agents/:id/timeline` | Merged inbox+outbox conversation view |
| GET | `/api/agents/:id/transcripts` | Persisted transcript versions (`transcripts`, ADR-0032; metadata only, bounded `limit`/`offset` paging) |
| GET | `/api/agents/:id/transcripts/:tid` | One captured runner session JSONL + metadata |
| POST | `/api/agents/:id/interrupt` | Send interrupt control message |
| POST | `/api/agents/:id/kill` | Set `stop_requested=TRUE` |
| POST | `/api/agents/:id/respawn` | Tear down the ref's instance via `KillLeg`, clear `instance_ref`, trigger reconcile |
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
| GET | `/api/inbox` | External signal feed (scheduled + webhook `agent_inbox` rows, default statuses pending/processing/failed/dead; `?status=` can request history incl. processed) |
| GET | `/api/inbox/count` | External-signal half of the bottom-nav Inbox badge — same predicate as `/api/inbox` (MAQ-474); `useInboxCount` adds the `/api/operator` card count (MAQ-529) |
| GET/POST | `/api/channels` | List / create web channels |
| GET | `/api/channels/:ref` | Channel detail by slug or id (members, joined state) |
| GET | `/api/channels/:ref/timeline` | Channel chat timeline (latest N per direction, rendered oldest-first) |
| POST | `/api/channels/:ref/messages` | Send a channel message into every member agent's inbox |
| POST | `/api/channels/:ref/join`, `/leave` | Add / remove the operator membership |
| POST/DELETE | `/api/channels/:ref/members[/:kind/:memberId]` | Add / remove an agent or user member |

## Dataset boundaries (MAQ-474)

Two different `agent_inbox` questions used to share the "Inbox" nav label
and disagree:

- **Inbox badge + `/inbox` page — unified needs-you surface.** The page
  combines external signals with operator action cards under URL-driven
  `?filter=all|signals|actions`; `/operator` redirects to
  `/inbox?filter=actions`. The signal half reads the dataset: `agent_inbox` rows
  with `from_kind` in `scheduled`/`webhook`
  (i.e. `NOT IN ('user','agent','system')`) and status in
  `pending`/`processing`/`failed`/`dead`. `GET /inbox` and
  `GET /inbox/count` share the predicate, so a hidden badge means the page
  is empty, and 0 means no external trigger needs attention. `processed`
  history is excluded by default and only returned with an explicit
  `?status=processed` (the job-runs / trigger flow contract is unchanged).
  The badge is SSR-hydrated from `/api/inbox/count` in the dash layout and
  `useInboxCount` adds the `/api/operator` action-card count before rendering,
  cached under `["inbox","count"]`, invalidated by the
  `agent_inbox_new` SSE event, and polls every 5 s as a fallback for
  missed or throttled notifications (the trigger also fires on status
  updates).
- **Agent mail — queued TO agents.** `agent_inbox` rows in
  `pending`/`processing` across all `from_kind` values (user, agent,
  system, scheduled, webhook) are already-delivered work queued to agents,
  not the operator's external-signal inbox. The total lives on the Fleet
  Pulse **Agent mail** tile (`/api/fleet` → `agent_mail_count`, also
  invalidated by `agent_inbox_new` and task/fleet events); per-agent
  backlog stays on each agents card as `unread_inbox_count`.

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

## Dataset boundaries: Inbox badge vs Inbox page; chat timeline vs transcript

Two name collisions have bitten operators; both surfaces are correct in
isolation but read different datasets:

- **Nav "Inbox" badge vs `/inbox` page.** The badge (`useInboxCount`) counts
  `agent_inbox` rows in `pending`+`processing` state across all agents — mail
  queued to agents, most of it already delivered work. The `/inbox` page
  (`GlobalInboxList` → gateway `/api/inbox`) lists **external trigger
  signals** (webhook + scheduled-job events) pending/in-flight/failed — a
  different table, usually empty. A full badge with an empty page is the
  expected result today; reconciling the two (badge counts what the page
  shows, or the page gains an agent-mail section) is tracked as a UI bug
  card.
- **Agent chat tab vs Transcript tab.** The chat tab renders
  `/api/agents/:id/timeline` — merged `agent_inbox`+`agent_outbox` rows,
  i.e. the emission log (assistant text/thinking only, per
  arch/runners.md §Transcript tailing). The **Transcript** tab renders the
  persisted runner session JSONL from `/api/agents/:id/transcripts[/:tid]`
  (ADR-0032) — tool calls, tool results, user/soul turns, reasoning — the
  full model-interaction log for a stopped/frozen/failed leg. Both views
  carry an explicit label so the two datasets are not confused again.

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

The operator actions live in the unified `/inbox` page under the Actions
filter (`/inbox?filter=actions`); `/operator` redirects to that view. The
cards are a read-only mirror: the OC-2 watcher syncs Linear's
`operator`-labelled cards into `operator_queue_state`; the page reads that
table through the gateway and never calls the Linear API.

- **Rows** — the shared needs-human source used by the Fleet Pulse tile
  (`dashNeedsHumanSourceCTE`,
  `internal/gateway/dashboard_needs_human.go`): `pending_approval` tasks,
  open `operator_cards` (with or without a filed issue), and active
  `operator_queue_state` rows, deduplicated by ticket identity and sorted by
  `queued_at` ascending (longest-waiting debt first). A task with an active
  MAQ-445 `operator_snoozed_until` is filtered from both surfaces until the
  deferral expires; snooze never mutates the board card. The pill count is
  exactly this view's row count (MAQ-477).
- **Source labels** — non-queue rows carry a `card` or `task` label so the
  page shows which leg of the union produced a decision; the watcher mirror
  keeps its existing `operator` / `pipeline/heal` labels.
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
- **VM panel** (agent detail): instance id (resolved from `instance_ref` for VM rows), state,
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
  refetches the durable row through the gateway. The conversation view treats
  these SSE invalidations as its primary update path and polls only while the
  shared stream status is not `open` (initial connect/reconnect fallback), so
  background reads cannot drive a 3 s storm against the router's composer
  budget (MAQ-520).
- **Ephemeral:** `tool_event` / `agent_status` stay direct NOTIFY frames and
  are re-dispatched as DOM `CustomEvent`s; nothing is read back on the receive
  side. `tool_event` also carries the MAQ-517 `turn_error` system bubble: the
  monitor's transcript-tail error detector emits it for a single terminal
  error turn end, so the Chat tab names the failure without writing
  `agent_outbox` (the watchdog liveness log stays untouched).
