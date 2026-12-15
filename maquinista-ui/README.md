# maquinista-ui

The `maquinista-ui` slice (ADR-0019): the dashboard's Next.js app extracted
from the old `internal/dashboard/web` directory.

This slice owns its dependencies, lockfile, lint, unit tests, and standalone
build. It must not import agent Go code. It is stateless and talks REST/SSE
to `maquinista-router` only; the UI tier holds no database credentials.
Server Components and the browser both use the router HTTP API
(`MAQUINISTA_ROUTER_URL` on the server side; the browser uses the same-origin
`/api/*` routed by ingress, or the catch-all proxy for embedded/local runs).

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

## Embedding during migration

The agent binary still embeds this app until MAQ-89 decommissions the serve
path. Root `make build` runs the standalone build here, copies `public/` and
`.next/static/` into `.next/standalone/`, stamps the bundle with
`SOURCE.sha` (a content fingerprint of the tracked UI sources), packages that
directory into `internal/dashboard/standalone.tgz`, then links the agent
binary with `//go:embed`. `SKIP_DASHBOARD=1 make build` reuses the committed
tarball only when its stamp matches the sources.

Node 22+ is required to rebuild the bundle (see `.nvmrc` / `.tool-versions`):

```sh
make dashboard-check    # verify committed tgz matches the UI sources
make dashboard-repack   # rebuild + restamp the tgz
```

`src/app/api/[...path]` is a thin proxy to `maquinista-router`; it contains no SQL
and no direct database client. The canonical dashboard endpoints live in the
gateway (MAQ-87).
