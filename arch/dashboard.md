# Dashboard

> **MAQ-87 state:** the `maquinista-ui` slice is zero-credential: its route
> handlers are a catch-all proxy to `maquinista-router`, Server Components
> fetch through that router, and no `DATABASE_URL`/`pg` client exists in the
> UI or router tier. The canonical dashboard API is the gateway's
> `dashboard:read` / `dashboard:act` surface (MAQ-87); the router attaches
> its own `mqn_` token upstream. The embedded `maquinista dashboard start`
> path still serves the extracted `maquinista-ui` bundle until MAQ-89
> decommissions it, but it now needs `MAQUINISTA_ROUTER_URL` (default
> `http://127.0.0.1:8080`) to reach the router. See
> [ADR-0019](../ADRs/0019-monorepo-vertical-slices.md) /
> [ADR-0020](../ADRs/0020-edge-delivery-topology.md).

## Architecture

The dashboard is a Next.js app embedded inside the maquinista binary and
served by a Go HTTP server. It holds no database credentials: all data comes
from the router -> gateway path (or, in the k8s UI tier, the ingress routes
`/api` straight to `maquinista-router`).

```
operator browser
      │  HTTP
      ▼
k8s ingress /api ──────────────────────────────┐
      │ /                                     │
      ▼                                       ▼
maquinista-ui (Next.js)          maquinista-router (operator cookie)
      │ server-side /api fetch               │ Bearer mqn_ (dashboard:read/act)
      └──────────────────────────────────────▼
                                    gateway -> Postgres
```

The legacy embedded path (`maquinista dashboard start`) reverse-proxies the
Next.js standalone server and needs `MAQUINISTA_ROUTER_URL` for its API and
SSR fetches.

The Go server handles:
- Static asset serving / reverse proxy to Node.
- Health check endpoint.

Next.js route handlers (`src/app/api/[...path]`) and Server Components talk
only to `maquinista-router`; the gateway is the only database client on the
UI path (thin `dashboard:read` / `dashboard:act` SELECT/action wrappers).

## Embedding

The built Next.js standalone bundle is compressed into
`internal/dashboard/standalone.tgz` and embedded in the Go binary via
`go:embed`. The source of that build is the `maquinista-ui/` slice: root
`make build` builds `maquinista-ui/.next/standalone`, then packages it into
the tarball before linking the agent binary. On `dashboard start`, it is
extracted to a temp directory (or operator-specified `--embed-dir`) and
served from there.

For development, `--dashboard-no-embed <path>` skips extraction and
points directly at a pre-built `.next/standalone` directory.

## Key API routes

