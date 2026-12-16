# ADR-0016 R-07 — dogfood pilot: foreign-repo ticket end-to-end unattended

## Goal

Prove the repo-generic chain — `repo:<slug>` claim → foreign sibling
worktree → implementation → PR in the target repo → review → unattended
merge — and prove the label-free back-compat leg is byte-identical to the
pre-ADR behavior. Capture the evidence leg as the `task_run_logs` row at the
guarded done transition (R-08, already landed).

## Why this is a test, not a live arapuka PR from this sandbox

R-07 was written as an operator dogfood on the live deployment (file an
arapuka follow-up, observe the real PR and merge). This implementor runs in
an isolated sandbox with no Linear token, no gh auth and no access to the
`otaviocarvalho/arapuka` remote (the git relay refuses it for this agent),
so it cannot itself file or merge the real foreign ticket. The repeatable
part of the pilot is therefore encoded as an executable end-to-end test at
the same seams the live run uses:

- real intake (`claimReady`) and real worktree provisioning;
- real local git remotes (bare origin + admin clone) for commit/push/fetch,
  rebase/merge-up and cleanup;
- GitHub faked only at the existing `GhRunner` boundary (the same seam every
  merge test uses);
- a disposable Postgres testcontainer with the full migration chain.

The live arapuka leg remains an operator action: file the follow-up with
`repo:arapuka`, then confirm the claim/worktree/PR/merge on the deployment.
No prose workaround is needed by the pipeline; the test pins every step the
operator observes.

## Deliverable

`internal/pipeline/pilot_foreign_test.go`:

- `TestPilot_ForeignRepoTicketEndToEndUnattended` — labeled ticket
  (`repo:arapuka`) claims into the foreign repo's sibling, commits/pushes
  the implementation, records the PR, passes the R-05 mismatch guard, merges
  through the enqueue + drain passes with `AutoMerge=true` and exactly one
  `gh pr merge` call, and ends with one run-log row carrying branch, PR URL
  and review verdict — no `pending_approval` workaround.
- `TestPilot_LabelFreeTicketBackCompat` — same chain for a label-free ticket
  while a populated `MAQUINISTA_REPOS` registry is present; it must use the
  deployment repo's sibling and capture the same run-log row.

## Non-goals

- No new gate profiles (out of scope per the ticket).
- No tenant isolation (out of scope per the ticket).
- No production config/registry edits from the sandbox.

## Checks

Run from the task worktree:

```sh
go test ./internal/pipeline -run 'TestPilot_' -v
```

Expected: both legs PASS. The DB-backed tests skip cleanly when Docker is
unavailable (`dbtest.PgContainer` policy); the live pilot still requires the
operator leg above.
