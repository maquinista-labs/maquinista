# Design: Task Outbox

## Where it sits in the outbox family

The repo already runs two durable outboxes on the message plane, both shaped
`table + trigger NOTIFY + drainer (notify wake + 10s poll fallback) +
attempts column`:

| Outbox | Plane | Producer | Drainer | Consumer side effect |
|---|---|---|---|---|
| `agent_outbox` | messages | monitor (agent turns) | `relay.Run` | fanout to `channel_deliveries` / `inbox_echoes` |
| `channel_deliveries` | messages | relay | `dispatcher.Run` | Telegram Bot API |
| `task_outbox` (new) | work intents | pipeline transitions | `pipeline.RunOutboxDrain` | gh: push branch + `gh pr create` |

`task_outbox` is the same pattern applied to **work-plane intents**: rows
record obligations that MUST eventually execute, decoupled from the caller's
transaction. The planes never contend: message drainers own message tables;
`task_outbox` owns pre-PR intents; `merge_queue` (already existing) owns
post-PR merge execution and only ever selects `pr_url IS NOT NULL`. Layering:

```
review approve
   └─[ONE TX]→ tasks.status='ready_to_merge' + task_outbox(open_pr, pending)
                  └─[NOTIFY task_outbox_new]→ RunOutboxDrain
                        ├─ stale-guard: still ready_to_merge & pr_url IS NULL?
                        ├─ adopt PR for branch maq/<task_id> (else create)
                        ├─ SetPRUrl → status='review'
                        └─ fail×N → attempts++ → cap → pending_approval + reason
merge_queue pass (unchanged): picks up pr_url IS NOT NULL → ProcessMergeGH
```

## Components

- `internal/db/migrations/051_task_outbox.sql` — table `task_outbox(id BIGSERIAL PK, task_id <same type as tasks.id>, kind TEXT, status TEXT default 'pending', attempts INT default 0, payload JSONB, created_at, claimed_at, done_at)`; partial unique index `uq_task_outbox_live (task_id, kind) WHERE status IN ('pending','running')`; index on `created_at WHERE status='pending'`; trigger → `pg_notify('task_outbox_new', task_id)`.
- `internal/db/outbox.go` — repo functions:
  - `EnqueueOutboxIntent(ctx, tx pgx.Tx, taskID, kind string) error` — `INSERT ... ON CONFLICT DO NOTHING` (works inside the transition tx).
  - `ClaimOutboxIntents(ctx, pool, limit int) ([]OutboxIntent, error)` — `UPDATE ... SET status='running', claimed_at=now() WHERE id IN (SELECT DISTINCT ON (task_id) id FROM task_outbox WHERE status='pending' OR (status='running' AND claimed_at < now()-interval '10 minutes') ORDER BY task_id, created_at FOR UPDATE SKIP LOCKED) RETURNING *` (one live intent per task = single-flight).
  - `CompleteOutboxIntent(ctx, pool, id int64) error`; `FailOutboxIntent(ctx, pool, id int64) (attempts int, err error)` — increments and re-parks as `pending`.
  - `ReadyToMergeWithoutIntent(ctx, pool) ([]string, error)` — invariant probe for tests/doctor.
- `internal/pipeline/outbox.go` — `type OutboxConfig struct{ MaxAttempts int; PollInterval, StaleClaim time.Duration; MaxConcurrent int }` + `RunOutboxDrain(ctx, pool, g GhRunner, cfg)` polling loop (mirror relay.Run skeleton: ticker + LIMIT batch + semaphore `chan struct{}`); `runIntent(...)` executes OUT-05..07; failure escape reuses the existing pending_approval park path with reason `outbox: open_pr failed after N attempts: <err>`.
- TX integration `internal/pipeline/dispatch.go` `applyVerdict` — verified: it is the ONLY writer that lands `ready_to_merge` (generic `SET status = $1` via `statusForVerdict`). When the guarded tx lands that status, call `EnqueueOutboxIntent(tx, taskID, "open_pr")` in the same tx. No intent on applied=false. Intent semantics: "ensure a PR exists" — when the task already has `pr_url` (normal approve path), `runIntent`'s stale-guard verifies and marks the intent done without side effects (OUT-05). When `pr_url` is NULL (the ghost), the drainer creates/adopts the PR; `SetPRUrl` then flips the task to `review`, which legally re-enters the state machine (reviewer re-dispatch → approve → `ready_to_merge` with `pr_url` set → merge_queue).
- Wiring `cmd/maquinista/cmd_start.go` — `go pipeline.RunOutboxDrain(ctx, pool, gh, defaultCfg)` next to the relay/dispatcher starts; also a standalone `cmd_outbox_drain.go` verb for parity with cmd_relay.go.
- `arch/outbox.md` (new) + `arch/README.md` index row + `arch/database.md` table/NOTIFY rows + `arch/pipeline.md` one paragraph — includes the extension playbook (OUT-09).

## Concurrency rules (the guarantees)

1. Single-flight per task: claim query returns ≤1 live intent per `task_id` → two drainers never create two PRs for one task.
2. Idempotent effect: deterministic branch `maq/<task_id>`; `gh pr view --head <branch>` adopt-first → replay after crash cannot duplicate.
3. Exactly-one live intent per (task, kind): partial unique index + `ON CONFLICT DO NOTHING`.
4. Claim exclusivity: `FOR UPDATE SKIP LOCKED` (same pattern as `queries.go:288`).
5. Stale claims: `status='running' AND claimed_at < now()-staleClaim` re-claimable → daemon restart self-heals.
6. Crash window: PR created but intent not marked done → next retry adopts the PR (OUT-06), marks done. No zombie.
