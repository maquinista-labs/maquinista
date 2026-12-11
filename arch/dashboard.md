# Dashboard

> **Target state (2026-12-06):** this file describes the *current* embedded
> architecture. The owner-approved target deck
> (`plans/reference/target-architecture-deck.html`) and
> [ADR-0019](../ADRs/0019-monorepo-vertical-slices.md) /
> [ADR-0020](../ADRs/0020-edge-delivery-topology.md) move the dashboard out of
> the binary into the `maquinista-ui` slice (stateless Deployment on
> brisakube), route its data layer through the gateway via the new
> `maquinista-router` (no more `node-postgres` DSN in the UI tier), and
> replace the ephemeral quick tunnel with a named cloudflared tunnel + stable
> hostname. The embedded path below stays live until MAQ-89 decommissions it;
> from that task on, this file gets rewritten to the target state.

## Architecture

The dashboard is a Next.js app embedded inside the maquinista binary and
served by a Go HTTP server. It connects to the same Postgres DB as the
bot — there is no separate backend API layer beyond Next.js route handlers.

```
operator browser
      │  HTTP
      ▼
Go HTTP server (maquinista dashboard start)
      │  reverse proxy to Next.js standalone server
      ▼
Next.js (node, standalone bundle extracted from binary)
      │  pg (node-postgres) direct connection
      ▼
Postgres
```

The Go server handles:
- Static asset serving / reverse proxy to Node.
- Health check endpoint.
- Authentication middleware (none / password / Telegram — phase 6).

Next.js route handlers (`src/app/api/`) connect to Postgres directly via
`node-postgres`. There is no Go API for the dashboard to call — it talks
to the DB itself.

## Embedding

The built Next.js standalone bundle is compressed into
`internal/dashboard/standalone.tgz` and embedded in the Go binary via
`go:embed`. On `dashboard start`, it is extracted to a temp directory
(or operator-specified `--embed-dir`) and served from there.

For development, `--dashboard-no-embed <path>` skips extraction and
points directly at a pre-built `.next/standalone` directory.

## Key API routes

| Method | Route | What it does |
|--------|-------|--------------|
| GET | `/api/health` | Process + pg pool health, plus the freeze-watchdog bounds in force (`idle_ms` / `spawn_ms` / `respawn_cap`) shown on the agents page (MAQ-343) |
| GET | `/api/agents` | List agents with status |
| POST | `/api/agents` | Spawn new agent (calls `spawnAgentFromDashboard`) |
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
| GET | `/api/sandbox/disk` | Overlay store summary (mirrors `sandbox disk ls --json`) + budget + GC dry-run candidates (MAQ-58) |
| POST | `/api/sandbox/disk/gc` | Surface the existing `maquinista sandbox disk gc` verb via `MAQUINISTA_BIN` (MAQ-58) |
| GET | `/api/sandbox/egress` | Recent `sandbox_egress_audit` rows, optional `?agent_id=` + `?limit=` (MAQ-58) |

## Sandbox / VM surface (MAQ-58, ADR-0010/0012 amendment)

The dashboard treats VM agents as first-class citizens **read-only**:

- **Backend badge** — `agents.runner_type='vm'` is the monitor's
  window-ownership marker for firecracker agents (see
  `cmd/maquinista/reconcile_agents.go`, `adoptLiveAgent`); every other
  value renders as the tmux backend. List + detail headers carry the
  badge; VM rows add an instance-state chip.
- **Instance state** is derived from the sandbox store, never guessed
  (`web/src/lib/sandbox.ts`): `running` = live firecracker process
  referencing the run dir (`/proc` scan for
  `--config-file <runDir>/<id>/config.json`); `adopted` = VM alive but
  the agents row still parked (`status='stopped'` — the window before
  reconcile's promotion); `hibernated` = FC snapshot artifacts without
  a live process; `stopped` = run dir without a process; `absent` =
  nothing on disk. Boot age = mtime of the run dir's `config.json`.
- **VM panel** (agent detail, third tab): instance id (`tmux_window`
  for VM rows), state, boot age, the agent's overlay image (same shape
  as `sandbox disk ls --json`), the egress allowlist, and the tail of
  `sandbox_egress_audit`. Fail-closed rows (`allowed=false`, the
  isolation proof) are highlighted and never filtered.
