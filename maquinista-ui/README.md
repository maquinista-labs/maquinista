# maquinista-ui

The `maquinista-ui` slice (ADR-0019): the dashboard's Next.js app extracted
from the old `internal/dashboard/web` directory.

This slice owns its dependencies, lockfile, lint, unit tests, and standalone
build. It must not import agent Go code. It is stateless and talks REST/SSE
to `maquinista-router` only; the UI tier holds no database credentials.
Server Components and the browser both use the router HTTP API
(`MAQUINISTA_ROUTER_URL` on the server side; the browser uses the same-origin
`/api/*` routed by ingress, or the catch-all proxy for local runs).

## Design plan (UI v2)

The written plan and offline mockup board live in `docs/design/`:

- [`docs/design/dashboard-ui-v2.md`](../docs/design/dashboard-ui-v2.md) — route and component
  inventory, Brisar vs Muse/Grok comparison matrix, three options with one-way doors, and
  the decisions required before implementation.
- [`docs/design/dashboard-ui-v2-mockup.html`](../docs/design/dashboard-ui-v2-mockup.html) —
  single self-contained board with labeled A/B/C variants for the primary screens; open it
  locally, no network required.

Design final before code: this card changes no `src/**` files.

## Build / test

```bash
npm ci
npm run lint
npm test          # Vitest
npm run build     # emits .next/standalone/
```

From the repo root:

```bash
make ui-lint
make ui-build
make dashboard-web-test   # Vitest
make dashboard-e2e        # Playwright (Postgres fixture via Docker)
```

## Standalone build (MAQ-89)

The agent binary no longer embeds this app: MAQ-89 removed
`internal/dashboard/standalone.tgz`, the Go supervisor/proxy, and the
`maquinista dashboard start` command. This slice is built and deployed on its
own (Dockerfile + k8s manifests under `deploy/`); root `make build` builds only
the agent binary.

Node 22+ is required to build the UI (see `.nvmrc` / `.tool-versions`):

```sh
npm ci
npm run build     # emits .next/standalone/
node .next/standalone/server.js
```

`src/app/api/[...path]` is a thin proxy to `maquinista-router`; it contains no SQL
and no direct database client. The canonical dashboard endpoints live in the
gateway (MAQ-87).

## Stateless deployment (MAQ-88)

`deploy/` ships the brisakube Deployment + Service + Ingress. The Deployment
holds no DB credential: `ROUTER_URL` points at the in-cluster
`maquinista-router` Service, and the public Ingress sends `/api/*` to the
router while `/` serves this app. The router owns the operator session and
injects its own `mqn_` token upstream (MAQ-86/MAQ-87).

```sh
docker build -t ghcr.io/maquinista-labs/maquinista-ui:latest maquinista-ui
kubectl apply -k maquinista-ui/deploy
maquinista-ui/deploy/gate.sh   # public path + zero-DSN proof
```
