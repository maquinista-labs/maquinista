# Heal MAQ-440 — stalled pending_approval MAQ-436 recovered onto PR #231

## Finding

Doctor card MAQ-440 (`operator_cards` row 630, kind
`doctor_stalled_no_artifact`, filed by the state-vs-artifact sweep, MAQ-321):
pipeline task `e6cb213e-785f-4dff-9efb-5c3723467828`
(`[MAQ-436] Resolver spawns implementors for a task that already has an OPEN
PR (no dedup)`) sat `pending_approval` with `pr_url` NULL and no live `agents`
row. Worktree: `/home/barceloneta/code/maquinista.maq436`. Latest freeze
class: `silent_success`; review round cap 3 reached.

## Diagnosis

The task was not abandoned work. Its guest implementor and fixers had pushed
three commits (`493c9ad`, `fc5f891`, `bd5160b` on the pre-heal branch) to
`origin/maq436`, but the host worktree still sat at the spawn base `d0780a7`
and no PR was ever opened. The review loop reached its round cap because each
round left a real state-machine regression:

- r1: `taskHasOpenPR` treated `pr_state` NULL/empty as open, which would
  neutralize the re-dispatch transitions that clear `pr_state` to request a
  fresh implementation.
- r2: the dedup ran before the MAQ-13 worktree guard, stranding a
  worktree-less open-PR task in `review`; `arch/pipeline.md` also contradicted
  the shipped semantics.
- r3: the dedup routed *any* ready task with an open PR to `review`, but every
  review consumer (review dispatch, liveness, the doctor's stalled sweep) is
  pipeline-scoped. A non-pipeline task can legitimately reach `ready` with
  `pr_state='open'` (guest completion stamps the PR without a status flip,
  then a stale-claim reap requeues it); routing it to `review` would strand it.

## Resolution

1. Recovered the pushed artifact by resetting the host worktree to
   `origin/maq436`, preserving the three prior commits.
2. Fixed the remaining r3 blocker: dedup to `review` now requires a
   ticket-mapped (pipeline) task; non-pipeline tasks keep the legacy
   fresh-spawn path. A live `merge_queue` entry still routes to
   `ready_to_merge`, which is not ticket-scoped.
3. Aligned the dedup transition with the other review-entry transitions by
   stamping `done_at = NOW()`, so review dispatch-failure accounting starts a
   fresh episode instead of inheriting stale markers.
4. Added `TestDispatchOne_OpenPRNonPipelineSpawns` and extended the existing
   open-PR/NULL-state/worktree/live-merge coverage; updated `arch/pipeline.md`
   to match the shipped semantics.
5. Rebased onto `origin/main` (`60b1b0f`), proved `go build ./...`,
   `go vet ./...`, and `go test ./internal/taskscheduler/...` green, pushed
   `9be1f5c`, and opened **PR #231** with the required title case and
   `## What?` / `## Why?` body citing MAQ-436.
6. Stamped the target task through the typed verb
   `maquinista tasks set-pr`; MAQ-436 now sits `review` with
   `pr_url=https://github.com/maquinista-labs/maquinista/pull/231` and
   `pr_state=open`, so the doctor card's premise no longer holds.

No SQL write touched `tasks`, `agents`, `operator_cards`, or `merge_queue`;
state reads are read-only SELECTs.
