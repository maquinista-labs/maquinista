# Router — the UI tier's only backend (ADR-0020)

`maquinista-router` is a separate Go module (slice, ADR-0019) running on
brisakube. It is the only process the UI may call. It owns no database
credentials and no business logic; the gateways's transport-only law binds it
too: operator session, rate limit, proxy, SSE passthrough.

```
browser --HTTPS--> brisakube ingress (traefik) --> maquinista-router
                                                      │ Bearer mqn_
                                                      ▼
                                         gateway (engine host)
                                                      │
                                                      ▼
                                                  Postgres
```

## Invariants

- **Zero DB credentials.** Operator credential rows and the router's own
  `mqn_` token arrive as environment/Secret values. The router never opens a
  PG connection; only the gateway does on the UI path.
- **Stateless, single replica.** Session cookies are HMAC-signed
  (`ROUTER_SESSION_SECRET`), not database rows. Logout drops the cookie and
  records its token hash in a process-local denylist until the cookie's own
  expiry, so replaying the old cookie gets 401; there is still no server-side
  session table. Because that denylist is in memory, `deploy/deployment.yaml`
  runs exactly one router pod with `Recreate` rollouts. Scaling past one
  replica requires moving revocation to a shared store.
- **Thin proxy.** The router forwards path/method/body to
  `ROUTER_UPSTREAM_URL`, strips browser `Cookie`/`Authorization`, and injects
  its own `Authorization: Bearer mqn_...`. It maps the browser `/api/*`
  surface to the gateway's prefix-free routes (`/api/healthz` → `/healthz`,
  `/api/stream` → `/stream`). In `password`/`identity` modes it also strips any
  browser-supplied `X-Maquinista-Identity`, re-adds the verified session
  username under that header, and signs it with `ROUTER_IDENTITY_SECRET` in
  `X-Maquinista-Identity-Signature` (MAQ-383); the gateway audits it only
  after verifying the HMAC. A route needing real logic belongs in the agent
  core behind a gateway endpoint, never here.
- **SSE is ordinary HTTP.** `FlushInterval=-1` and no server `WriteTimeout`:
  the gateway's frames reach the browser as written. The router does not
  buffer, batch, or re-encode events.
- **Two auth edges.** Browser -> router is the operator password flow (PBKDF2
  salt/hash/iter compatible with `operator_credentials`) or, when
  `ROUTER_AUTH_MODE=identity`, the same signed session gate carrying the
  membership identity (MAQ-383; password remains the credential fallback until
  the Telegram session mint lands). Router -> gateway is its `mqn_` token with
  `dashboard:read` / `dashboard:act` scopes. Both edges log, never message
  bodies. The access log records method, path and operator; `ModifyResponse`
  logs the upstream status separately after the response.
- **Operator-keyed budgets.** Authenticated `/api/*` requests are limited by
  the verified session username, not by the resolved client IP: every pod in
  the house topology shares a few pod IPs, so an IP key made all operators
  share one bucket. Reads (GET/HEAD/OPTIONS) and mutations (everything else)
  have separate sliding windows per operator; polling can exhaust only its
  own budget. Unauthenticated `/api` traffic and `/hosted/*` fall back to the
  resolved client IP, and login keeps its own per-IP budget. Every rejection
  logs exactly one line with the rate key, limit/window and cumulative
  rejection count; `/readyz` exposes the same counters.
- **Trusted forwarding chain.** Forwarding headers are believed only when the
  direct peer is in `ROUTER_TRUSTED_PROXIES`; the client address is the
  rightmost untrusted hop in `X-Forwarded-For`, never its leftmost value. The
  UI relay preserves the inbound `X-Forwarded-For`, and the UI pod must be in
  the trusted CIDR, so auth/audit lines resolve the real client rather than a
  pod IP.

## Surface

`GET /healthz`, `/health` (liveness), `GET /readyz` (readiness),
`POST /api/auth/login`, `POST /api/auth/logout`, `GET /api/auth/session`, and
everything else proxied to the gateway (`/api/*` prefix stripped). The session
response carries the signed-in `username` and the cookie's `expires_at`, which
the dashboard's `/settings` page reports without decoding the cookie. Login is
rate-limited per IP; proxied requests have separate per-operator read and
mutation sliding windows. Probes are unauthenticated. Gateway `GET /stream` is
the SSE transport route used by the gate and the UI's live-update path;
conversation views treat SSE as primary and poll only while the stream is
down.

## Engine-path watchdog (MAQ-524)

The router also owns the engine-reachability alarm because it is the one
always-on component outside the engine. With a Telegram target configured it
probes `ROUTER_UPSTREAM_URL` + `/healthz` through the tunnel every
`ROUTER_ENGINE_WATCH_INTERVAL` (default 60 s). Two consecutive failures send
exactly one Pipeline-topic note (`Engine unreachable since HH:MM`); the first
successful probe sends exactly one recovery note and closes the episode.
Continuing failures stay silent, a later outage after recovery alerts again,
and a failed Telegram send is retried on the next tick. The watchdog is
disabled unless both `ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN` and
`ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID` are set; `..._THREAD_ID` targets the
Pipeline topic. The engine process itself is additionally supervised by the
barceloneta drop-in [`scripts/systemd/maquinista-restart.conf`](../scripts/systemd/maquinista-restart.conf)
(`Restart=always`, `RestartSec=5s`).

## Config and deployment

`ROUTER_UPSTREAM_URL` is the gateway's **public tunnel hostname**, not an
engine LAN address: moving the engine (MAQ-90) re-points the tunnel and leaves
the router unchanged. Other values: `ROUTER_UPSTREAM_TOKEN`,
`ROUTER_SESSION_SECRET`, `ROUTER_IDENTITY_SECRET` (shared HMAC key for the
verified identity header; required by `ROUTER_AUTH_MODE=identity`),
`ROUTER_OPERATORS` (JSON, mountable file), `ROUTER_TRUSTED_PROXIES`,
`ROUTER_AUTH_MODE`, `ROUTER_RATE_LIMIT_PER_MIN` (read/poll budget per operator,
default 600), `ROUTER_MUTATION_RATE_LIMIT_PER_MIN` (mutating-request budget per
operator, default 120), `ROUTER_LOGIN_RATE_LIMIT_PER_MIN` (per-IP login budget,
default 60). Deployment manifests and the public gate live in
[`maquinista-router/deploy/`](../maquinista-router/deploy/):
Deployment + Service + traefik Ingress on the interim sslip.io hostname.

The k8s ingress gives the router `/api`, `/healthz`, `/readyz` on the public
host; MAQ-88 adds the UI Deployment on `/` of the same hostname.
