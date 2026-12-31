# Deploy maquinista-router on brisakube

Implements ADR-0020 Fase 1 / ADR-0019 M1. The router is a stateless
Deployment (exactly 1 replica, `Recreate` rollouts), a ClusterIP Service, and
a traefik Ingress on the interim sslip.io hostname. It reaches the engine-side
gateway through the Cloudflare tunnel; only the gateway touches Postgres.

The single-replica constraint is deliberate: logout revocation is an in-memory
denylist, so a second pod (or a rolling-update surge pod) could still accept a
cookie that another pod has revoked. Scaling out requires a shared revocation
store first.

## 0. Engine-side tunnel

The named tunnel from MAQ-84 stays on the engine host. Add a second published
hostname on that tunnel for the gateway, with service
`http://127.0.0.1:8901` (the gateway's listen address):

```
gateway.<engine-public-ip-with-dashes>.sslip.io  ->  http://127.0.0.1:8901
```

No inbound firewall rule is opened. The router's upstream is this public
hostname, never an engine LAN address, so moving the engine (MAQ-90) means
re-pointing the tunnel only.

## 1. Router secret

The router holds no DB credential. It receives the gateway token and the
operator credentials that the dashboard's password flow already uses.

Generate the operator JSON from the live `operator_credentials` table (run on
the engine host, where the DB lives):

```sh
# Run on the engine host with that host's Postgres DSN environment; the
# router itself never receives this credential.
psql "$ENGINE_DB_DSN" -Atc \
  "select json_agg(json_build_object('username',username,'salt',salt,'hash',pbkdf2_hash,'iter',iter))
     from operator_credentials"
```

Mint the router's own gateway token from the engine host:

```sh
./maquinista gateway token add router --scopes dashboard:read,dashboard:act
# prints mqn_<48 hex> once; store it only in the k8s Secret.
# /stream accepts dashboard:read, so these two scopes are sufficient for
# the UI's REST + SSE surface (add inbox:write etc. only if the router is
# also used as an external-client edge).
```

Create the Secret (replace every value; never commit it):

```sh
export ROUTER_UPSTREAM_URL='https://gateway.46-225-43-58.sslip.io'
export ROUTER_UPSTREAM_TOKEN='mqn_...'
export ROUTER_SESSION_SECRET="$(openssl rand -hex 32)"
# Only needed for ROUTER_AUTH_MODE=identity; the gateway must carry the same
# value as MAQUINISTA_GATEWAY_IDENTITY_SECRET.
# export ROUTER_IDENTITY_SECRET="$(openssl rand -hex 32)"
# Traefik's pod source range (k3s default pod CIDR); adjust to the cluster's
# actual pod network so X-Forwarded-For is trusted hop by hop, not blindly.
export ROUTER_TRUSTED_PROXIES='10.42.0.0/16'
# Optional budgets (defaults: 600 reads / 120 mutations / 60 login attempts).
# export ROUTER_RATE_LIMIT_PER_MIN='600'
# export ROUTER_MUTATION_RATE_LIMIT_PER_MIN='120'
# export ROUTER_LOGIN_RATE_LIMIT_PER_MIN='60'
# Optional MAQ-524 engine-path watchdog (both token+chat required; absent = off).
# Reuse the engine's bot token and the Pipeline topic coordinates.
# export ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN='...'
# export ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID='-100...'
# export ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID='...'
export ROUTER_OPERATORS='[{"username":"...","salt":"...","hash":"...","iter":600000}]'

kubectl create secret generic maquinista-router \
  --from-literal=ROUTER_UPSTREAM_URL="$ROUTER_UPSTREAM_URL" \
  --from-literal=ROUTER_UPSTREAM_TOKEN="$ROUTER_UPSTREAM_TOKEN" \
  --from-literal=ROUTER_SESSION_SECRET="$ROUTER_SESSION_SECRET" \
  ${ROUTER_IDENTITY_SECRET:+--from-literal=ROUTER_IDENTITY_SECRET="$ROUTER_IDENTITY_SECRET"} \
  ${ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN:+--from-literal=ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN="$ROUTER_ENGINE_WATCH_TELEGRAM_TOKEN"} \
  ${ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID:+--from-literal=ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID="$ROUTER_ENGINE_WATCH_TELEGRAM_CHAT_ID"} \
  ${ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID:+--from-literal=ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID="$ROUTER_ENGINE_WATCH_TELEGRAM_THREAD_ID"} \
  --from-literal=ROUTER_TRUSTED_PROXIES="$ROUTER_TRUSTED_PROXIES" \
  --from-literal=ROUTER_OPERATORS="$ROUTER_OPERATORS"
```

`ROUTER_OPERATORS` may instead be mounted as a file and referenced with
`ROUTER_OPERATORS_FILE`. The JSON objects are compatible with the existing
PBKDF2 hash/salt (salt is the hex text, used as UTF-8 bytes).

The optional `ROUTER_ENGINE_WATCH_*` pair turns on the engine-path watchdog:
the router probes the gateway's public `/healthz` every 60 s and sends one
Pipeline-topic alert after two consecutive failures, then one recovery note on
the first success. See the router README for the full variable list. The engine
host additionally installs `scripts/systemd/maquinista-restart.conf` so a
crashed daemon restarts itself (arch/deploy.md).

## 2. Image + manifests

```sh
# build/publish the slice image (CI publishes the same tag)
docker build -t ghcr.io/maquinista-labs/maquinista-router:latest maquinista-router
docker push ghcr.io/maquinista-labs/maquinista-router:latest

# edit the host IP in deploy/ingress.yaml first
kubectl apply -k maquinista-router/deploy
kubectl -n default rollout status deployment/maquinista-router
```

The manifests assume cert-manager's `letsencrypt-prod` ClusterIssuer (the
brisar pattern) and `ingressClassName: traefik`. If brisakube issues the
sslip.io cert manually, keep the ingress `tls` block and pre-create
`maquinista-edge-tls`. MAQ-91 changes only the ingress host to
`maquinista.brisadigital.com`.

## 3. Gate (public HTTPS -> router -> tunnel -> gateway)

```sh
export ROUTER_URL='https://maquinista.46-225-43-58.sslip.io'
export ROUTER_USERNAME='...'
export ROUTER_PASSWORD='...'
maquinista-router/deploy/gate.sh
```

The script checks both probes, rejects an unauthenticated API call, logs in
through the router, proxies an authenticated dashboard REST request
(`/api/kpis`, which requires the router token's `dashboard:read` scope), and
holds an SSE connection long enough to receive a frame/keepalive. The router strips the
browser `/api` prefix, so `/api/healthz` reaches the gateway's unauthenticated
`/healthz` and `/api/stream` reaches the gateway's authenticated SSE `/stream`.
Run the gate from outside the tailnet (or via the public URL) so the tunnel
leg is real.

## Local smoke test

```sh
cd maquinista-router
go test ./...
ROUTER_UPSTREAM_URL=http://127.0.0.1:8901 \
ROUTER_AUTH_MODE=none \
go run .
curl -sS http://127.0.0.1:8080/readyz
```

`ROUTER_AUTH_MODE=password` requires `ROUTER_OPERATORS` (or the single
`ROUTER_OPERATOR_USERNAME` + `ROUTER_OPERATOR_PASSWORD_HASH` + salt set), and
`ROUTER_SESSION_SECRET` for a stable session key across router restarts.
