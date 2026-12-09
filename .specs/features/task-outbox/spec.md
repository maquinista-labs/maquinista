# Spec: Task Outbox (MAQ-320 structural fix)

## Problem Statement

Tasks can land in `ready_to_merge` without a PR (`pr_url IS NULL`) because the
state transition and the side effect (branch push + `gh pr create`) run in
separate transactions/legs: when the merger leg never executes (spawn failure,
daemon restart), the row stays `ready_to_merge` with no PR forever ("ghost
card"). Downstream consumers (`merge.go:191`, `comments.go:667`) skip it
silently and `ApproveTask` consumes human approvals against a card with
nothing to merge (insta-NOPR).

## Goals

- State transition into `ready_to_merge` and the obligation to produce a PR
  become atomic (single DB transaction).
- PR production is executed at-least-once by a durable drainer, idempotently
  (deterministic branch, adopt-existing-PR).
- Stuck intents escape to the existing `pending_approval` state with a
  structured reason — never a silent park, never a new state.
- Outbox family documented in `arch/` with an extension playbook.

## Requirements

- OUT-01: WHEN a task transitions into `ready_to_merge` THE SYSTEM SHALL insert exactly one pending `task_outbox` intent of kind `open_pr` in the SAME database transaction as the status update.
- OUT-02: WHEN no live `open_pr` intent exists for a task THE SYSTEM SHALL reject duplicate intents via a partial unique index on `(task_id, kind)` where status is pending/running.
- OUT-03: WHEN the orchestrator starts THE SYSTEM SHALL start an outbox drainer goroutine with the same lifecycle as the relay/dispatcher drainers in `cmd_start.go`.
- OUT-04: WHEN pending intents exist THE SYSTEM SHALL claim them with `FOR UPDATE SKIP LOCKED`, at most one intent per task at a time (per-task single-flight), oldest first.
- OUT-05: WHEN the drainer executes an `open_pr` intent for a task THE SYSTEM SHALL first re-check the task is still in `ready_to_merge` with `pr_url IS NULL`, else mark the intent done without side effects.
- OUT-06: WHEN executing `open_pr` THE SYSTEM SHALL adopt an existing open PR for the deterministic head branch (`maq/<task_id>`) before creating one, then record the URL via `SetPRUrl`, and mark the intent done.
- OUT-07: WHEN execution fails THE SYSTEM SHALL increment `attempts` and retry with backoff on the next claim; after the attempt cap THE SYSTEM SHALL transition the task to `pending_approval` with a structured reason and mark the intent done.
- OUT-08: WHEN an `INSERT` lands in `task_outbox` THE SYSTEM SHALL fire `pg_notify('task_outbox_new')` via trigger, and the drainer SHALL wake on notify with a 10s poll fallback.
- OUT-09: WHEN the feature merges THE SYSTEM SHALL document in `arch/` the outbox family (agent_outbox, channel_deliveries, task_outbox) with rules for when/how to extend it without architectural impact, and update the arch index.

## Edge Cases

- Task parked/canceled/rejected while intent pending → stale-guard marks intent done, no side effects.
- PR created but process died before marking done → retry adopts the existing PR by branch (no duplicate).
- gh unavailable → attempts+1 with backoff; after cap → `pending_approval` + reason; intent done (no zombie loop).
- Daemon restart mid-execution → claimed row older than a stale-claim timeout becomes claimable again.
- Duplicate transition raced (applyVerdict guard) → applied=false writes no intent.

## Success Criteria

- No `ready_to_merge` row can exist without a pending/running/done `open_pr` intent (invariant query returns empty on seeded fixtures).
- Kill/restart loops cannot produce duplicate PRs (branch is deterministic; adopt-first).
- Full gate: `go vet ./...` + `go test -count=1 ./...` green with PG up.

## Out of Scope

- `merge` intents / merge_queue changes (merge_queue keeps owning post-PR execution).
- `SetPRUrl` state-aware fix (MAQ-325), ApproveTask pr_url guard (MAQ-320 part C), reconciler sweep (Option B).
- New task states; new PR-review machinery.

## Assumptions & Open Questions

- `tasks.id` is TEXT; migration must match its exact type (worker verifies).
- Failure escape reuses `pending_approval` + structured reason (repo law: existing final escape), not a new state.
- Stale-claim timeout: 10 minutes (claimed rows older than that are reclaimable).
- Drainer parallelism: small fixed semaphore (4), same spirit as sidecar manager.
- Open questions: none; decided per owner directive "Fazer A agora" + repo CLAUDE.md state-machine-first law.

## User Stories

- US-01: As the owner, I want every `ready_to_merge` task to carry a durable obligation to open a PR, so approvals can never be consumed by a ghost card.
- US-02: As the owner, I want PR creation retried automatically and to land in `pending_approval` with a reason after the cap, so I only see genuinely stuck work.
- US-03: As a future contributor, I want the outbox extension rules in `arch/`, so new intents follow the house pattern without redesigning it.

## Requirement Traceability

| Requirement ID | Story | Phase | Status |
|---|---|---|---|
| OUT-01 | US-01 | 1 | Planned |
| OUT-02 | US-01 | 1 | Planned |
| OUT-03 | US-01 | 2 | Planned |
| OUT-04 | US-01 | 1 | Planned |
| OUT-05 | US-01 | 1 | Planned |
| OUT-06 | US-02 | 1 | Planned |
| OUT-07 | US-02 | 2 | Planned |
| OUT-08 | US-01 | 1 | Planned |
| OUT-09 | US-03 | 2 | Planned |
