# Heal MAQ-444 — stalled pending_approval MAQ-441 recovered onto PR #237

## Finding

Doctor card 631 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-444, filed by the state-vs-artifact sweep) reported pipeline task
`e20466f6-081b-47ec-af34-ea7eae25c992` — `[MAQ-441] Coordinator core:
origin/owner schema, agent seed, topic binding, intake contract (ADR-0027
Option A)` — stuck in `pending_approval` with `pr_url` NULL and no live
`agents` row. Worktree: `/home/barceloneta/code/maquinista.maq441`.

## Diagnosis

The work was not abandoned. `origin/maq441` carried three task commits
(`f7a1d8d`, `23cd664`, `04ad08b`), but the host worktree still sat at the
old spawn base `3bdd441` (two commits behind `origin/main`) and no PR had
ever been opened. The review loop had consumed its three rounds because the
last fixer pushed `04ad08b` but ended its turn without a completion signal;
the r4 reviewer then found one remaining blocking regression:

- Migration `064_coordinator_core.sql` seeds an `agent_souls` row for the
  coordinator with `template_id='coordinator'`.
  `TestCreateFromTemplate_NoDefault_FallsBackToAgentID` deleted the entire
  `soul_templates` catalog to simulate an operator removing the default;
  with the seeded clone present that delete violates
  `agent_souls_template_id_fkey`, so `go test ./internal/soul` (and
  `make test`) fails on the branch.

The same review recorded two non-blocking observations. The load-bearing
one for MAQ-441's acceptance criteria was that `inboxPromptText` required
both an origin channel and a Telegram thread, while dashboard intake writes
`origin_channel='dashboard'` with a NULL thread. Dashboard asks therefore
lost the origin header and its `inbox_id`, defeating the one-task-per-ask
idempotency key on that leg.

## Resolution

1. Checked out the pushed artifact in the target worktree and rebased the
   three task commits onto current `origin/main` (`d220d5c`), clearing the
   stale-worktree/base drift. The rebased commits are `0ad9e41`, `c6db430`,
   `b54a919`.
2. Fixed the blocking soul-test regression by scoping the simulated
   deletion to the default template (`DELETE FROM soul_templates WHERE
   is_default`); cloned rows now keep their FK and the fallback assertion
   still runs against "no default template exists".
3. Fixed the dashboard origin-envelope gap: the coordinator header is
   emitted for any user-authored ask with an origin channel. `chat_id` and
   `thread_id` render empty for dashboard asks, but `inbox_id` still travels
   so `maquinista tasks create --origin-inbox-id` can converge a retry on
   the existing task. Updated sidecar tests (thread-less Telegram and
   dashboard cases) and the `arch/messaging.md` / `arch/pipeline.md` text.
4. Verified the recovered tree: `go build ./...`, `go vet ./...`, and the
   full `go test ./...` suite are green.
5. Pushed `1ad9284` to `maq441` and opened **PR #237** in the required title
   case with a `## What?` / `## Why?` body citing MAQ-441.
6. Stamped the target task through the typed verb `maquinista tasks set-pr`;
   MAQ-441 now sits `review` with `pr_url=.../pull/237` and `pr_state=open`.
   Doctor card 631 auto-resolved with `doctor:healed` on the next sweep.

No SQL write touched `tasks`, `agents`, `operator_cards`, or `merge_queue`;
state reads are read-only SELECTs.
