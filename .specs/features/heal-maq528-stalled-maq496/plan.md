# Heal MAQ-528 — stalled review MAQ-496 recovered onto its existing PR #293

## Finding

Doctor card 651 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-528, filed 03:48:35 CET 31/12) reported pipeline task
`4a70bc05-c072-4b38-bd48-8af9c0cfd546` — `[MAQ-496] Reject guest pushes
touching .github/* at gitrelay + document workflow-scope limit` — sitting in
`review` with `pr_url` NULL and no live `agents` row producing the missing
artifact. Worktree: `/home/barceloneta/code/maquinista.maq496`; last freeze
class `true_freeze`; parking verdict `VERDICT: request_changes`.

## Diagnosis

**The artifact existed — the DB stamp and mergeability were missing.** The
subject branch had delivered the implementation and the PR was already open:
`origin/maq496` carried `309a7d5`, and **PR #293** (`[MAQ-496] Reject .github
pushes at the git relay`) was OPEN with the correct head, title, and
`## What?` / `## Why?` body. The implementor/fixer legs had died before the
typed `maquinista tasks set-pr` transition, so `tasks.pr_url` stayed NULL and
the sweep saw the card's exact premise.

The PR was also `CONFLICTING`: main had advanced through MAQ-493/501/521 and
the branch's `arch/sandbox.md` edit collided with main's rewritten Git-relay
and egress-profile bullets. Stamping the URL alone would have left a
review-with-artifact task whose merge could not proceed cleanly.

## Resolution

1. Confirmed the premise through read-only state and git probes: card 651
   `open` with `resolved_by` NULL; subject task `review`, `pr_url` NULL,
   `review_rounds=3`; all implementor/fixer/reviewer rows dead or stopped.
2. In the subject worktree, fetched `origin` and merged `origin/main` into
   `maq496`, resolving the `arch/sandbox.md` conflict by keeping main's
   MAQ-501 egress-profile bullet and re-applying the MAQ-496 relay-guard
   sentence to the Git-relay bullet. The merge commit is `b3669f5`.
3. Verified the merged tree on the host: `go build ./...`, `go vet ./...`,
   and `go test ./internal/sandbox/gitrelay -count=1` all pass.
4. Pushed `origin/maq496` (`309a7d5 → b3669f5`); PR #293 now reports
   `MERGEABLE` with head `b3669f5`.
5. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 4a70bc05… --url .../pull/293`. MAQ-496 now
   sits `review` with `pr_url=.../pull/293`, `pr_state=open`, so doctor card
   651's auto-resolution predicate ("`pr_url` lands") is true. The next
   doctor sweep closed the card at 04:03:35 with `doctor:healed`. No SQL write
   touched `tasks`, `agents`, `operator_cards`, or `merge_queue`; state reads
   were read-only SELECTs.

## Remediation decision

This task (MAQ-528) ships the heal evidence as this dossier PR. The actual
MAQ-496 implementation and its conflict resolution travel in PR #293 so the
review pipeline validates the code on its own task. No class-level code change
is added here: the state-vs-artifact doctor already owns detection, and the
missing transition was the typed `set-pr` verb the dead leg never ran. The
conflict was resolved on the subject branch, not by a task-specific exception
in the pipeline.

## arch/ impact

None for this dossier. The subject PR already carries its own
`arch/sandbox.md` update documenting the relay's `.github/**` refusal.
