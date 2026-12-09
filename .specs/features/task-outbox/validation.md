# Validation: task-outbox

## Verdict: PASS

Counter-signed by VERIFIER (2nd stage, tlc-spec-driven). Implementation not written by me; every AC below spot-checked against code and live test gates.

## Gate commands (verbatim results)

- `go test -count=1 -run 'TestMigration051|TestOutbox' ./internal/db ./internal/pipeline`
  - `ok  github.com/maquinista-labs/maquinista/internal/db	12.250s`
  - `ok  github.com/maquinista-labs/maquinista/internal/pipeline	9.772s`
- `go vet ./internal/db ./internal/pipeline ./cmd/maquinista`
  - exit=0 (no diagnostics; `vet_exit=0`)

## Acceptance criteria

- OUT-01: PASS — applyVerdict inserts the intent inside the same tx before commit; `internal/pipeline/dispatch.go:890-895` (`if landed == "ready_to_merge" { db.EnqueueOutboxIntent(ctx, tx, ...) }` then `tx.Commit`).
- OUT-02: PASS — partial unique index `uq_task_outbox_live` on pending/running `(task_id, kind)` (`internal/db/migrations/051_task_outbox.sql:30`) + `ON CONFLICT ... WHERE status IN ('pending','running') DO NOTHING` (`internal/db/outbox.go:43-44`).
- OUT-03: PASS — drainer started in orchestrator lifecycle: `cmd/maquinista/cmd_start.go:482` (`pipeline.RunOutboxDrain(ctx, pool, gh.New(), pipeline.DefaultOutboxConfig())`).
- OUT-04: PASS — `ClaimOutboxIntents` (`internal/db/outbox.go:56-81`): CTE with `DISTINCT ON (task_id)` + `task_id NOT IN (fresh running claims)` + separate `locked` CTE carrying `FOR UPDATE SKIP LOCKED` (DISTINCT and FOR UPDATE not in the same SELECT); stale running rows reclaimable after 10 min.
- OUT-05: PASS — stale-guard runs first in `runIntent`: task lookup; missing task or `status != "ready_to_merge" || prURL != ""` → `CompleteOutboxIntent` with no side effects (`internal/pipeline/outbox.go:147-164`).
- OUT-06: PASS — adopt-first on the resolved head branch (`git.CurrentBranch` → `g.PRExistsForHead` before `g.PRCreate`, `internal/pipeline/outbox.go:182-207`), URL recorded via inline guarded `recordPRURL` then `CompleteOutboxIntent` (`outbox.go:172-176`).
- OUT-07: PASS — `failIntent` increments attempts via `FailOutboxIntent`; at/after cap parks task via guarded `ParkEpisodeTx(..., "ready_to_merge", "outbox: open_pr failed after N attempts: <err>")` and terminalises the intent `done` — no zombie loop (`internal/pipeline/outbox.go:250-279`).
- OUT-08: PASS — migration 051 fires `pg_notify('task_outbox_new', NEW.task_id)` via trigger `on_task_outbox_new` (`051_task_outbox.sql:43,48`); drainer wakes on notify with 10s poll fallback (`OutboxConfig.PollInterval`, `outbox.go:54`).
- OUT-09: PASS — `arch/outbox.md` exists (family table + extend playbook); index row `arch/README.md:25`; `arch/database.md:28` (NOTIFY row) and `:57` (table); `arch/pipeline.md:1295` "Pre-PR intent layer (MAQ-320)" paragraph.
- D1 (branch = git.CurrentBranch, adopt-first): PASS — `internal/pipeline/outbox.go:186` (`git.CurrentBranch(worktree)`) + adopt-first `PRExistsForHead` at `:193`; no `maq/<task_id>` assumption.
- D2 (thin GhRunner additions PRExistsForHead/PRCreate): PASS — drainer calls `g.PRExistsForHead` / `g.PRCreate` (`internal/pipeline/outbox.go:193,199`); package compiles and tests green under the gate above.
- D3 (no import cycle; SetPRUrl replicated inline): PASS — `rg 'tools/tasks' internal/pipeline` matches only comments (`outbox.go:140,210`); guarded UPDATE replicated inline with DISTINCT FROM + 📤 notify (`recordPRURL`, `internal/pipeline/outbox.go:214-244`).
- D4 (escape = guarded ParkEpisodeTx with reason): PASS — `ParkEpisodeTx(ctx, tx, intent.TaskID, "ready_to_merge", why)` with `why = "outbox: open_pr failed after %d attempts: %v"` inside an escape tx (`internal/pipeline/outbox.go:264-272`).