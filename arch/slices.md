# Monorepo slices

The repo is a monorepo with three vertical slices (ADR-0019). They are
independently buildable; only `maquinista-agent` carries the database.

| Slice | Path | Build unit | Runtime role |
|---|---|---|---|
| `maquinista-ui` | [`maquinista-ui/`](../maquinista-ui/) | Next.js app, own `package.json` / lockfile | Stateless UI; REST + SSE to the router |
| `maquinista-router` | [`maquinista-router/`](../maquinista-router/) | Go module, own `go.mod` | Thin edge: operator auth, rate limit, gateway proxy/SSE passthrough |
| `maquinista-agent` | repo root (`.`), including `cmd/`, `internal/` | Root Go module, own `go.mod` | Engine: orchestrator, bot, pipeline, gateway, sandbox, Postgres |

## `maquinista-agent` mapping (no physical move)

The agent slice **is the existing root Go module**. Its import path remains
`github.com/maquinista-labs/maquinista/...` — no rewrite, no `internal/`
directory move. The path is the boundary; the slice label is documentation,
not a second copy of the code.

Physical relocation of `internal/` into a `maquinista-agent/` directory was
rejected in ADR-0019 (option C): ~90 tmux call sites plus pipeline churn
mid-R-series. Revisit only after the ADR-0016 R-series lands.

## Dashboard migration seam

Until MAQ-89 decommissions the embedded serve path, the root binary keeps
serving the dashboard exactly as before:

```
maquinista-ui/src  --npm build-->  maquinista-ui/.next/standalone
        │                                    │
        │                          make packages the tarball
        │                                    ▼
        └──── build output source ──▶ internal/dashboard/standalone.tgz
                                             │ //go:embed
                                             ▼
                                   maquinista-agent binary
```

`internal/dashboard/embed.go` still embeds `standalone.tgz`; `make build`
builds the UI slice and refreshes that tarball before linking the agent
binary when the tracked source fingerprint differs from the tarball's
`SOURCE.sha` stamp. `SKIP_DASHBOARD=1 make build` keeps using the committed
tarball but refuses when it is stale (`make dashboard-check`). Binary
behavior and the `dashboard start` extraction path are unchanged.

The embedded `src/app/api/*` route handlers are now a catch-all proxy to
`maquinista-router`; Server Components fetch through the router as well. MAQ-87
has landed the complete gateway dashboard surface (every route mirrored;
`dashboard:read` / `dashboard:act`), so neither the UI nor the router holds a
DSN or a database client. MAQ-88 removes the DSN from the UI deployment;
MAQ-89 decommissions the embedded serve path.

## Gates

| Gate | Command |
|---|---|
| Agent (unchanged) | `make test` / `make vet` |
| UI lint | `make ui-lint` |
| UI build | `make ui-build` (or `make build` for the packaged artifact) |
| UI bundle freshness | `make dashboard-check` (content hash vs `SOURCE.sha`) |
| Router | `make router-test` |

`make ci` runs all three in sequence for a local pre-push check. The pipeline
harness runs the same per-slice targets independently; the agent gate remains
the unchanged `make test` + `make vet`.

## Go workspace

`go.work` joins the two Go modules for root-level tooling, so an explicit
path into the router slice resolves from the repo root:

```
go test ./maquinista-router
```

Each module still owns its own `go.mod` (and stays independently
buildable/deployable); the workspace only removes the “outside main module”
edge for commands run from the repo root. The merge gate's module-aware legs
(`goModuleRoots` / `touchedModules`) do not depend on it — they address each
module explicitly.
