# MAQ-289 SpawnFresh provider-awareness — plan

## Goal

The 07/12 flip of `MAQUINISTA_SANDBOX_BACKEND=firecracker` is inert for the
pipeline: reconcile/respawn honors the backend (real VMs, transcript
mirrors), but pipeline/job spawns go through `agentspawn.SpawnFresh`, which
is hard-wired to tmux (`tmux.EnsureSession` → `tmux.NewWindow` → tmux
`WaitForReady`). Journal evidence: pi panes spawn as tmux, 0 firecracker
processes, `Monitor: source vm discovered 0 sessions`. Make `SpawnFresh`
route through the sandbox provider and decide the task-worktree→guest story.

Honesty note: the investigation (role-by-role dependency audit) preceded
this spec write-up; plan and checks land together with the first commit, and
no implementation commit ships before both exist.

## Findings (the decision input)

Every role SpawnFresh mints needs a host resource a guest cannot reach:

- implementor/fixer: worktree RW + credentialed `git push`/`gh` (the PR is
  the deliverable, migration 035) + `maquinista-done` (Postgres write from
  the pane; guests hold no DB creds — ADR-0014 P4).
- reviewer: worktree RO (plan.md, checks.md, diff are files in cwd).
- merger/healer: gh/git with credentials + completion verbs.
- The egress proxy refuses credentialed CONNECT by design (ADR-0014), so
  git-sync (option A) cannot deliver a private-repo PR from a guest.
- Image staging (option B) stages in but has no write-back or completion
  channel; a one-way stage serves no pipeline role.
- Guest rootfs bakes node + pi only — no Go toolchain, so a guest worker
  cannot produce the green proof its soul requires ("never signal done with
  a red proof").

Decision (ADR-0021): provider-aware SpawnFresh with a **default-deny
host-bound role pin**; pipeline roles stay tmux-native through P7; the
guest-capable set is the cutover seam.

## Scope

- `internal/agentspawn/agentspawn.go`:
  - `FreshParams.Prov` — the daemon sandbox provider (nil = legacy).
  - `GuestCapableRoles` — empty map, documented as the decision + cutover
    seam; `backendFor` resolves nil (tmux-native) vs provider.
  - `spawnFreshVM` — firecracker branch mirroring reconcile `respawnAgent`:
    `cmd=""` (static runner profile + transcript mirror), cwd
    `sandbox.GuestWorkDir`, no tmux readiness wait, agents row `cwd` set to
    the guest path (reconcile respawn feeds it back as PTY cwd).
  - `guestEnvFrom` — strips host-shaped env before a VM spawn
    (`DATABASE_URL`, the tmux-only `$PATH` literal, `MAQUINISTA_DONE`),
    sets `RUNNER_TYPE` to the resolved profile, keeps model override.
  - `ResolveRunnerCmd` gains a target-backend parameter deciding the
    DATABASE_URL question per TARGET substrate (mixed fleets are a steady
    state since MAQ-288 — tmux-native panes under a firecracker fleet need
    the DB as much as ever).
- `internal/sandbox/sandbox.go`: `GuestWorkDir = "/work"` constant (the
  mkrootfs-baked guest work dir; previously a string literal scattered in
  tests).
- `cmd/maquinista`: thread the provider through the three SpawnFresh call
  sites (`pipelineReviewerSpawner`, `ensureTaskWorker`, `dispatchJobSpawn`)
  and pass explicit target backends in `respawnAgent` (`prov.Backend()`) and
  tier-3 `spawn_topic_agent` (`"tmux"` — always mints tmux-native panes).
- `ADRs/0021-task-worktree-guest-boundary.md` + README row; `arch/
  sandbox.md` + `arch/pipeline.md` sync (AGENTS.md duty).

## Non-goals

- No guest-capable role is added — the map stays empty (ADR-0021).
- No worktree staging mechanism, no guest completion channel, no egress
  changes — P5/P6 scope, listed as unblock conditions in the ADR.
- No behavior change for tmux-fleet deployments: with backend=tmux (or
  Prov=nil) the code path is byte-equivalent to before, modulo the
  DATABASE_URL decision now keyed on the explicit target instead of the
  fleet global (identical result when fleet==target).

## Risks

- The empty `GuestCapableRoles` map makes the VM branch unreachable in
  production until P5/P6: deliberate (fail-closed). Mitigated by tests
  covering both routing decisions and the env grooming.
- DATABASE_URL per target: a future spawn path passing the wrong backend
  would silently strip credentials. Mitigated by
  `TestResolveRunnerCmd_DatabaseURLByTargetBackend` pinning the matrix.
- Acceptance bullet 3 of the task ("0 tmux panes for pipeline roles") is
  deliberately NOT met — flagged here and in the ADR/PR, per the
  task-vs-reality boundary. Forcing it would park every task needs-human
  (credential + completion + proof walls).
