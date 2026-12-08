# Tasks: Task Outbox

> **Rev 2 — retificações de premissa (discovery do worker 1):** (D1) não existe convenção de branch `maq/<task_id>` — chave de idempotência = branch resolvido via `git.CurrentBranch(task.worktree_path)`, adopt-first por head branch. (D2) `GhRunner` (internal/pipeline/merge.go:57-74) não tem lookup/create de PR — adicionar métodos finos `PRExistsForHead(ctx, branch) (string, error)` e `PRCreate(ctx, head, title, body) (string, error)` à interface + impl em internal/gh/runner.go + stubs aditivos no fakeGh (merge_test.go:26). (D3) `internal/tools/tasks` importa `internal/pipeline` — pipeline NÃO pode chamar `tasks.SetPRUrl`: replicar inline em outbox.go o UPDATE guardado idêntico (pr_url=$2, pr_state='open', status='review' ... DISTINCT FROM, idempotente) + notify. (D4) escape pós-cap = transição guardada estilo `ParkEpisodeTx(ctx, tx, taskID, fromStatus, why)` (freeze.go:202) com reason `outbox: open_pr failed after N attempts: <err>`.

## Task Breakdown

### Phase 1 — mechanism

### T1: migration 051_task_outbox.sql
Create `internal/db/migrations/051_task_outbox.sql` exactly per design.md (table, partial unique index, pending index, NOTIFY trigger `task_outbox_new`). Match `tasks.id` type exactly (grep migrations for the `tasks` DDL). Never edit existing migrations.
**Tests**: migration applies cleanly on the repo test DB via the existing test bootstrap.
**Gate**: Full

### T2: repo functions (internal/db/outbox.go)
Implement `OutboxIntent` struct + `EnqueueOutboxIntent`, `ClaimOutboxIntents`, `CompleteOutboxIntent`, `FailOutboxIntent`, `ReadyToMergeWithoutIntent` exactly per design.md signatures. Follow `internal/db/queries.go` code style; claim SQL uses the SKIP LOCKED shape from `queries.go:288` region.
**Tests**: unit tests in `internal/db/outbox_test.go` against the live test DB: enqueue→claim ordering, per-task single-flight (two pending intents, two tasks → one claim round returns 2 rows, one per task), fail→attempts increment, stale-claim reclaim (claimed_at backdated), invariant probe.
**Gate**: Full
**Depends on**: T1

### T3: drainer (internal/pipeline/outbox.go)
Implement `OutboxConfig` + `RunOutboxDrain(ctx, pool, g GhRunner, cfg)` + `runIntent` per design.md. Poll loop mirrors `internal/relay/relay.go` Run skeleton. `runIntent`: stale-guard (OUT-05), adopt-or-create PR with deterministic branch `maq/<taskID>` via GhRunner + git push of the task branch, `SetPRUrl` (from `internal/tools/tasks`), `CompleteOutboxIntent`; on error `FailOutboxIntent` and when attempts exceed `MaxAttempts` transition task to `pending_approval` with structured reason reusing the repo's existing park/escape helper (grep for the existing transition; add one only if none exists) and mark intent done.
**Tests**: unit tests in `internal/pipeline/outbox_test.go` with the existing pipeline test DB bootstrap + a fake GhRunner (mirror existing fakes): stale intent (task moved) → done w/o side effects; adopt path (fake returns existing PR) → SetPRUrl called, no create; create path; failure → attempts++ → after cap → task `pending_approval` with reason + intent done.
**Gate**: Full
**Depends on**: T2

### Phase 2 — integration + proof

### T4: same-TX intent insert
In `internal/pipeline/dispatch.go` `applyVerdict`: when the guarded tx lands `ready_to_merge`, call `EnqueueOutboxIntent(tx, taskID, "open_pr")` in that same tx; no intent when applied=false. Grep for ALL other writers that set status to `ready_to_merge` and wire the same call where a tx context exists.
**Tests**: extend `internal/pipeline/dispatch_test.go` (or a new `applyverdict_outbox_test.go`): approve verdict → task ready_to_merge AND one pending open_pr intent (same tx, atomic); race case (applied=false) → zero intents; invariant `ReadyToMergeWithoutIntent` empty after applyVerdict.
**Gate**: Full
**Depends on**: T2

### T5: wiring + arch docs
`cmd/maquinista/cmd_start.go`: start `pipeline.RunOutboxDrain` goroutine next to relay/dispatcher starts (same lifecycle/errgroup pattern) + `cmd/maquinista/cmd_outbox_drain.go` standalone verb (mirror cmd_relay.go). Write `arch/outbox.md` (family table from design.md + the two rules: same pattern = table+trigger+drainer+SKIP LOCKED+attempts+idempotency key+escape to pending_approval; when to add: any state transition whose side effect must outlive the tx; when NOT to: message-plane fanout already covered, one-shot CRUD) and update `arch/README.md` index, `arch/database.md` (table + NOTIFY row), `arch/pipeline.md` (one paragraph on pre-PR intents).
**Tests**: docs compile-time checked by `scripts/check_arch_index` if present; otherwise `go vet ./...` covers wiring; verify `arch/README.md` lists outbox.md and grep links resolve.
**Gate**: Full
**Depends on**: T3

### T6: invariant + full gate
Run full gates on the worktree; confirm no `ready_to_merge` row can exist without an intent: seed fixture task row, run applyVerdict path, assert invariant probe empty; seed orphan ready_to_merge (legacy row) and assert the probe returns it (documents migration-eligible backlog). Record results in STATE.md.
**Tests**: the assertions above in `internal/db/outbox_test.go` or `outbox_test.go` extension.
**Gate**: Full
**Depends on**: T3, T4, T5

## Execution Plan

```
T1 -> T2
T2 -> T3
T2 -> T4
T3 -> T5
T3 -> T6
T4 -> T6
T5 -> T6
```

## Test Coverage Matrix

| Requirement ID | Test(s) |
|---|---|
| OUT-01 | dispatch applyVerdict test (T4): ready_to_merge + 1 pending intent in same tx |
| OUT-02 | outbox_test.go (T2): second enqueue for same (task,kind) is no-op via ON CONFLICT |
| OUT-03 | wiring (T5): drainer started in cmd_start.go; goroutine smoke via integration test (T6) |
| OUT-04 | outbox_test.go (T2): single-flight claim, oldest first |
| OUT-05 | outbox_test.go (T3): stale intent done w/o side effects |
| OUT-06 | outbox_test.go (T3): adopt-first path; create path |
| OUT-07 | outbox_test.go (T3): fail→attempts++→cap→pending_approval+reason, intent done |
| OUT-08 | migration DDL test (T1/T2): trigger fires notify; poll fallback exercised by loop test |
| OUT-09 | T5: arch/outbox.md + index + database.md + pipeline.md updated |

## Gate Check Commands

- `cd /home/otavio/code/maquinista.outbox && docker compose -f docker/docker-compose.yml up -d >/dev/null 2>&1; pg_isready -h localhost -p 5432; echo exit=$?`
- `cd /home/otavio/code/maquinista.outbox && go vet ./... >/tmp/ob_vet.log 2>&1; echo exit=$?`
- `cd /home/otavio/code/maquinista.outbox && go test -count=1 ./... >/tmp/ob_test.log 2>&1; echo exit=$?`
- Baseline exceptions: pre-existing failures at HEAD (ed634c9) recorded before Task 1 are out of scope — do not fix them in this feature.
