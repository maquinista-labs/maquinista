# Spawn-churn cord — bound the -rN leg loop, charge the attempt

Cards: MAQ-294 (implementor r2→r13 in 12 min, `attempt` pinned at 0/3) and
MAQ-342 (`mintAgentID: exhausted`, 99 dead legs, hot log loop at ~1400
lines/min until 10:09 on 11/12).

## Failure (grounded)

Two defects, one symptom: a task whose leg dies during spawn/readiness keeps
getting a fresh leg, and nothing ever charges the failure.

1. **No failure accounting on the requeue.** `taskscheduler.DispatchOne`
   spawn failure took this path (verbatim, pre-fix):

   ```go
   // Attempt to revert the task so it can be retried.
   _, _ = pool.Exec(ctx, `UPDATE tasks SET status='ready' WHERE id=$1 AND status='claimed'`, taskID)
   ```

   `attempt` is only incremented by `ClaimNextTask` (`queries.go`, `SET
   attempt = attempt + 1`). The path above puts the row back to `ready`
   without charging it, so the next tick claims it with `attempt` unchanged.
   MAQ-294 sat at `attempt 0/3` with 97 legs behind it: no exhaustion, no
   card, no verdict — the task could not fail, only churn. Journal cadence
   measured 20:40→20:52, one leg every 30–60s, `r2`..`r13`.

2. **Nothing bounded the mint.** `mintAgentID` scanned `n = 1..99` and then
   returned `mintAgentID: exhausted retries`. PR #139 (healer, MAQ-344)
   removed the ceiling — correct, the ceiling was arbitrary — but that turned
   the hard error into an **unbounded** mint: the churn now costs a full
   Firecracker leg (1.65 GB per attempt, `~/sandbox-run`) forever instead of
   erroring out. The cord has to live where the legs are minted, not in the
   ID space.

Live evidence, 11/12: 143 dirs in `~/sandbox-run`, 99 `implementor-d916fb55-*`
ghost rows, journal at 2.1 GB.

## Fix

### 1. Cord in `EnsureAgent` (single choke point)

`internal/orchestrator/ensure_agent.go` counts this task+role's legs that died
inside `spawnChurnWindow` (10 min) before minting; at
`spawnChurnMaxLegs` (5) it returns `ErrSpawnChurn` and mints nothing.

- Per **task+role**, not per task: a healer/reviewer round on the same task
  must not consume the implementor's budget.
- Window-scoped: six dead legs spread over an hour is a slow task, not churn.
- `EnsureAgent` is the only mint path for both callers
  (`taskscheduler.DispatchOne` via `cfg.EnsureAgent`, and
  `cmd/maquinista/cmd_task_scheduler.go`), so one guard covers both.

### 2. Park, never requeue, on churn

`internal/taskscheduler/taskscheduler.go`: `ErrSpawnChurn` takes the same exit
as `agentspawn.ErrRunnerNotReady` — `parkSpawnNotReady` (status
`pending_approval`, `task_context` verdict row, Pipeline note, `ParkFanout` to
PR/issue). `parkSpawnNotReady` now takes the note, so the churn card says what
actually happened (`parkSpawnChurnNote`) instead of blaming the runner.

### 3. Charge the attempt

`recordSpawnFailure` replaces the bare revert:

```sql
UPDATE tasks
SET    attempt    = attempt + 1,
       status     = CASE WHEN attempt + 1 >= max_attempts THEN 'failed' ELSE 'ready' END,
       claimed_by = NULL, claimed_at = NULL
WHERE  id = $1 AND status = 'claimed'
RETURNING status
```

On `failed` the round announces itself (💀 Pipeline note + `ParkFanout`), so an
exhausted task leaves a card instead of a silent loop. Raced rows
(`pgx.ErrNoRows`) return `""` and the caller skips the announcement.

Deliberately **not** in this change: a `next_attempt_at` backoff column. With
the attempt budget charged, the blast radius is already bounded to
`max_attempts` legs (3), and the cord caps any single window at 5. A migration
buys nothing until a real task needs more than that.

## Checks

`checks.md` holds the falsifiable list. Tests:

- `TestEnsureAgent_SpawnChurnCordTrips` — 5 fresh dead implementor legs →
  `ErrSpawnChurn`, spawner never called, no new row minted.
- `TestEnsureAgent_OldDeadLegsAndOtherRolesDontTripCord` — 6 dead legs older
  than the window + 5 fresh dead `healer` legs → still spawns.
- `TestRecordSpawnFailureChargesAttempt` — attempts 1–2 → `ready` and charged,
  3rd → `failed`, terminal task never charged twice.
