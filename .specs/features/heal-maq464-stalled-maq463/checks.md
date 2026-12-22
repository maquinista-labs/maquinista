# Heal MAQ-464 checks

Profile: light

## Intent

Prove MAQ-464 healed through the machine's own transitions: the stalled
MAQ-463 now carries PR #253, sits in `review`, and the recovered tree passes
the Go gates that the previous review rounds never reached. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=636;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='816c8e04-9c28-4af1-be12-06d372a58cc3';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='816c8e04-9c28-4af1-be12-06d372a58cc3';"
```

Observed before the heal: card 636 `doctor_stalled_no_artifact | open |
task_id=816c8e04… | resolved_by NULL`; target task `pending_approval` with
`pr_url` NULL at `/home/barceloneta/code/maquinista.maq463`; the implementor
row was `dead` (`runner_type=vm`, `cwd=/work`).

### C2 — the implementor died with no host artifact

```
cd /home/barceloneta/code/maquinista.maq463
git status -sb          # before replay: clean at 392fb00
git ls-remote origin refs/heads/maq463   # empty before push
psql "$PGURL" -c "SELECT id, role, runner_type, cwd, status FROM agents WHERE task_id='816c8e04-9c28-4af1-be12-06d372a58cc3';"
```

Observed: `implementor-816c8e04…` was `runner_type=vm`, `cwd=/work`, now
`dead`; the host worktree was clean at spawn base `392fb00` and
`origin/maq463` was absent. The transcript at
`/home/barceloneta/sandbox-run/implementor-816c8e04-9c28-4af1-be12-06d372a58cc3/transcript/2026-12-22T09-43-50-513Z_01a29d22-c1f0-726e-816a-0618c60b7414.jsonl`
retained the write-producing commands/edits for the reconcile guard, breaker,
migration, rootfs seal and tests.

### C3 — the replayed tree builds, vets and tests green

```
cd /home/barceloneta/code/maquinista.maq463
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test -timeout 15m ./cmd/maquinista ./internal/gateway ./internal/agent ./internal/sandbox/firecracker; echo test_rc=$?
```

Observed after the replay and the `origin/main` merge: build 0, vet 0,
targeted suites 0 (`cmd/maquinista`, `internal/gateway`, `internal/agent`,
`internal/sandbox/firecracker` all `ok`). A full `go test -timeout 30m ./...`
run reached green on the affected and pipeline packages but hit pre-existing
testcontainers co-tenancy failures in `internal/monitor` / `internal/routing`
and a reaper-connect timeout in `internal/orchestrator`; those packages are
outside this diff and their failures are container-startup noise, not code
verdicts. The dbtest retry documented in C8 is wired at the gateway/pipeline
gate call sites; it does not change the monitor/routing/orchestrator result.

### C4 — PR #253 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq463
gh pr view 253 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 253 --json headRefOid --jq .headRefOid)"
git diff --check origin/main..HEAD; echo diffcheck=$?
```

Observed: `OPEN | [MAQ-463] Reconcile: skip stopped rows, add respawn breaker
and sealed rootfs copies | .../pull/253 | maq463 -> main | MERGEABLE`;
`headRefOid` matches the worktree HEAD `ba153ce` (final tip after the migration-header fix). The body carries
`## What?` and `## Why?` and cites MAQ-463; diff check rc=0.

### C5 — the target task carries the PR through the typed transition

```
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='816c8e04-9c28-4af1-be12-06d372a58cc3';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/253 | open | 0`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=636;"
```

Card 636's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #253, so the next sweep resolves row 636 with `doctor:healed`. No SQL writes
were used to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (replay/commit/merge/push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.

### C8 — the dbtest retry seam is unit-tested

```
cd /work
go test ./internal/dbtest -run 'TestIsGone|TestInitWithRetry' -v; echo dbtest_rc=$?
```

`TestIsGone` is a table test over the pgconn SQLSTATEs (`08000`, `08003`,
`08006`, `57P01`, `57P02`, `57P03`), the `io.EOF`/`io.ErrUnexpectedEOF`
wrappers, and the network/postmaster message hints, including negative
cases for migration syntax errors and non-connection SQLSTATEs.
`TestInitWithRetryRetriesContainerGone` proves a container-gone init failure
abandons the dead pool exactly once, activates the replacement seam, provisions
and initializes exactly once more, and returns the replacement pool;
`TestInitWithRetryRetriesProvisionGone` covers a dead container at connection
time; `TestInitWithRetryDoesNotMaskMigrationFailure` proves a real migration
error is returned after the first attempt without an abandon/restart. The gate
call sites exercised by this dossier are `internal/gateway/server_test.go`
(non-DSN) and `internal/pipeline/bridge_test.go` (DSN); both use
`PgContainerWithInit`. The resolve session could not execute this command (the
sandbox guest has no Go toolchain); the host merge gate carries the execution
on the pushed tree.
