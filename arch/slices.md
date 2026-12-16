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

## Dashboard slice delivery (MAQ-89 complete)

The embedded serve path is gone. The agent binary no longer builds, embeds,
extracts, or serves the UI:

- `internal/dashboard` (embed/supervisor/tarball) and `internal/tunnel` were
  deleted.
- `maquinista dashboard start|stop|status|logs` was removed; top-level
  `start`/`stop`/`status`/`logs` cover the orchestrator only.
- `SKIP_DASHBOARD`, `make dashboard-check`, and `make dashboard-repack` no
  longer exist; `make build` links only the agent.
- The UI builds from `maquinista-ui/` (Dockerfile + `deploy/`) and runs as a
  stateless Deployment on brisakube. Its `/api/*` handlers and Server
  Components talk only to `maquinista-router`; the router forwards to the
  gateway with `dashboard:read` / `dashboard:act`.
- Telegram `/dashboard` opens the configured public URL
  (`MAQUINISTA_DASHBOARD_URL`); it no longer starts a server or tunnel.

Neither the UI nor the router holds a DSN or a database client. Postgres
remains reachable only from the engine (gateway + orchestrator).

## Gates

| Gate | Command |
|---|---|
| Agent (unchanged) | `make test` / `make vet` |
| UI lint | `make ui-lint` |
| UI build | `make ui-build` |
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
