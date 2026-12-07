# MAQ-289 SpawnFresh provider-awareness — checks

Run: `make vet && make build-go && go test ./internal/agentspawn/
./internal/sandbox/` (full gate: `make test`; all green at HEAD before
done).

## Routing seam

- [ ] `backendFor(role, nil)` → nil and `backendFor(role, tmux-provider)`
      → nil (tmux-native path preserves legacy behavior for every caller).
- [ ] `backendFor(role, firecracker-provider)` → nil for every role today
      (implementor, reviewer, fixer, merger, healer, user, "") — the
      ADR-0021 host-bound pin; log line names the pin.
- [ ] `backendFor` routes a guest-capable role to the provider — cutover is
      a map entry, no call-site change
      (`TestBackendFor_GuestCapableRoleRoutes`).
- [ ] `GuestCapableRoles` is empty in the committed tree (fail-closed).

## Firecracker branch semantics (mirror reconcile respawnAgent)

- [ ] `spawnFreshVM` calls `prov.EnsureSession` (host preflight) before
      `prov.Spawn`.
- [ ] `prov.Spawn` receives `cmd=""` — the guest's static runner profile is
      selected from env and the transcript mirror starts (provider
      contract: empty cmd ⇒ mirror; a mirror-less spawn fails loudly).
- [ ] cwd is `sandbox.GuestWorkDir` (`/work`); the agents row UPDATE writes
      `tmux_window=inst.ID()`, `cwd=/work`, `status='running'`.
- [ ] No tmux readiness wait on the VM branch (readiness checked at first
      drive); the spawn log says so.
- [ ] `sandbox.GuestWorkDir` is the single constant (no string literals in
      agentspawn).

## Guest env hygiene

- [ ] `guestEnvFrom` strips `DATABASE_URL`, `PATH`, `MAQUINISTA_DONE`;
      keeps `AGENT_ID`; sets `RUNNER_TYPE` to the RESOLVED runner type
      (role-soul override reaches the guest profile lookup); carries
      `MAQUINISTA_PI_MODEL` when the override is set; never mutates the
      input map (`TestGuestEnvFrom`).

## Per-target DATABASE_URL

- [ ] `ResolveRunnerCmd(..., "tmux")` under a firecracker fleet backend
      still carries DATABASE_URL (mixed-fleet steady state, MAQ-288).
- [ ] `ResolveRunnerCmd(..., "firecracker")` never carries DATABASE_URL.
- [ ] Empty backend keeps the legacy fleet-backend fallback
      (`TestResolveRunnerCmd_DatabaseURLByTargetBackend` pins the matrix).
- [ ] Reconcile passes `prov.Backend()`; tier-3 `spawn_topic_agent` passes
      `"tmux"` explicitly (it always mints tmux-native panes).

## Wiring

- [ ] All three SpawnFresh call sites receive the daemon provider:
      `pipelineReviewerSpawner` (review dispatch + comment-command fixer
      rounds), `ensureTaskWorker` (task scheduler), `dispatchJobSpawn`
      (scheduled jobs) — `cmd_start.go` captures `sandboxProv` before the
      ticket-bridge block shadows `prov`.
- [ ] Rollback unchanged: no new env var; backend flip = one env line +
      restart (the pin reads the fleet backend, adds no config).

## Docs

- [ ] `ADRs/0021-task-worktree-guest-boundary.md` exists, README row added.
- [ ] `arch/sandbox.md` consequences carry the SpawnFresh pin + guest
      workload contract; `arch/pipeline.md` "Task scheduler (EX-07)" gains
      the Spawn substrate section naming the deliberate inertness.

## Regression guards

- [ ] `go test ./...` green (no FAIL anywhere).
- [ ] `go vet ./...` clean; `gofmt -l` clean on files authored in this PR.
- [ ] `internal/taskscheduler`, `internal/pipeline` tests unchanged-green —
      pinned roles keep the exact tmux spawn chain (row pre-registration,
      soul clone, memory seed, WaitForReady warn-only, status flip).

## Gate-failure round 1 (2026-12-07 21:09): spurious red, root-caused and fixed

- [x] Merger test gate red on `internal/pipeline` (401s). Branch blame
      ruled out: the MAQ-289 commit does not touch `internal/pipeline`
      (delta there is MAQ-271's, merged content); the exact 7-package gate
      command re-ran green manually at 21:38 (exit 0, 7/7 ok).
- [x] Live capture: while the orchestrator ran a second task's merge gate
      (PID 626580, started 21:49:43), a pipeline suite run red-ed with 15
      FAILs — every one the same assertion,
      `gate worktree(s) leaked under /tmp: [/tmp/maquinista-gateclone-2259380964]`,
      the LIVE clone of that other gate (birth time = gate-leg start
      second; removed by its own cleanup when the gate finished).
- [x] Root cause: `assertNoGateLeak` skipped only the host tree
      (cwd ancestor). Two overlapping gates each saw the other's live
      clone as a leak — deterministic red for whichever suite hit its
      leak-sensitive tests during the overlap. Same mechanism red-ed
      maq280's gates tonight (5 rounds, fixer diagnosis: disk-full
      materialization + stale-base; the collision class is the same
      shared-/tmp canary).
- [x] Fix (test-only, `internal/pipeline/mergegate_test.go`): TestMain
      snapshots gate-prefixed paths at binary start; `gateLeak` classifies
      host-tree → skip (MAQ-29/30 canary intact), present-at-start → leak
      (canary intact — leaks persist and flag on the next run),
      born-mid-run → concurrent gate's live clone → skip.
- [x] `TestGateLeakClassification` pins the five-way matrix (host,
      pre-existing, mid-run foreign, mergegate-prefix variants).
- [x] Canary not deadened: a pre-created foreign dir still fails the
      suite naming the path (validated A/B: fail-with-dir, ok-without).
- [x] Full `internal/pipeline` package green on the fix (see
      /tmp/final-green.log on the box; run concurrent with another task's
      `go test ./...` churning dockerd).
- [x] `arch/pipeline.md` quality-gate section synced with the
      concurrency scoping.
