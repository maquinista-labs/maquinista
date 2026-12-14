# Heal MAQ-368 — stalled pending_approval MAQ-75 (guest work recovered and landed as PR #183)

## Finding

Doctor card MAQ-368 (`operator_cards` row 568, kind
`doctor_stalled_no_artifact`, filed 22:06:13 CET 14/12 by the state-vs-artifact
sweep, MAQ-321): pipeline task `2a3bc617-6ead-4d80-8deb-7ea591ba127e`
(`[MAQ-75] OC-3 (ADR-0017) — dashboard Operator view: "what do I owe the
machine" page`) sat `pending_approval` with `pr_url` NULL and no live
`agents` row. The task had been in that state since 21:47:50 CET.

## Diagnosis

**All four implementor rounds did the work in the guest; none of them ever
landed a host-visible commit.** The host worktree
`/home/barceloneta/code/maquinista.maq75` was clean at `6bfc863` (the spawn
base), branch `maq75` had no task commit, and `git reflog` showed no replay of
the guest edits. The task context contains only watchdog observations, no
implementor `result` and no reviewer verdict.

The retained guest transcripts tell the fuller story:

- `implementor-…` (round 1, 18:31): implemented the page/schema and reached
  `npm ci`, then the provider connection dropped.
- `implementor-…-r2` (19:05): reimplemented on the clean tree, reached
  `npm ci`, then dropped.
- `implementor-…-r3` (19:41): same pattern.
- `implementor-…-r4` (20:14): the most complete round — types/query, API
  route, page, client, nav, unit/e2e coverage, docs — reached `npm ci` and
  dropped. Its transcript ends with the same provider `Connection error`.

The watchdog recorded each stream as `true_freeze` (streamed then went
silent), retired the leg, requeued the claim, and after the third respawn
parked the task `pending_approval`. Because `pending_approval` is watched by
no dispatch leg and `pr_url` can never materialize on its own, the doctor
carded the pair.

There was no committed tree to recover, only the guest tool calls. The r4
transcript retains every successful `write`/`edit` tool call against the
spawn base, so its implementation can be replayed deterministically.

## Resolution

Taken through the card's re-open arm to the intended artifact (typed verbs
only; no SQL writes to `tasks`, `agents`, or `merge_queue`):

1. Fast-forwarded `maq75` from the spawn base `6bfc863` to current
   `origin/main` (`275e5a5`) so the round resumes on a mergeable base.
2. Replayed r4's successful `edit`/`write` tool calls onto that tree. The
   replay applied only calls whose recorded result began with `Successfully`;
   the failed overlapping `db.ts` edit was skipped and its successful retry
   applied. Result: the Operator view, query helper, wire types, nav tab,
   unit/component/e2e tests, arch + docs sync, and the refreshed dashboard
   bundle stamp.
3. Ran the full UI suite on that tree: `npm ci`, `npm test` → **13 files /
   95 tests passed**; ESLint on every changed UI file → clean; `npm run
   build` and `make dashboard-repack` → standalone bundle rebuilt;
   `make dashboard-check` → source hash `41a7841…` matches the bundle.
4. Ran the touched Go suites: `go test ./internal/pipeline
   ./internal/dashboard ./cmd/maquinista` → all `ok`.
5. Committed as `d07b8a5` (`[MAQ-75] Dashboard Operator view: "what do I owe
   the machine" page`), pushed branch `maq75`, opened PR **#183** with the
   required title case and `## What?` / `## Why?` body, then recorded it with
   `maquinista tasks set-pr` → task `review | pr_url | pr_state=open`.

`maquinista tasks release` found no live implementor row (already retired);
`tasks mark-review` confirmed the artifact state. The doctor card's
auto-resolution arm (`pr_url` lands) is now true, and the dispatch pass can
spawn a reviewer for the `review` task with its worktree.

## Why the class fix is not here

The card explicitly forbids auto-repair: "the fix leg is the merger-phase
state transition (P-01); this card's whole job is to make the silent skip
loud." The freeze watchdog, respawn budget, and `pending_approval` park all
behaved as designed. This heal restores the specific artifact; it does not
add a competing stall-watching leg.

## arch/ impact

PR #183 updates `arch/pipeline.md` (the mirror is now read by the OC-3 view)
and `arch/dashboard.md` (the `GET /api/operator` route and Operator view).
This dossier adds no structural change of its own.