- **Sandbox card** (`/agents` fleet view): overlay totals vs the
  display budget (`SANDBOX_MAX_VMS` × `SANDBOX_VM_DISK_MB`, defaults
  8 × 512 MiB — admission control P6 is the real enforcer), GC
  dry-run candidates, and the global egress audit tail.
- **GC button** execs the EXISTING verb — no new GC logic:
  `POST /api/sandbox/disk/gc` runs `maquinista sandbox disk gc
  --min-age <age> --yes` through `MAQUINISTA_BIN`, which
  `cmd_dashboard.go` resolves (env or `os.Executable`) and forwards to
  the Node child. Without it the route fails closed with 503. Writes
  a `sandbox.disk.gc` dashboard_audit row.

No new tables, no new JSON files: the store is read stat-only, and
`sandbox_egress_rules` / `sandbox_egress_audit` (migration 043) are
queried read-only. Sidecar/monitor behavior is untouched — VM
transcripts already reach `agent_outbox` through the monitor's
`VMSource`.

## Tunnel

`/dashboard` Telegram command starts a Cloudflare Quick Tunnel to the
local dashboard. This makes the dashboard reachable from mobile without
port forwarding. The tunnel has a configurable TTL (default 15 min).
`tunnel.Manager` (`internal/tunnel/`) supervises the `cloudflared` process.

## Real-time updates

The dashboard uses SSE (`/api/stream`) backed by Postgres `LISTEN/NOTIFY`.
A single `EventSource` per browser tab listens to several pg channels and
re-dispatches them as DOM `CustomEvent`s so multiple React components can
subscribe without opening extra connections.

### Two distinct real-time patterns

#### 1. Persistent (outbox-backed)

Used for content that has value after the fact and must survive a page
reload or reconnect.

**Flow:**

```
Go sink writes row → agent_outbox (DB)
    → pg_notify("agent_outbox_new")
    → SSE → React Query invalidate
    → frontend re-fetches from DB
```

Data is durable in `agent_outbox`. The pg_notify is just a wake-up call;
the real payload is always fetched from the DB. Examples:

- Agent text responses
- Thinking blocks
- Completed tool call summaries (tool_use + tool_result paired)

#### 2. Ephemeral (direct pg_notify only)

Used for transient state that has no value once it's gone. **Nothing is
written to any DB table.**

**Flow:**

```
Go emitter calls pg_notify directly
    → SSE → DOM CustomEvent → React state
    → gone on disconnect / page reload
```

No DB read on the receive side. Examples:

- `tool_event` — live tool call progress (`tool_use` / `tool_result`)
  while a tool is actively running. After the session the paired summary
  is in `agent_outbox` via the persistent pattern.
- `agent_status` — terminal spinner text polled every second from the
  tmux pane (e.g. "Running Bash(git status)"). Shown as a pulsing
  "thinking" indicator; meaningless once the agent is idle.

**Rule of thumb:** if a user reloading the page should still see it, use
the outbox pattern. If it only matters right now, use direct pg_notify.

## Authentication

`auth_mode=none` (default) — no auth, bind to loopback only.
`auth_mode=password` — HTTP Basic via `MAQUINISTA_DASHBOARD_PASSWORD`.
`auth_mode=telegram` — Telegram Login Widget (plans/active/dashboard-telegram-auth.md).

## TODO

- [x] SSE / push updates instead of polling
- [ ] Telegram auth implementation (plans/active/dashboard-telegram-auth.md)
- [ ] Cost tracking panel (plans/active/dashboard-cost-sse.md)
- [ ] Rewind / action replay (plans/active/dashboard-rewind-actions.md)
- [ ] Mobile-optimized layout
