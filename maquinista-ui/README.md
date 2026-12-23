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

The plan above is design-only: that card changes no `src/**` files;
implementation cards (for example MAQ-453 tokens) do.

## Design tokens

[`DESIGN.md`](./DESIGN.md) is the owned token artifact for this slice (MAQ-453,
ADR-0028 UI-3): Colors, Typography, Layout, Elevation, Shapes, Components for a
dark-first ops surface. The Tailwind 4 implementation lives in
[`src/app/tokens.css`](./src/app/tokens.css), imported by `globals.css`; the
few concrete theme colours used outside CSS (document `themeColor`, PWA
manifest) live in [`src/lib/design-tokens.ts`](./src/lib/design-tokens.ts).
Component code uses semantic utilities (`bg-card`, `text-status-success`), not
palette literals.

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
the gate captures the twelve dashboard routes in both existing Playwright
projects (`chromium-desktop` and `mobile-safari`):

```
/  /jobs  /operator  /agents  /agents/[id]  /agents/[id]?tab=artifacts
/channels  /channels/[slug]  /dms/[id]  /inbox  /auth  /tasks/[id]
```

That is 12 routes × 2 viewports = 24 PNGs per run. Capture is deterministic:
fixtures are seeded from a frozen clock (`2026-12-16T12:00:00Z`), animations
and transitions are disabled, the caret is hidden, and runtime-only chrome
(uptime/pid and the host overlay store) is masked. Two runs on an unchanged
tree must produce a pixel diff of exactly `0.00%`.

```bash
make e2e-visual          # capture + compare; non-zero on regression
make e2e-visual-update   # explicit baseline refresh (human-run only)
make e2e-visual-report   # append/replace the PR body's ## Evidence block
E2E_VIDEO=1 make e2e-visual   # also record the four key flows (webm)
```

Baselines live at
`maquinista-ui/tests/e2e/__screenshots__/<project>/<route>.png`. A normal run
**never** writes them; only `make e2e-visual-update` does. The baseline change
is then part of the PR diff and is reviewable like code. The baselines are
captured by an explicit update run on a host with Docker and the Playwright
browsers. Until that reviewed baseline set is committed,
`e2e-visual` is intentionally **not** part of `make ci`: a clean checkout has
no baselines and must not report a false green.

Each run writes plain files under
`maquinista-ui/tests/e2e/.artifacts/<sha>/`:

```
screens/<project>/<route>.png
diff/<project>/<route>.png          # only for changed routes
videos/<project>/<flow>.webm        # only with E2E_VIDEO=1
visual-manifest.json
```

`visual-manifest.json` has one row per route (`project`, `route`, `sha`,
`ui_tree`, `ratio`, `status` = `pass|changed|new`) plus the video list. The
`ui_tree` is a digest of the committed `maquinista-ui` source listing with
`tests/e2e/.artifacts/` and `tests/e2e/__screenshots__/` excluded, so the
report can publish screenshots, videos and a baseline refresh without moving
the binding it embeds. A route
above the **0.10%** pixel threshold fails with a message naming
`project | route | pixels | diff-path`; at or below it is treated as
anti-aliasing jitter regardless of the status label. `make e2e-visual` then
runs `scripts/visual-verify.mjs`, which refuses a partial matrix (the full
12 routes × 2 projects is required) or a manifest whose `ui_tree` does not match
the committed `maquinista-ui` source tree. `make e2e-visual-report` embeds the manifest
in the PR body as `<!-- visual-manifest:<base64> -->` and commits the
changed/new screenshots, diffs, flow videos and referenced baselines under
`.artifacts/<sha>/` to the PR branch so the raw links render inline;
`NO_PUBLISH=1 make e2e-visual-report` (or `node scripts/visual-report.mjs
--dry-run`) inspects the body without moving the branch. The pipeline
reviewer/merge gate requires that marker for any PR touching
`maquinista-ui/**`, binds its `ui_tree` to the gated source tree, and rejects any
route above the pixel budget until it is fixed or explicitly baselined in the
same PR.

Runtime: `make e2e-visual` is bounded at **6 minutes** cold on `barceloneta`
(including the disposable Postgres fixture and Next standalone build). Measure
it locally with `time make e2e-visual`; the number above is the ceiling the
gate is reviewed against, not a per-machine promise.

The comparator's discrimination sensor lives in the visual spec itself
(`visual evidence — discrimination sensor`): it drives the real `/agents`
tree, shifts the Fleet Pulse band by **2 px**, asserts the pixel diff exceeds the
threshold, then removes the shift and asserts the capture is back to exactly
`0` pixels. The Vitest case (`tests/unit/visual.test.ts`) additionally exercises
the PNG codec and comparator in isolation.
