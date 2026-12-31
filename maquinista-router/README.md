# maquinista-router

The UI tier's only backend and thin edge (ADR-0019 / ADR-0020).

```text
browser --HTTPS--> k8s ingress (traefik)
                       │ /api/*, /healthz, /readyz
                       ▼
              maquinista-router (this slice)
                 operator cookie session
                 rate limit + access log
                       │ HTTPS through the Cloudflare named tunnel
                       ▼
              gateway (engine host, mqn_ token)
                       │
                       ▼
                    Postgres
```

It holds **zero database credentials** and **zero business logic**. Operator
credentials arrive as a mounted secret (same PBKDF2 salt/hash/iter as
`operator_credentials`); the router's upstream credential is its own `mqn_`
token with `dashboard:read` / `dashboard:act` scopes (minted in MAQ-87).

## Surface

| Endpoint | Auth | Behaviour |
|---|---|---|
| `GET /healthz`, `/health` | none | liveness probe |
| `GET /readyz` | none | readiness probe |
| `POST /api/auth/login` | none (rate-limited) | verify operator password, set stateless signed cookie |
| `POST /api/auth/logout` | none | clear cookie |
| `GET /api/auth/session` | cookie | `{username, expires_at}` or 401 |
| everything else | operator cookie | reverse proxy to `ROUTER_UPSTREAM_URL`, `Authorization: Bearer <router mqn_>` |

The proxy strips incoming `Cookie` / `Authorization` before forwarding and
maps the browser's `/api/*` surface onto the gateway's canonical prefix-free
routes (`/api/healthz` → `/healthz`, `/api/stream` → `/stream`). In
`password`/`identity` modes it also strips any browser-supplied
`X-Maquinista-Identity` and re-adds the value from the verified session, signed
with `ROUTER_IDENTITY_SECRET` as `X-Maquinista-Identity-Signature`, so the
gateway audits a real (non-forgeable) identity rather than a client claim.
`FlushInterval=-1` gives SSE immediate passthrough; there is no separate SSE
endpoint on the router and no WriteTimeout on its HTTP server.

## Engine-path watchdog (MAQ-524)

The router is the one always-on component outside the engine, so it also owns
the engine-reachability alarm. When a Telegram target is configured it probes
the gateway's public `ROUTER_UPSTREAM_URL` + `/healthz` (through the tunnel) at
`ROUTER_ENGINE_WATCH_INTERVAL` (default 60 s). Two consecutive failures open
one outage episode and send one Pipeline-topic note (`Engine unreachable since
HH:MM`); the first successful probe sends one recovery note and closes the
episode. Further failures in the same episode stay silent, and a later outage
after recovery alerts again. A failed Telegram send is retried on the next
tick, so the alarm is not swallowed.

The engine process itself must also self-heal: barceloneta installs
[`scripts/systemd/maquinista-restart.conf`](../scripts/systemd/maquinista-restart.conf)
as a drop-in so a crash restarts the daemon (`Restart=always`). The watchdog
covers the remaining cases the process supervisor cannot: a wedged engine,
a broken tunnel, or a host outage.

## Configuration

| Env | Default | Meaning |
|---|---|---|
| `ROUTER_LISTEN` (or `MAQUINISTA_ROUTER_ADDR`) | `:8080` | listen address |
| `ROUTER_UPSTREAM_URL` | required | gateway public origin (tunnel hostname) |
| `ROUTER_UPSTREAM_TOKEN` | — | router's `mqn_` token, sent as Bearer |
| `ROUTER_AUTH_MODE` | `password` | `password`, `identity`, or `none`. `identity` is the MAQ-383 membership path: it uses the same signed session gate and forwards the verified username upstream as a signed `X-Maquinista-Identity`; password stays the credential fallback |
| `ROUTER_OPERATORS` / `ROUTER_OPERATORS_FILE` | — | JSON array (or one object) of `{username,salt,hash,iter}` |
| `ROUTER_OPERATOR_USERNAME`, `_SALT`, `_PASSWORD_HASH`, `_ITER`, `_PASSWORD` | — | single-operator fallback |
| `ROUTER_SESSION_SECRET` | random per process | HMAC key for session cookies; set for a stable key across restarts |
| `ROUTER_IDENTITY_SECRET` | — | Shared HMAC key for signing `X-Maquinista-Identity`; must match the gateway's `MAQUINISTA_GATEWAY_IDENTITY_SECRET`; required in `identity` mode |
| `ROUTER_COOKIE_SECURE` | `true` | Secure cookie flag |
| `ROUTER_RATE_LIMIT_PER_MIN` | `600` | read/polling requests per authenticated operator (IP for unauthenticated/hosted traffic) |
| `ROUTER_MUTATION_RATE_LIMIT_PER_MIN` | `120` | mutating requests (non-GET/HEAD/OPTIONS) per authenticated operator, separate from polling so a GET storm cannot starve the composer |
| `ROUTER_LOGIN_RATE_LIMIT_PER_MIN` | `60` | login attempts per IP |
| `ROUTER_TRUSTED_PROXIES` | none | comma-separated ingress CIDRs/IPs allowed to set `X-Forwarded-For`; empty trusts the direct peer only |
| `ROUTER_ENGINE_WATCH_URL` | `ROUTER_UPSTREAM_URL` + `/healthz` | engine health probe target; override only for a different end-to-end probe |
| `ROUTER_ENGINE_WATCH_INTERVAL` | `60s` | probe cadence (duration or seconds) |
| `ROUTER_ENGINE_WATCH_FAILURES` | `2` | consecutive failures before the one outage alert |
| `ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN` | — | bot token for the Pipeline-topic alert (with the chat id; absent = watchdog disabled) |
| `ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID` | — | Telegram chat id that owns the Pipeline topic |
| `ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID` | — | Pipeline topic's `message_thread_id` |

Generate `ROUTER_OPERATORS` from the existing table:

```sh
# On the engine host, using that host's Postgres DSN environment:
psql "$ENGINE_DB_DSN" -Atc \
  "select json_agg(json_build_object('username',username,'salt',salt,'hash',pbkdf2_hash,'iter',iter))
     from operator_credentials"
```

## Build / test

```sh
cd maquinista-router
go test ./...
go run .
# GET http://127.0.0.1:8080/healthz
```

Deployment: [`deploy/`](deploy/) — Deployment + Service + traefik Ingress for
brisakube, plus the public auth/proxy/SSE gate script.
