# Heal MAQ-476 — stalled pending_approval MAQ-469 recovered from its pushed branch onto PR #269

## Finding

Doctor card 646 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-476, filed by the state-vs-artifact sweep) reported pipeline task
`765dd249-78e4-478b-b598-84dbf44dec1c` — `[MAQ-469] VG-2 [P1]: Shadow-mode
metrics for the round-completion gates (log-only + 30-PR replay)` — stuck in
`pending_approval` with `pr_url` NULL and no live `agents` row. Worktree:
`/home/barceloneta/code/maquinista.maq469`.

Unlike the no-artifact MAQ-468 shape, the subject branch had delivered work:
`origin/maq469` carried three commits (`5c85324`, `66a2168`, `723417e`) and the
r4/r5 result notes claimed the VG-2 implementation was pushed. The parking
verdict was `VERDICT: needs_human (pre-review build gate failed 3 times — the
branch still does not build)`, so the artifact existed but could not advance.

## Diagnosis

The pre-review gate failed on the same three compile errors in all three
rounds:

- `internal/verification/done.go:110,115` — `EvaluateDone` declared
  `worktree, episodeStart time.Time`, so the worktree path was typed as a
  `time.Time` and could not be assigned to `DoneVerdict.Worktree` or passed to
  `strings.TrimSpace`.
- `internal/verification/patterns.go:42,43` — `detectPseudoAssertions` and
  `detectAssertionRemoval` return `[]PatternHit`, but both were appended to
  `hits` without the variadic `...`.

A fourth defect was hidden behind the build failure: the pane sink
`scripts/maquinista-done` used psql's `:'content'` interpolation inside a
`psql -c` command. psql does not substitute variables in `-c` mode, so the
`shadow_done` insert always failed (silently, by design) and the new
`TestDoneScript_LogsShadowVerdict` observed zero rows.

The subject spec is still valid and the delivered branch is recoverable, so
the correct continuation is to repair the branch and open its PR, not to
close the task or discard the work.

## Resolution

1. Confirmed the premise through read-only state and git probes: card 646
   `open`, task `pending_approval` with `pr_url` NULL, all five implementor
   rows `dead`; `origin/maq469` at `723417e` with three commits ahead of the
   ADR-0031 base.
2. Restored the subject worktree from the pushed branch
   (`git checkout -B maq469 origin/maq469`), keeping the delivered commits.
3. Fixed the three compile errors: corrected the `EvaluateDone` worktree
   parameter to `string`, and spread both pattern-hit slices with `...`.
4. Fixed the pane sink to feed psql through stdin with `-v task_id`,
   `-v agent_id`, and `-v content` variables, so `:'content'` is interpolated
   and the `shadow_done` row lands.
5. Rebased the branch onto current `origin/main` (`74f6931`) and committed the
   repair as `291b231` (`[MAQ-469] Fix shadow verdict build and pane sink`).
6. Verified on the host: `go build ./...` and `go vet ./...` pass; the
   `internal/verification`, `internal/completion`, `internal/db`, and
   `internal/gh` suites pass; the pane-sink regression tests
   (`TestDoneScript_LogsShadowVerdict`, `TestDoneScript_RetiresTerminalAgents`)
   pass. The only remaining `internal/pipeline` failure is the pre-existing
   `TestOperatorActionForceMergeReportsPostTransitionStatus` failure, which
   reproduces on `origin/main` and is unrelated to this diff.
7. Pushed `origin/maq469` (`291b231`) and opened **PR #269** with a title-case
   title and `## What?` / `## Why?` body citing MAQ-469.
8. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 765dd249… --url .../pull/269`. MAQ-469 now
   sits `review` with `pr_url=.../pull/269`, `pr_state=open`, so doctor card
   646's auto-resolution predicate ("`pr_url` lands") is true; the next sweep
   closes the card with `doctor:healed`. No SQL write touched `tasks`,
   `agents`, `operator_cards`, or `merge_queue`; state reads were read-only
   SELECTs.

## Remediation decision

This task (MAQ-476) ships the heal evidence as this dossier PR. The actual
MAQ-469 implementation and its build/sink repairs travel in PR #269 so the
review pipeline validates the code on its own task. No class-level code change
is added here: the state-vs-artifact doctor already owns detection, and the
pre-review gate already refused the broken branch three times. The specific
failure — a delivered branch parked after repeated build-gate failures — is
recorded as evidence for that existing seam rather than patched with a
task-specific exception.

## arch/ impact

None. No schema, daemon topology, or routing change; this is a state transition
plus a documentation-only heal dossier.
