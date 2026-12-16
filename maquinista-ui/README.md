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

## Visual evidence gate (MAQ-376)

The e2e suite is also the dashboard's visual-evidence generator. Every run of
the gate captures the seven operator routes in both existing Playwright
projects (`chromium-desktop` and `mobile-safari`):

```
/  /jobs  /operator  /agents  /agents/[id]  /inbox  /auth
```

That is 7 routes × 2 viewports = 14 PNGs per run. Capture is deterministic:
fixtures are seeded from a frozen clock (`2026-12-16T12:00:00Z`), animations
and transitions are disabled, the caret is hidden, and runtime-only chrome
(uptime/pid) is masked. Two runs on an unchanged tree must produce a pixel
diff of exactly `0.00%`.

```bash
make e2e-visual          # capture + compare; non-zero on regression
make e2e-visual-update   # explicit baseline refresh (human-run only)
make e2e-visual-report   # append/replace the PR body's ## Evidence block
E2E_VIDEO=1 make e2e-visual   # also record the four key flows (webm)
```

Committed baselines live at
`maquinista-ui/tests/e2e/__screenshots__/<project>/<route>.png`. A normal run
**never** writes them; only `make e2e-visual-update` does. The baseline change
is then part of the PR diff and is reviewable like code.

Each run writes plain files under
`maquinista-ui/tests/e2e/.artifacts/<sha>/`:

```
screens/<project>/<route>.png
diff/<project>/<route>.png          # only for changed routes
videos/<project>/<flow>.webm        # only with E2E_VIDEO=1
visual-manifest.json
```

`visual-manifest.json` has one row per route (`project`, `route`, `sha`,
`ratio`, `status` = `pass|changed|new`) plus the video list. A route above the
**0.10%** pixel threshold fails with a message naming
`project | route | pixels | diff-path`. `make e2e-visual-report` embeds the
manifest in the PR body as `<!-- visual-manifest:<base64> -->`; the pipeline
reviewer/merge gate requires that marker for any PR touching
`maquinista-ui/**`, and a `changed`/`new` route must be fixed or explicitly
baselined in the same PR before it can merge.

Runtime: `make e2e-visual` is bounded at **6 minutes** cold on `barceloneta`
(including the disposable Postgres fixture and Next standalone build). Measure
it locally with `time make e2e-visual`; the number above is the ceiling the
gate is reviewed against, not a per-machine promise.

The comparator's discrimination sensor is a Vitest case
(`tests/unit/visual.test.ts`): moving a block by **2 px** must yield a non-zero
diff above the threshold, while the identical image yields exactly `0`.
