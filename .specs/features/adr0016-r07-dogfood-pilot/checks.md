# ADR-0016 R-07 — checks

## Acceptance mapping

- [x] **Foreign ticket chain (AC1):** `TestPilot_ForeignRepoTicketEndToEndUnattended`
      asserts the `repo:arapuka` claim creates the foreign sibling worktree,
      the implementation commit is pushed to that repo, the merge is
      enqueued/drained with `AutoMerge=true` and exactly one squash-merge
      call, the task ends `done/merged`, and no `pending_approval`
      workaround observation exists.
- [x] **Label-free back-compat (AC2):** `TestPilot_LabelFreeTicketBackCompat`
      runs the same chain with no `repo:<slug>` label while a populated
      registry is present; it asserts the deployment repo's sibling and the
      same unattended merge/run-log behavior.
- [x] **Run-log row at done (AC3):** both legs assert exactly one
      `task_run_logs` row after the guarded done transition, with the merged
      branch, target PR URL and approve verdict; R-08 did not slip, so no
      file-based deviation is used.

## Command

```sh
go test ./internal/pipeline -run 'TestPilot_' -v
```

## Verification status

The implementor sandbox for MAQ-70 has no Go toolchain and no Docker (a
DB-backed test needs the testcontainer policy), so the command above could
not be executed here. The test is the deliverable; CI/the deployment host
must show both legs green. Git-level setup was smoke-tested with plain git
(bare origin, sibling worktree, relative origin URL parse/identity).

## Environment deviation

The live arapuka follow-up/merge is an operator action on the deployment;
this sandbox has no Linear token, gh auth or allowed arapuka remote. The
test proves the pipeline behavior at the production seams and the spec
records the remaining live step. No pipeline prose workaround or human
merge leg is required by the tested path.