> **Target data path (MAQ-87):** every route below is mirrored by a gateway
> endpoint (`dashboard:read` / `dashboard:act`) — see
> [gateway.md](gateway.md#dashboard-surface-maq-87). The router strips `/api`,
> so `/api/agents` → gateway `GET /agents`. Next.js route handlers are a
> catch-all proxy to the router (zero SQL, zero DSN); the gateway is the only
> database client on the UI path.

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
| GET | `/api/operator` | Active human-action cards from the local `operator_queue_state` mirror, oldest first (ADR-0017 OC-3) |

## Operator view — "what do I owe the machine" (ADR-0017 OC-3)

`/operator` is a read-only mirror page, not a second source of truth. It
answers one question: which human-action cards are still waiting. The OC-2
watcher syncs Linear's `operator`-labelled cards into
`operator_queue_state`; the page reads that local table (Postgres) and never
calls the Linear API — the same doctrine as every other dashboard read.

- **Rows** — `operator_label = TRUE AND active = TRUE AND closed_at IS NULL`,
  sorted by `queued_at` ascending (the longest-waiting debt first).
- **Fields** — board ID (`issue_key`), title, Linear link, age from the
  queue anchor, and the last watcher-ledger event (`queue-entry` or
  `aging re-ping`).
- **Empty state** — the explicit, proud **"no human action pending"**; an
  empty queue is success, not a missing-data state.
- **Data path** — `maquinista-ui` server component + `GET /api/operator`
  read Postgres directly in this phase. When the ADR-0019 slice refactor
  lands, MAQ-87 turns the endpoint into a gateway `dashboard:read` wrapper
  and MAQ-88/89 move the page off the direct DSN; semantics stay unchanged.
- **Freshness** — the mirror table has no NOTIFY trigger, so the client
  polls while open (30 s) and a reload always reads the latest ledger.

## Sandbox / VM surface (MAQ-58, ADR-0010/0012 amendment)

The dashboard treats VM agents as first-class citizens **read-only**:

- **Backend badge** — `agents.runner_type='vm'` is the monitor's
  window-ownership marker for firecracker agents (see
  `cmd/maquinista/reconcile_agents.go`, `adoptLiveAgent`); every other
  value renders as the tmux backend. List + detail headers carry the
  badge; VM rows add an instance-state chip.
- **Instance state** is derived from the sandbox store, never guessed
  (`maquinista-ui/src/lib/sandbox.ts`): `running` = live firecracker process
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

## Tunnel — named public HTTPS edge (MAQ-84, ADR-0020 Fase 0)

The production public path is a **Cloudflare named tunnel** on the engine box
(barceloneta), supervised by the `maquinista-tunnel.service` systemd unit.
It is outbound-only: the box opens no inbound port and the dashboard keeps
listening on `127.0.0.1:8900`. The URL is stable and has no TTL.

```
phone / browser
      │ HTTPS
      ▼
Cloudflare edge  ──outbound tunnel (TCP/UDP 7844)──▶  cloudflared
                                                         │ http://127.0.0.1:8900
                                                         ▼
                                              maquinista-dashboard.service
                                                         │
                                                         ▼
                                                   Next.js + Postgres
```

`auth_mode=password` is mandatory on this path: the hostname is public from
birth. Loopback binding is unchanged. The `/dashboard` Telegram command still
exists as an ephemeral **Quick Tunnel** fallback for a quick peek, but it is no
longer the product URL — keep `MAQUINISTA_DASHBOARD_AUTO_TUNNEL=0` on the box
so boot never starts a `trycloudflare.com` URL.

The interim hostname is the sslip.io wildcard for the box IP, e.g.
`maquinista.46-225-43-58.sslip.io` (replace with the current box IP). MAQ-91
flips only the hostname to `maquinista.brisadigital.com`; the tunnel, origin
and auth chain stay the same.

**Hostname prerequisite:** Cloudflare only routes a public hostname that is
proxied in a zone owned by this Cloudflare account. After step 3, `dig +short
<hostname>` from off-box must return Cloudflare edge addresses, not the box
IP. If the sslip.io name cannot be proxied through this account, use the
tunnel's stable `<UUID>.cfargotunnel.com` hostname for the interim mobile
gate and let MAQ-91 attach `maquinista.brisadigital.com`; never compensate by
opening an inbound port.

### Runbook: setup

Files that are part of the deployment (unit templates live in this repo):

| Path | Purpose |
|------|---------|
| `/etc/systemd/system/maquinista-dashboard.service` | Dashboard supervisor, loopback-only, auth forced to `password` |
| `/etc/systemd/system/maquinista-tunnel.service` | Named tunnel supervisor, `Restart=always` |
| `/etc/maquinista/cloudflared.env` | `TUNNEL_TOKEN=...`, root:root, mode `0600` — the only token location |
| `/usr/local/bin/cloudflared` | Cloudflare connector binary (pin the version) |

**Token location and handling.** Create/select the named tunnel in Cloudflare
Zero Trust → Networks → Tunnels, then copy the connector token from the
install command. Store it only in `/etc/maquinista/cloudflared.env`; never in
the repo, the repo `.env`, a unit's `ExecStart`, or shell history. Rotate it in
the Cloudflare dashboard, replace the file, then `sudo systemctl restart
maquinista-tunnel.service`.

1. **Install cloudflared on the box** (pin a known release rather than
   `latest` for production):

   ```sh
   curl -L --fail -o /tmp/cloudflared \
     https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64
   sudo install -m 0755 /tmp/cloudflared /usr/local/bin/cloudflared
   cloudflared --version
   ```

2. **Store the connector token** (prompt, no echo, no history):

   ```sh
   sudo install -d -m 0750 /etc/maquinista
   read -rsp 'Paste the named-tunnel token: ' TUNNEL_TOKEN; echo
   printf 'TUNNEL_TOKEN=%s\n' "$TUNNEL_TOKEN" | sudo tee /etc/maquinista/cloudflared.env >/dev/null
   sudo chmod 0600 /etc/maquinista/cloudflared.env
   unset TUNNEL_TOKEN
   ```

3. **Publish the dashboard hostname on the tunnel.** In Zero Trust → the
   tunnel → Published application / Public hostname, add the interim hostname
   (`maquinista.<box-ip-with-dashes>.sslip.io`, or the tunnel's
   `<UUID>.cfargotunnel.com` name if the sslip name is not proxied by this
   account) with service `http://127.0.0.1:8900` (HTTP, no TLS verification).
   The tunnel connector reaches the origin over loopback; Cloudflare
   terminates public TLS. Do not create an inbound NAT/firewall rule for this
   hostname.

4. **Force the public-facing dashboard posture** on the box. In the repo
   `.env` (or the dashboard unit's environment):

   ```dotenv
   MAQUINISTA_DASHBOARD_LISTEN=127.0.0.1:8900
   MAQUINISTA_DASHBOARD_AUTH=password
   MAQUINISTA_DASHBOARD_AUTO_TUNNEL=0
   ```

   Create at least one operator credential before exposing the URL (Telegram
   `/dashboard_user add <username> <password>`). The dashboard is not
   reachable without a password once the unit is running.

5. **Install and start the units** from the repo checkout on barceloneta.
   Stop any detached dashboard started by `maquinista start` first so the PID
   file is not owned by two supervisors:

   ```sh
   cd /home/barceloneta/code/maquinista
   ./maquinista dashboard stop 2>/dev/null || true
   sudo install -m 0644 scripts/systemd/maquinista-dashboard.service /etc/systemd/system/
   sudo install -m 0644 scripts/systemd/maquinista-tunnel.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now maquinista-dashboard.service
   sudo systemctl enable --now maquinista-tunnel.service
   ```

   Deploy note: the current `maquinista deploy` /
   `scripts/deploy-barceloneta.sh` path restarts only `maquinista.service`.
   After a deploy that changes the embedded dashboard bundle, also run
   `sudo systemctl restart maquinista-dashboard.service` so the new bundle is
   served.

6. **Verify the tunnel connected** (journal shows `Registered tunnel
   connection` from at least one edge):

   ```sh
   systemctl status maquinista-dashboard.service maquinista-tunnel.service --no-pager
   sudo journalctl -u maquinista-tunnel.service -n 30 --no-pager
   ```

### Runbook: verify from mobile (gate)

Run these in order; all must pass before calling Fase 0 done.

1. **Loopback origin is healthy and still private:**

   ```sh
   curl -sS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8900/api/healthz   # 200
   sudo ss -ltnp | grep -E ':(80|443|8900)\b'  # only 127.0.0.1:8900, never 0.0.0.0:443
   sudo ufw status                              # no new allow for 80/443
   ```

2. **Public HTTPS requires auth:**

   ```sh
   curl -sS -o /dev/null -w '%{http_code}\n' https://maquinista.<box-ip-with-dashes>.sslip.io/
   # 302 to /auth (or 401 on /api/*), never 200 without a session
   ```

3. **From a phone on cellular data** (Wi-Fi off, no tailnet): open
   `https://maquinista.<box-ip-with-dashes>.sslip.io/`. The browser must show
   valid public TLS, redirect to `/auth`, and only load the dashboard after
   the operator password login. Sign out and confirm `/auth` returns.

4. **No inbound firewall delta** — `sudo ufw status verbose` and the router's
   port-forward table must be identical to before step 1. The only new flow is
   barceloneta's **outbound** tunnel connection.

### Runbook: rollback / failure modes

- **Tunnel unit crash-loops** — `journalctl -u maquinista-tunnel.service`.
  `TUNNEL_TOKEN` missing/expired is the usual cause; replace
  `/etc/maquinista/cloudflared.env` and `systemctl restart`.
- **Cloudflare 502/1033** — the tunnel is up but the origin is down. Check
  `maquinista-dashboard.service`; the tunnel reconnects automatically when the
  dashboard returns.
- **Need the old ephemeral path immediately** — stop the tunnel unit
  (`sudo systemctl stop maquinista-tunnel.service`) and use the Telegram
  `/dashboard` Quick Tunnel. It is a fallback, not the product URL.
- **Move the engine host (MAQ-90)** — install cloudflared + the same token on
  the new host, point the published hostname's service at loopback, stop the
  old tunnel. The public hostname does not change.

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
