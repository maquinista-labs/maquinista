# ADR-0019: Monorepo Vertical Slices — `maquinista-ui`, `maquinista-router`, `maquinista-agent`

- **Status:** Proposed (2026-12-06, owner directive — target architecture deck approved in chat)
- **Date:** 2026-12-06
- **Deciders:** repo owner
- **Scope:** repo layout and slice boundaries, the extraction path of the embedded dashboard, build/CI per slice. NOT the network/exposure topology (ADR-0020) and not any runtime behavior change by itself (the binary keeps serving the dashboard until the decommission task lands).
- **Depends on:** ADR-0009 Rev 2 (the dashboard already decided to split out of the binary into a standalone web app), ADR-0015 (gateway + `mqn_` tokens — the contract the UI tier will consume), ADR-0006 (provider seam untouched by this), ADR-0020 (edge topology; companion ADR)
- **Executes:** [target architecture deck](../plans/reference/target-architecture-deck.html) (3 pages, pt-BR, approved 2026-12-06) — Fases 1 and 2

## Context

Today the dashboard lives inside the Go binary: `web/` (Next.js) is built to a
standalone bundle and embedded via `go:embed internal/dashboard/standalone.tgz`
(`internal/dashboard/embed.go`), extracted at runtime, and served by a Go
supervisor on `127.0.0.1:8900` (`internal/dashboard/supervisor.go`; see
[arch/dashboard.md](../arch/dashboard.md), read 2026-12-06). The Next.js route
handlers connect **directly to Postgres** via `node-postgres` — there is no Go
API for the dashboard to call — which forces every deployment of the UI to
carry a DSN.

The owner's target architecture deck (2026-12-06) restructures the repo into
three vertical slices with independent deployability:

- **`maquinista-ui`** — the Next.js app (extracted from `web/` + the dashboard
  API-route code). Statelessness is the goal: no DSN, talks REST/SSE to the
  router only. Deploys as a stateless Deployment on brisakube (ADR-0020).
- **`maquinista-router`** — a new Go module; the UI's only backend. Thin edge:
  operator session auth, rate limiting, reverse proxy + SSE passthrough to the
  gateway. Holds zero DB credentials and zero business logic.
- **`maquinista-agent`** — the existing Go module (orchestrator, bot, pipeline,
  gateway, sandbox). Postgres remains the system of record; **only the gateway
  touches the database** on the UI path.

ADR-0009 Rev 2 (2026-10-09) already decided "the existing dashboard splits out
of the maquinista binary into a standalone web app"; this ADR is the layout
decision that executes it. The naming law from the deck: **`dashboard-ui` is
abolished — the slice is `maquinista-ui`**.

## Options Considered

| Option | Deployability | Atomic cross-slice change | Agent-core churn | Effort |
|---|---|---|---|---|
| **A. Monorepo, three slices (chosen)** | independent per slice | one commit/PR touches all three | zero (import paths unchanged) | ~10 d total |
| B. Multi-repo (three repos) | independent | needs 3 PRs + version pinning dance | zero | ~8 d + permanent version-tax |
| C. Monorepo, physical move of `internal/` → `maquinista-agent/` | independent | one PR | ~90 tmux call sites + pipeline modules churn mid-R-series | 10 d + regression risk |
| D. Keep embedded dashboard, add Go BFF inside the binary | none (UI tied to engine deploys) | n/a | small | ~4 d |

## Decision

**Option A.** Monorepo with three vertical slices; the agent core keeps its
import paths (`github.com/maquinista-labs/maquinista/internal/...` — the module
root IS `maquinista-agent`, documented, not moved).

Rejected:

- **B (multi-repo)** — we are a single-operator team; atomic cross-slice
  changes (gateway endpoint + router route + UI page in one PR) are the common
  case, and multi-repo turns each into three PRs plus a version dance. The
  version tax buys nothing at this team size.
- **C (physical move of `internal/`)** — directory churn is not a boundary;
  the import path already IS the contract. Moving `internal/` mid-R-series
  (ADR-0016 in flight, MAQ-64 open) risks the pipeline for zero behavioral
  gain. Revisit trigger below.
