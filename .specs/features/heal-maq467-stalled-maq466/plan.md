# Heal MAQ-467 — stalled pending_approval MAQ-466 recovered from its pushed branch onto PR #260

## Finding

Doctor card 643 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-467, filed by the state-vs-artifact sweep) reported pipeline task
`86e15df9-3d70-4376-9802-fbfb4d136d87` — `[MAQ-466] Egress-retired first-attempt
legs end task `failed` — Linear card stranded In Progress, never requeued` —
stuck in `pending_approval` with `pr_url` NULL and no live `agents` row.
Worktree: `/home/barceloneta/code/maquinista.maq466`.

This is not the guest-work-not-on-host shape of the MAQ-455/MAQ-464 heals.
`origin/maq466` carried three pushed commits (`511dea9`, `03289d0`, `f1a4d8f`)
and every pre-review gate passed, but no PR was ever opened and the host
worktree's local `maq466` branch had been reset to `origin/main` (`8a0a08a`).
The task reached the review-round cap on a real blocking finding, was parked
`pending_approval`, and the doctor card correctly made the missing artifact
loud; its own guidance says the drainer only re-dispatches branches with no
artifact, so this needed a human/agent continuation.

## Diagnosis

The round-3 reviewer finding (`task_context` verdict on the subject task) was
blocking and precise: `ReconcileOnce` derived `Backlog` for **any** failed task
with `stop_reason=infra`, without checking `ticket_issue_map.last_synced_state`.
For a card already mirrored to `Done`, sync would first push it out of Done and
then overwrite `last_synced_state`, defeating the recovery pass's Done guard and
allowing the old task to be re-armed beside a fresh intake task (duplicate work
on the shared issue worktree). The same verdict flagged that
`ReopenFailedTask` preserved `metadata.stop_reason`, so a reopened task that
later failed ordinarily would still look like an infra stop.

## Resolution

1. Restored the subject worktree from the pushed branch
   (`git checkout -B maq466 origin/maq466`), keeping the three delivered commits.
2. Fixed the round-3 blocker in `internal/pipeline/sync.go`: a mapping whose
   `last_synced_state` is `Done` is terminal for the mirror; no derived column
   is pushed over it. This keeps the infra recovery's Done guard durable across
   sync ticks.
3. Cleared `stop_reason` and `infra_cause` in `db.ReopenFailedTask`, preserving
   unrelated metadata, so a reopened task starts an ordinary life.
4. Fixed `TestRecoverInfraFailedPass_SkipsReclaimedCard` to merge its infra
   metadata instead of overwriting `ticket_issue_id`; the overwrite made the
   reclaim guard untestable. Added `TestSync_DoesNotRegressDoneMapping` and
   `TestReopenFailedTask_ClearsInfraClassification`.
5. Verified the touched paths on the host: `go build ./...`, `go vet ./...`,
   targeted `internal/pipeline` recovery/sync tests and all `internal/db`
   reopen tests are green. The full `internal/pipeline` suite still carries
   the pre-existing `TestOperatorActionForceMergeReportsPostTransitionStatus`
   failure on `origin/main` (`task oa-force has no worktree`), unrelated to
   this diff.
6. Committed the continuation as `c1107e8`, pushed `origin/maq466`, and opened
   **PR #260** with a title-case title and `## What?` / `## Why?` body citing
   MAQ-466.
7. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 86e15df9… --url .../pull/260`. MAQ-466 now sits
   `review` with `pr_url=.../pull/260`, `pr_state=open`, so doctor card 643's
   auto-resolution predicate ("`pr_url` lands") is true; the next sweep closes
   the card with `doctor:healed`. No SQL write touched `tasks`, `agents`,
   `operator_cards`, or `merge_queue`; state reads were read-only SELECTs.

## Remediation decision

This task (MAQ-467) ships the heal evidence as this dossier PR. The actual
MAQ-466 implementation and the round-3 fix travel in PR #260 so the review
pipeline validates the code on its own task. No class-level code change is
added here: the state-vs-artifact doctor already owns detection, and the
delivery/drainer seam owns branches with no artifact. The specific failure here
— a delivered branch never turned into a PR — is recorded as evidence for that
existing seam rather than patched with a one-off.

## arch/ impact

No structural change in this dossier. PR #260 updates no schema or daemon
topology; it aligns the existing sync derivation and reopening metadata with
the `arch/pipeline.md` infra-stop/Backlog contract already added by the earlier
MAQ-466 commits.
