# Heal MAQ-468 — stalled pending_approval MAQ-460 re-armed for a fresh implementation round

## Finding

Doctor card 645 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-468, filed by the state-vs-artifact sweep) reported pipeline task
`c5f5802a-f55d-4743-b095-4fc126b16c58` — `[MAQ-460] UI: readable session
identity + honest status taxonomy on agent cards` — stuck in
`pending_approval` with `pr_url` NULL and no live `agents` row. Worktree:
`/home/barceloneta/code/maquinista.maq460`.

The card recorded a pre-review gate infrastructure failure, not a code
rejection: `git rev-parse refs/remotes/origin/maq460` exited 128 because the
branch had never been pushed. The r3 implementor reported implementation
complete, but the host worktree was clean at `600bf0e` (an ancestor of
`origin/main`), `origin/maq460` did not exist, and there was no recoverable
implementation commit in the worktree — unlike the MAQ-455/MAQ-464 heals,
there was no pushed branch or retained guest transcript to replay.

## Diagnosis

The subject task's spec is still valid and unimplemented. Its only artifact
was the r3 result note; no bytes reached the host or the remote. The task was
parked `pending_approval` by the pre-review gate's infrastructure arm
(MAQ-361), which by design requires a human/agent continuation rather than a
doctor auto-repair. With no delivered branch the outbox drainer has nothing
to adopt, so the correct transition is a fresh implementation round, not a
closed/abandoned task.

## Resolution

1. Confirmed the premise through read-only state and git probes: task
   `pending_approval`, `pr_url` NULL, `review_rounds=0`, all implementor
   agent rows `dead`; worktree clean at `600bf0e`; `origin/maq460` absent.
2. Re-armed the subject task through the sanctioned typed verb:
   `maquinista requeue c5f5802a… --by healer-2bb3b538…`.
   This is the `pending_approval → ready` re-entry for a needs-human park
   (MAQ-40); it preserves the worktree and does not invent a PR.
3. Fast-forwarded the clean subject branch to current `origin/main`
   (`600bf0e → 91077d2`) so the next implementor starts from the current base
   rather than a 12-commit-stale tree.
4. Observed the task scheduler pick it up immediately as
   `implementor-c5f5802a…-r4`; the doctor card's auto-resolution predicate
   ("the task left `pending_approval`") is now true, so the next sweep closes
   card 645 with `doctor:healed`.
5. This dossier PR is the heal-task deliverable. MAQ-460's implementation and
   PR travel in the fresh round's own artifact so the review pipeline validates
   the code on its own task; no class-level code change is added here.

## Remediation decision

No one-off code change: the state-vs-artifact doctor already owns detection,
the outbox drainer owns delivered branches that never became a PR, and the
requeue verb owns the no-artifact needs-human park. The missing artifact here
is evidence that the pre-review gate's infrastructure arm did not re-drive the
round by itself — recorded against the existing seam (MAQ-361/MAQ-466) rather
than patched with a task-specific exception.

## arch/ impact

None. No schema, daemon topology, or routing change; this is a state transition
plus a documentation-only heal dossier.
