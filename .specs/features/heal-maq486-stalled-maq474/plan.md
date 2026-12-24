# Heal MAQ-486 — stalled review MAQ-474 recovered from its pushed branch onto PR #275

## Finding

Doctor card 648 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-486, filed by the state-vs-artifact sweep at 22:30:40 CET) reported
pipeline task `8a163712-fff3-437a-ae66-52dc821c7a36` —
`[MAQ-474] UI: Inbox nav badge and Inbox page read different datasets — reconcile`
— sitting in `review` with `pr_url` NULL and no live `agents` row producing
the missing artifact. Worktree: `/home/barceloneta/code/maquinista.maq474`;
last freeze class `true_freeze` (streamed then went silent; silent-worker
retire).

Unlike a genuinely artifact-less stall, the subject branch had delivered
work: `origin/maq474` carried `6b53d1d` (`[MAQ-474] Reconcile Inbox badge with
external signal feed`), the implementor r2 result note described the same
implementation, and the pre-review gate passed on that commit. The reviewer
r1 then froze after 30 minutes and was auto-retired; no PR had ever been
opened, so the task stayed `review` with `pr_url` NULL.

## Diagnosis

The delivery path stopped one step short of the artifact hand-off:

1. The implementor pushed `origin/maq474` and recorded a clean completion
   (`worktree_head` was empty in the SHADOW_DONE row because r2 never made
   the worktree commit; the pushed commit carried the work), but did not
   open a PR or call `maquinista tasks set-pr`.
2. The dispatch pass spawns reviewers only for `review` tasks with a
   worktree, so reviewer r1 did run — but it froze (`true_freeze`) before
   landing a VERDICT.
3. Nothing watches the pair "`review` + no `pr_url`" for an artifact hand-off,
   so the card was the intended loud escalation rather than an
   auto-repair candidate.

The branch itself was valid and only seven commits behind main. The correct
continuation is to restore it, verify it, rebase it, open the PR, and record
the URL through the typed verb — not to re-open the implementation round or
close the task.

## Resolution

1. Confirmed the premise through read-only state and git probes: card 648
   `open` with `resolved_by` NULL; target task `review`, `pr_url` NULL,
   `review_rounds=2`; implementor rows r1/r2 `dead`, reviewer r1 `dead`,
   reviewer r2 `running`.
2. Restored the subject worktree from the pushed branch
   (`git checkout -B maq474 origin/maq474`), keeping the delivered commit.
3. Verified on the host: `go build ./...` and `go vet ./...` pass; the full
   `internal/gateway` suite passes, including the new
   `TestDashboardInboxBadgeMatchesFeed` parity test; the Fleet Pulse Vitest
   file passes. The one full-UI failure
   (`agent-card.test.tsx > shows the readable identity, id chip, and state
   color`) reproduces unchanged on `origin/main` and is outside this diff.
4. Rebased `maq474` onto current `origin/main` (`823be59`) and force-pushed
   with lease (`6b53d1d → 6d9b97f`), keeping a linear single-commit branch.
5. Opened **PR #275** against `main` with a title-case title and
   `## What?` / `## Why?` body citing MAQ-474; `gh pr view` reports
   `OPEN | MERGEABLE`, and `headRefOid` matches the worktree HEAD.
6. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 8a163712… --url .../pull/275`. MAQ-474 now
   sits `review` with `pr_url=.../pull/275`, `pr_state=open`, so doctor card
   648's auto-resolution predicate ("`pr_url` lands") is true; the next sweep
   closes the card with `doctor:healed`. No SQL write touched `tasks`,
   `agents`, `operator_cards`, or `merge_queue`; state reads were read-only
   SELECTs.

## Remediation decision

This task (MAQ-486) ships the heal evidence as this dossier PR. The actual
MAQ-474 implementation and its rebase travel in PR #275 so the review
pipeline validates the code on its own task. No class-level code change is
added here: the state-vs-artifact doctor already owns detection and the
dispatch/review passes already own the round. The specific gap — a delivered
branch whose implementor stopped before opening the PR — is recorded as
evidence for that existing seam rather than patched with a task-specific
exception.

## arch/ impact

None. No schema, daemon topology, or routing change; this is a state
transition plus a documentation-only heal dossier.
