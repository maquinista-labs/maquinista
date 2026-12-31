# Maquinista Dashboard

The dashboard is the **`maquinista-ui`** slice: a stateless Next.js app that
runs on brisakube and talks REST/SSE to `maquinista-router`, which forwards to
the engine-side gateway. The agent binary no longer embeds, extracts, or serves
it (MAQ-89 decommissioned the embedded serve path; ADR-0019 / ADR-0020).

```
browser → public HTTPS → brisakube ingress ─┬→ maquinista-ui (no DSN)
                                            └→ maquinista-router → gateway → Postgres
```

The UI tier holds **no database credential**. Only the gateway on the engine
host is a Postgres client.

## Build and run (UI slice)

Node 22+ is required (see `maquinista-ui/.nvmrc` / `.tool-versions`).

```sh
cd maquinista-ui
npm ci
npm run build          # emits .next/standalone/
node .next/standalone/server.js   # PORT / HOSTNAME as needed
```

From the repo root:

```sh
make ui-lint
make ui-build
make dashboard-web-test   # Vitest
make dashboard-e2e        # Playwright (requires make dashboard-e2e-install)
```

The production image and manifests live in `maquinista-ui/deploy/`. See
`maquinista-ui/deploy/README.md` for the brisakube rollout and the public-path
gate:

```sh
docker build -t ghcr.io/maquinista-labs/maquinista-ui:latest maquinista-ui
kubectl apply -k maquinista-router/deploy
kubectl apply -k maquinista-ui/deploy
maquinista-ui/deploy/gate.sh
```

## Telegram `/dashboard`

The `/dashboard` command remains, but it no longer starts a local server or a
Cloudflare Quick Tunnel. It replies with an **Open** button for the configured
public UI URL. Set on the orchestrator host:

```dotenv
MAQUINISTA_DASHBOARD_URL=https://maquinista.<box-ip-with-dashes>.sslip.io
# aliases accepted: MAQUINISTA_UI_URL, MAQUINISTA_DASHBOARD_PUBLIC_URL
```

If unset, the command replies that the dashboard URL is not configured.
`/dashboard_stop` and the "Stop Tunnel" menu action are gone: there is no
per-command tunnel or local dashboard daemon to stop.

## Removed local serve path

`maquinista dashboard start|stop|status|logs`, the embedded
`internal/dashboard/standalone.tgz`, the Go supervisor/proxy, and the
`internal/tunnel` Quick Tunnel manager were removed in MAQ-89. Consequently:

- `maquinista start` starts only the orchestrator daemon.
- `maquinista stop` stops only the orchestrator.
- `maquinista status` / `maquinista logs` cover the orchestrator only.
- `SKIP_DASHBOARD`, `make dashboard-check`, and `make dashboard-repack` no
  longer exist: the agent build has no dashboard code to skip or embed.

### Box `.env` cleanup

On the engine host, remove the obsolete serve-path variables:

```dotenv
# DELETE these — they configured the retired embedded server:
# MAQUINISTA_DASHBOARD_LISTEN
# MAQUINISTA_DASHBOARD_AUTH
# MAQUINISTA_DASHBOARD_THEME
# MAQUINISTA_DASHBOARD_NODE_BIN
# MAQUINISTA_DASHBOARD_AUTO_TUNNEL

# KEEP only the public link used by Telegram /dashboard:
MAQUINISTA_DASHBOARD_URL=https://maquinista.<box-ip-with-dashes>.sslip.io
```

`DATABASE_URL` stays on the engine host for the orchestrator and gateway. It
must never be added to the `maquinista-ui` Deployment; verify with:

```sh
grep -R -E 'DATABASE_URL|postgres(ql)?://' maquinista-ui/deploy/deployment.yaml
kubectl get deployment maquinista-ui -o json | grep -E 'DATABASE_URL|postgres(ql)?://'
```

Both commands must produce no output.

## UI-tier configuration

These belong to the `maquinista-ui` Deployment, not the agent `.env`:

| Variable | Purpose |
|---|---|
| `ROUTER_URL` (or `MAQUINISTA_ROUTER_URL` locally) | In-cluster URL of `maquinista-router` |
| `MAQUINISTA_DASHBOARD_AUTH` | Auth mode used by the UI middleware (`password` in production) |
| `MAQUINISTA_DASHBOARD_THEME` | Default theme (`system` / `dark` / `light`) |

The router owns the operator session and the `mqn_` token; see
`maquinista-ui/deploy/README.md` and `arch/router.md`.

## Operator credentials

Operators are stored in Postgres (`operator_credentials`) and managed through
Telegram:

```text
/dashboard_user add <username> <password>
```

The router/UI verifies those credentials; the agent no longer reads or serves
them.

## Troubleshooting

- **`/dashboard` says the URL is not configured** — set
  `MAQUINISTA_DASHBOARD_URL` on the orchestrator host and restart the daemon.
- **Public URL 502/1033** — the brisakube ingress or UI pod is down. Check
  `kubectl -n default get ingress maquinista-ui maquinista-router` and the
  Deployment rollout.
- **Public URL returns an auth redirect** — expected; sign in with an operator
  credential.
- **Data routes fail but the page renders** — check `maquinista-router` →
  engine gateway connectivity and the router's `mqn_` token scopes
  (`dashboard:read` / `dashboard:act`). When the router is up but every data
  route returns `502`, the engine host or its tunnel is down: use the on-box
  evidence/restart procedure in
  [`docs/run-logs/2026-12-31-maq523-barceloneta-outage.md`](run-logs/2026-12-31-maq523-barceloneta-outage.md).
- **A stale local dashboard is still running** — one-time cleanup from a
  pre-MAQ-89 install: `./maquinista dashboard stop` is gone; use the old binary
  or kill the process / remove the old systemd unit manually. The current
  binary has no dashboard PID file.
