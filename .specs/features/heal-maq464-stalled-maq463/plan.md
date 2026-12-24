# Heal MAQ-464 — stalled pending_approval MAQ-463 recovered from the guest transcript onto PR #253

## Finding

Doctor card 636 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-464, filed by the state-vs-artifact sweep) reported pipeline task
`816c8e04-9c28-4af1-be12-06d372a58cc3` — `[MAQ-463] Reconcile respawn-loops a
stopped coordinator row every 5s with guest fork/exec failure — no
stopped-state guard, no breaker` — stuck in `pending_approval` with
`pr_url` NULL and no live `agents` row. Worktree:
`/home/barceloneta/code/maquinista.maq463`.

The card recorded a pre-review gate infrastructure failure, not a code
rejection: `git rev-parse refs/remotes/origin/maq463` exited 128 because the
branch had never been pushed. The implementor leg reported implementation
complete, but the host worktree was clean at the spawn base `392fb00` and
`origin/maq463` did not exist.

## Diagnosis

The implementor ran as a Firecracker `vm` leg
(`agents.runner_type='vm'`, `cwd=/work`). It wrote the implementation inside
the guest, reported success, and died when the VM was torn down; the host
worktree never received the commits. This is the same delivery shape as the
MAQ-443/MAQ-450 and MAQ-455 heals: the work is recoverable from the guest
transcript retained host-side at
`/home/barceloneta/sandbox-run/implementor-816c8e04-9c28-4af1-be12-06d372a58cc3/transcript/2026-12-22T09-43-50-513Z_01a29d22-c1f0-726e-816a-0618c60b7414.jsonl`.

The transcript (138 tool calls) contains the final implementation:

- reconcile no longer selects `stopped` rows; `provisioning` is the explicit
  reconcile-owned boot state (dashboard spawn, `agent add`, daemon-restart
  park), with resume/adopt clearing the state;
- a persisted consecutive-failure breaker (`agents.respawn_failures`,
  `agents.respawn_failed_at`) that flips a row `dead` after five failed
  reconcile respawns and emits exactly one pipeline alert;
- a sealed/fingerprinted rootfs copy path in the Firecracker launcher
  (source changed mid-copy, divergent copy, and `<rootfs>.sha256` seal
  mismatch are refused before boot), plus `scripts/mkrootfs.sh` seal
  generation and loud guest exec failures;
- tests, `arch/` updates and the UI agent-status type/e2e expectation.

The guest had no Go toolchain, so none of the replayed code had ever been
compiled or tested.

## Resolution

1. Replayed every successful write-producing command/edit from the retained
   transcript onto a clean `maq463` at the exact spawn base `392fb00`.
2. Renumbered the recovered migration from `069_agent_respawn_guard.sql` to
   `071_agent_respawn_guard.sql`: `origin/main` had since added
   `069_agent_spawned_round.sql` and `070_agents_list_keyset.sql`.
3. Ran `gofmt` on the new test file and the two touched Go files, then
   `go build ./...`, `go vet ./...`, and the affected package suites on the
   host.
4. Merged `origin/main` (through `9dae734`) into the branch. The merge was
   clean.
5. Re-ran build/vet and `go test ./cmd/maquinista ./internal/gateway
   ./internal/agent ./internal/sandbox/firecracker` after the merge: all
   green.
6. Committed the recovered implementation as `2bc1b5d`, pushed `origin/maq463`,
   and opened **PR #253** with a title-case title and `## What?` / `## Why?`
   body citing MAQ-463; the final tip is `ba153ce` after the migration-header number fix.
7. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 816c8e04… --url .../pull/253`. MAQ-463 now
   sits `review` with `pr_url=.../pull/253` and `pr_state=open`, so the doctor
   card's auto-resolution predicate ("`pr_url` lands") is true; the next sweep
   closes card 636. No SQL write touched `tasks`, `agents`, `operator_cards`,
   or `merge_queue`; state reads were read-only SELECTs.
8. Added a scoped test-infra retry to `internal/dbtest` so the C3 gate for the
   two packages touched by this dossier (`internal/gateway`,
   `internal/pipeline`) can survive a Postgres container that exits between
   tests or mid-migration. `origin/main` already keeps the shared container in
   a restartable mutex instead of a `sync.Once`; this diff does not rework that
   mechanism. It adds the missing retry arm on top: when a caller's migration
   init fails with a container-gone classification, `PgContainerWithInit`
   closes the stale pool, replaces the shared container via
   `restartSharedContainer`, and reruns init once. A real migration error is
   returned after the first attempt, never restarted. The seam is used by the
   call sites that already adopt `PgContainerWithInit`/`PgContainerWithInitDSN`;
   packages still using bare `PgContainer` + `RunMigrations` are outside this
   change, so no general adoption is claimed. `internal/dbtest/dbtest_test.go`
   pins the SQLSTATE/message classification, the exactly-one replacement/retry,
   and the no-restart path for a genuine migration failure.

## Remediation decision

This task (MAQ-464) ships the heal evidence as this dossier PR. The actual
MAQ-463 implementation travels in PR #253 so the review pipeline validates the
code on its own task.

The one code change in this PR is bounded test infrastructure, not a product
fix: `internal/dbtest` gained an explicit container replacement plus a single
init retry because the C3 verification of PR #253 kept losing packages to a
dead shared Postgres. The change narrows `IsGone`'s contract, retries the
admin-close window in `PgContainer`, and makes the existing restart seam
reachable after an init failure instead of reusing a postmaster that already
severed migration clients. Packages such as `internal/monitor` and
`internal/routing` still use bare `PgContainer` + `RunMigrations`, so their
pre-existing container failures remain outside this change. The
guest-work-not-on-host delivery failure itself remains evidence for the
existing state-vs-artifact doctor / outbox re-dispatch seam rather than a
one-off patch.

## arch/ impact

No structural change in this dossier. The dbtest retry lives entirely in
test-only `internal/dbtest`, so no `arch/` file changes. PR #253 updates
`arch/agent-lifecycle.md` (stopped vs provisioning state machine and the
respawn breaker), `arch/database.md` (`agents.respawn_failures` /
`respawn_failed_at`) and `arch/sandbox.md` (sealed/fingerprinted rootfs copy).
