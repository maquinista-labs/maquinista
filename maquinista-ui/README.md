# maquinista-ui

The `maquinista-ui` slice (ADR-0019): the dashboard's Next.js app extracted
from the old `internal/dashboard/web` directory.

This slice owns its dependencies, lockfile, lint, unit tests, and standalone
build. It must not import agent Go code. In the target state it is stateless
and talks REST/SSE to `maquinista-router` only; MAQ-87/MAQ-88 remove the
current direct-Postgres route handlers and DSN.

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
`.next/static/` into `.next/standalone/`, packages that directory into
`internal/dashboard/standalone.tgz`, then links the agent binary with
`//go:embed`. `SKIP_DASHBOARD=1 make build` reuses the committed tarball.

`src/app/api/*` remains the current dashboard API-route code in this phase.
The API routes move behind gateway endpoints in MAQ-87, not into this slice's
build system.
