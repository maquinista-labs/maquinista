# Checks — spawn-churn cord

Grounded on barceloneta, 11/12: cards MAQ-294 / MAQ-342, taskscheduler +
orchestrator on `origin/main` after PR #139 (ceiling removed).

## 1. The cord trips before minting

- [ ] Five dead `implementor` legs for one task inside 10 min → the next
      `EnsureAgent` returns `ErrSpawnChurn`.
- [ ] The spawner is never called and no `agents` row is minted (count stays 5).
- [ ] `agentspawn.ErrRunnerNotReady` keeps its own park path — the cord does not
      shadow it (cord counts dead legs; ready-wait failures mark the row dead,
      so both guards coexist and the chord is what stops the recursion).

## 2. The cord is scoped so healthy work is untouched

- [ ] Dead legs older than `spawnChurnWindow` do not count (six legs from 30 min
      ago still spawn).
- [ ] Dead legs of another role on the same task do not count (`healer` budget
      separate from `implementor`).
- [ ] Live/`stopped` rows never count — only `status='dead'`.

## 3. The failure is charged and can terminate

- [ ] A claimed task whose `EnsureAgent` failed comes back `ready` with
      `attempt + 1`, `claimed_by`/`claimed_at` cleared.
- [ ] At `attempt = max_attempts` the status is `failed`, not `ready`, and the
      round announces (💀 note + `ParkFanout`).
- [ ] A task already `failed`/requeued elsewhere is not charged again
      (`pgx.ErrNoRows` → `""`, no announcement).
- [ ] `ClaimNextTask` still refuses `attempt >= max_attempts`, so a failed task
      can never be claimed back.

## 4. Park output

- [ ] Churn park records `parkSpawnChurnNote` in `task_context`, not
      `parkRunnerNotReadyNote` — the verdict must match the cause.
- [ ] `parkRunnerNotReadyNote` output is unchanged for `ErrRunnerNotReady`
      (the existing MAQ-299 contract).

## 5. No regression

- [ ] `go build ./...` clean.
- [ ] `go vet ./internal/orchestrator ./internal/taskscheduler` clean.
- [ ] `go test ./internal/orchestrator ./internal/taskscheduler` passes — the
      suite runs one-at-a-time per ADR-0119 (the maq343 fixer gate owns the
      machine until it exits).
- [ ] `TestEnsureAgent_SpawnerFailureMarksDead` still passes: two dead legs are
      below the cord, so the retry path keeps working.