- **D (embedded forever / Go BFF)** — already rejected by ADR-0009 Rev 2; it
  pins UI releases to engine deploys and keeps the DSN requirement on every UI
  host.

### Slice contracts (normative)

1. **ui → router:** REST + SSE only. The UI never imports agent code and never
   holds a DSN. Shared types are duplicated deliberately (TS in `maquinista-ui`,
   Go in `maquinista-router`/gateway); the contract is the gateway API, not a
   shared types package.
2. **router → gateway:** HTTP with the router's own `mqn_` token (scopes
   `dashboard:read`, `dashboard:act` — minted in MAQ-87). The router adds
   operator-session auth + rate limiting; it adds no business logic (thin-edge
   law, mirroring the gateway's transport-only law in
   [arch/gateway.md](../arch/gateway.md)).
3. **gateway → Postgres:** the gateway stays the ONLY database client on the
   UI path. Dashboard routes that today SELECT directly (arch/dashboard.md
   "Key API routes") become gateway endpoints — thin read-only wrappers where
   possible; a route needing real logic goes into the agent core behind an
   endpoint, never into the gateway.
4. **Engine keeps embedding during migration:** `go:embed standalone.tgz`
   keeps working (embed reads the ui slice's build output) until MAQ-89
   decommissions the serve path. Binary behavior is unchanged until then.

### Phases → tasks (MAQ cards minted 2026-12-06)

- M0 scaffolding — **MAQ-85**
- M1 router v1 on brisakube — **MAQ-86**
- M2 gateway dashboard API (kill DB-direct) — **MAQ-87**
- M3 `maquinista-ui` standalone Deployment (zero-cred) — **MAQ-88**
- M4 cutover + decommission embedded serve path — **MAQ-89**
- M5 engine mobility drill — **MAQ-90** (with ADR-0020)
- M6 domain cutover + promotion — **MAQ-91** (with ADR-0020)

Fase 0 (public exposure, zero code before any of this) is ADR-0020 / MAQ-84.

**Known transitional state (accepted, scoped):** between M3 and M4 the
Deployment on brisakube temporarily carries the DSN to reach Postgres until
MAQ-87's gateway endpoints land; the zero-credential gate is MAQ-88's grep
proof. This window is deliberate — it decouples "UI in k8s" from "UI data
layer" so each ships independently.

## Effort Estimate

| Task | Effort |
|---|---|
| M0 scaffolding + CI | 1 d |
| M1 router v1 | 2 d |
| M2 gateway dashboard API | 3 d |
| M3 ui standalone deploy | 2 d |
| M4 decommission embedded | 1 d |
| M5 mobility drill | 0.5 d |
| M6 domain cutover + docs/promotion | 0.5 d |
| **Total** | **~10 dev days** |

**Load-bearing assumption to falsify first (MAQ-87):** every dashboard data
need can be served by thin gateway wrappers (SELECT-shaped) without pulling
business logic into the gateway. If a route cannot be a thin wrapper, it moves
into the agent core behind an endpoint — this is the assumption MAQ-87 tests
with the real route inventory from `web/src`.

## Revisit Triggers

1. MAQ-87 discovers a route that genuinely needs business logic → re-decide
   the split line (agent-core endpoint vs documented gateway exception).
2. SSE-over-router latency through the tunnel degrades the dashboard's
   real-time feel → consider colocating the router with the engine tier
   (topology change, ADR-0020 scope).
3. ADR-0016 R-series lands → re-evaluate the physical move of `internal/`
   (option C) once the pipeline stops churning.

## References

- Target architecture deck — `plans/reference/target-architecture-deck.html` (copied into the repo 2026-12-06; owner-approved in chat same day)
- [arch/dashboard.md](../arch/dashboard.md) — embedded-dashboard ground truth (read 2026-12-06)
- [arch/gateway.md](../arch/gateway.md) — gateway transport-only law (read 2026-12-06)
- ADR-0009 Rev 2 (2026-10-09) — standalone web app decision this executes
- ADR-0020 — edge & delivery topology (companion)
- `ADRs/README.md` — "ADRs are never deleted" law (read 2026-12-06)
