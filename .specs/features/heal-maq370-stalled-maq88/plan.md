# Heal MAQ-370 — stalled pending_approval MAQ-88 (UI deployment recovered as PR #185)

## Finding

Doctor card MAQ-370 (`operator_cards` row 572, kind
`doctor_stalled_no_artifact`, filed 23:41 CET 14/12 by the state-vs-artifact
sweep, MAQ-321): pipeline task `9473a5eb-20b8-431d-96da-dde2df6be75a`
(`[MAQ-88] maquinista-ui standalone deployment on brisakube`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. The newest
freeze was classified `true_freeze`; the task had been in that state since
21:21 CET after three watchdog respawns were spent.

## Diagnosis

All four implementor rounds worked in the guest and none of them landed a
host-visible commit. The host worktree
`/home/barceloneta/code/maquinista.maq88` was clean at `d579689` (the spawn
base), branch `maq88` had no task commit, and the task context contains only
watchdog observations — no implementor `result` and no reviewer verdict.

The retained guest transcripts show the same failure each round: a full
read/implementation cycle followed by a provider `Connection error` during
`npm ci` or shortly after. The rounds converged on the same design, but with
different boundaries:

- **r2** (the recovered base) recognized the MAQ-87 dependency, read the
  dashboard endpoints from `origin/maq87`, and implemented only the MAQ-88
  delta: a stateless UI tier whose page loaders and `/api/*` handlers proxy
  through `ROUTER_URL` to the router, with the embedded binary's direct
  Postgres path retained as the documented MAQ-89 fallback. It also wrote the
  standalone image, k8s manifests, public gate script, and arch/docs sync.
- r1/r3/r4 independently re-implemented MAQ-87's gateway dashboard surface
  inside the MAQ-88 branch (and r4 removed the embedded fallback). That
  duplicates the parent task, conflicts with PR #174, and crosses the MAQ-89
  boundary, so it was not the recovery base.

There was no committed tree to recover, only guest tool calls. r2's successful
`cat`/`node` mutations are deterministic and were replayed onto the spawn
base after fast-forwarding branch `maq88` to current `origin/main`
(`a458e2c`).

## Resolution

Taken through the card's re-open arm to the intended artifact (typed verbs
only; no SQL writes to `tasks`, `agents`, or `merge_queue`):

1. Fast-forwarded `maq88` from the spawn base `d579689` to current
   `origin/main` (`a458e2c`) so the round resumes on a mergeable base.
2. Replayed r2's successful filesystem mutations onto that tree:
   `src/lib/router.ts` (hop-by-hop-safe proxy + SSE passthrough),
   `src/lib/server-data.ts` (server-component loader with embedded fallback),
   the `proxyToRouter` guard in every `/api/*` handler, the four page loaders,
   `Dockerfile` + `.dockerignore`, the `deploy/` Deployment/Service/Ingress/
   kustomization/gate script/README, and the `arch/` + `maquinista-ui/README`
   documentation. No content was invented; exploratory reads and the failed
   `python3` attempt were not replayed.
3. Rebuilt and tested the UI tier with Node 22: `npm ci`, `npm test` →
   **13 files / 95 tests passed**, `npm run build` → standalone output built,
   `make dashboard-repack` → bundle \+ `SOURCE.sha` stamped
   `1d028a8fa0f39de38b745d23453c7fae00415ac8459187213cda3a96ba302f05`,
   `make dashboard-check` → source matches bundle.
4. Ran the touched Go suites: `go test ./internal/dashboard
   ./internal/gateway ./cmd/maquinista` → all `ok`.
5. Committed as `9362184` (`[MAQ-88] Stateless maquinista-ui deployment on
   brisakube`), pushed branch `maq88`, opened PR **#185** with the required
   title case and `## What?` / `## Why?` body, then recorded it with
   `maquinista tasks set-pr` → target task `review | pr_url | pr_state=open`.

`maquinista tasks release` found no live implementor row (already retired);
`tasks mark-review` confirmed the artifact state. The doctor card's
auto-resolution arm (`pr_url` lands / task leaves the state) is now true; the
card remains open only until the next sweep observes it.

## Why the class fix is not here

The card explicitly forbids auto-repair: "the fix leg is the merger-phase
state transition (P-01); this card's whole job is to make the silent skip
loud." The freeze watchdog, respawn budget, and `pending_approval` park all
behaved as designed. This heal restores the specific artifact; it does not
add a competing stall-watching leg.

## arch/ impact

PR #185 updates `arch/dashboard.md` (deployed UI tier + zero-credential
boundary), `arch/router.md` (UI Deployment on `/` of the shared hostname),
and `arch/slices.md` (MAQ-88 deployment, MAQ-89 still owns removing the
embedded fallback). This dossier adds no structural change of its own.
