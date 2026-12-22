# Deploy maquinista-ui on brisakube

Implements ADR-0019 M3 / ADR-0020 Fase 2: the Next.js UI runs as a stateless
Deployment on brisakube. It holds **no database credential** and calls only
`maquinista-router`; the router holds the operator session and forwards to the
engine-side gateway with its own `mqn_` token.

```
phone / browser --HTTPS--> Cloudflare --outbound tunnel--> brisakube ingress
                                                              │
                                        ┌─────────────────────┴──────────┐
                                        │ /                              │ /api, /healthz, /readyz
                                        ▼                                ▼
                                  maquinista-ui                   maquinista-router
                                  (this slice, no DSN)                   │ Bearer mqn_
                                                                         ▼
                                                          gateway (engine host) -> Postgres
```

## Dependencies

- MAQ-86: router Deployment + Service + shared public hostname.
- MAQ-87: gateway dashboard endpoints (`dashboard:read` / `dashboard:act`) and
  the UI catch-all proxy — merged to main, so this branch carries only the
  stateless Deployment on top of it.

The image is built with no DSN and `ROUTER_URL` is always set, so every request
goes through the router: the UI keeps a single catch-all `/api/[...path]` proxy
(MAQ-87) and no direct-Postgres route handlers at all.

The router strips the browser `/api` prefix. `/api/agents`, `/api/fleet`,
`/api/jobs`, `/api/inbox` and `/api/operator` therefore reach their matching
gateway dashboard endpoints. `/api/healthz` is the UI pod's own probe and never
leaves the pod; the router owns `/healthz` and `/readyz` at the edge.

## 1. Image

```sh
docker build -t ghcr.io/maquinista-labs/maquinista-ui:latest maquinista-ui
docker push ghcr.io/maquinista-labs/maquinista-ui:latest
```

The image is Next.js `output: "standalone"` (`node server.js`), runs as the
non-root `node` user, and contains no agent code.

## 2. Deploy

Edit the hostname in `ingress.yaml` to brisakube's sslip.io name (MAQ-91 later
flips only the host to `maquinista.brisadigital.com`). Apply the router first so
its Ingress issues the shared `maquinista-edge-tls` certificate, then this UI:

```sh
kubectl apply -k maquinista-router/deploy
kubectl apply -k maquinista-ui/deploy
kubectl -n default rollout status deployment/maquinista-ui
kubectl -n default get ingress maquinista-ui maquinista-router
```

`ROUTER_URL` in `deployment.yaml` is the in-cluster Service
(`http://maquinista-router.default.svc.cluster.local`); it does not go through
the tunnel. The browser's `/api/*` requests are routed by the same public
Ingress to the router, which is what makes the UI stateless.

**Zero-credential invariant.** `deployment.yaml` deliberately has no Secret
reference and no `DATABASE_URL`. To re-prove it at any time:

```sh
grep -R -E 'DATABASE_URL|postgres(ql)?://' maquinista-ui/deploy/deployment.yaml
kubectl get deployment maquinista-ui -o json | grep -E 'DATABASE_URL|postgres(ql)?://'
```

Both must produce no output. Every UI data call now has a gateway endpoint;
a DSN in the UI Secret would be a regression, and this gate fails closed on it.

## 3. Gate (public browser path, zero local process)

Run from outside the tailnet; only the public hostname is used:

```sh
export UI_URL='https://maquinista.46-225-43-58.sslip.io'
export ROUTER_USERNAME='...'
export ROUTER_PASSWORD='...'
maquinista-ui/deploy/gate.sh
```

The script proves (a) unauthenticated pages redirect (307) and APIs 401, (b) login
through the router sets the shared session cookie, (c) `/`, `/agents`, `/inbox`,
`/jobs` and `/operator` render, (d) agents/fleet/jobs/inbox/operator data arrives
via router → tunnel → gateway while `/api/healthz` stays the UI pod's own probe,
(e) SSE delivers frames through tunnel + ingress + router, and (f) neither the
manifests nor the live Deployment carry a DSN.

## 4. Real-time updates

The UI keeps its existing single `EventSource("/api/stream")`. The public
Ingress sends that path to `maquinista-router`, whose proxy has
`FlushInterval=-1`; the gateway re-serves Postgres `NOTIFY` frames over SSE.
Both existing patterns are preserved:

- **Persistent (outbox-backed):** `agent_outbox_new` wakes React Query, which
  refetches the durable row through the gateway.
- **Ephemeral:** `tool_event` / `agent_status` stay direct NOTIFY frames and
  are re-dispatched as DOM `CustomEvent`s; nothing is read back on the receive
  side.

No UI process connects to Postgres, and no UI pod runs on the engine host.

## Engine-side link after MAQ-89

The agent no longer serves this Deployment. On the orchestrator host, set only
the public link used by Telegram `/dashboard`:

```dotenv
MAQUINISTA_DASHBOARD_URL=https://maquinista.<box-ip-with-dashes>.sslip.io
```

Remove the retired local-serve vars (`MAQUINISTA_DASHBOARD_LISTEN`,
`MAQUINISTA_DASHBOARD_AUTO_TUNNEL`, `MAQUINISTA_DASHBOARD_NODE_BIN`, and the
local auth/theme overrides). `DATABASE_URL` stays on the engine host for the
orchestrator/gateway and must never appear in this Deployment.
