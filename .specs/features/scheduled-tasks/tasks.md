# Implementation tickets — Scheduled tasks (MAQ-386)

- **Parent spec:** [`../../../ADRs/0026-scheduled-tasks.md`](../../../ADRs/0026-scheduled-tasks.md)
  (ADR-0026, Rev 6)
- **Umbrella:** [MAQ-386](https://linear.app/brisaai/issue/MAQ-386/scheduled-tasks-st-spec-recurring-engine-side-jobs-unattended-on-microvms)
- **Filed:** 2026-12-18, as the authoritative implementation-card ledger for the
  spec-first card. Each card below is self-contained (scope, dependencies,
  acceptance, evidence) so it can be mirrored to Linear without re-deriving the
  design. The sandbox has no Linear credential; the spec PR review is the gate
  before the cards are worked.
- **Hard rule:** No card may add a second spawn path, capacity formula, task
  state machine or board admission writer. ST due rows are candidates for the
  ADR-0023 M0 pass; the existing bridge/taskscheduler/pipeline executes them.

## Dependency graph

```
ADR-0023 M0 admission primitive (or ST-02 implements/exports it)
   └── ST-02 (shared admission: capacity snapshot + advisory lock)
ST-01 (schema + run ledger)
   ├── ST-03 (due detector)
   └── ST-02 ──> ST-04 (materializer + M0 admission lane)
                   ├── ST-05 (run reconciler / verdict projection)
                   ├── ST-06 (guard rails + budgets)
                   └── ST-07 (gateway + web run history)
ST-05 + ST-06 ──> ST-08 (notifications + heartbeat visibility)
ST-04 … ST-08 ──> ST-09 (restart/soak proof + arch docs)
```

External dependency: **F1 ONB-02** provides the provider-neutral
`TicketIssueWriter.CreateIssue` used by ST-04. Do not define a second issue
writer in the ST package. If ONB-02 is not merged, ST stays disabled (no
direct-spawn fallback).

---

## ST-01 — Extend `scheduled_jobs` and grow `job_executions` into the run ledger

**Effort:** M (~1.5 d)
**Depends on:** spec accepted
**Files:** new `internal/db/migrations/NNN_scheduled_tasks.sql` (next free
number; 059 at the time of writing), `internal/db/*_test.go` migration tests.

**Scope**

- Add the ADR-0026 §2 fields to `scheduled_jobs` in place:
  `kind` (`direct|task`, default `direct`), `owner_id`, `priority`
  (`SMALLINT NOT NULL DEFAULT 2 CHECK (priority IN (1,2))`), `repo_slug`,
  `scope` (`task` accepted in v1), `spec_source JSONB`, `budget JSONB`,
  `max_concurrent`, `missed_run_policy`, `consecutive_failures`,
  `auto_disabled_at`, `version`.
- Reconcile legacy `scheduled_jobs` constraints in the same migration:
  - drop `NOT NULL` from `prompt` so `kind='task'` rows use `spec_source`;
  - replace `chk_job_has_target` with a kind-aware constraint: `direct` keeps
    `agent_id`/`soul_template_id` and `prompt IS NOT NULL`; `task` requires
    `owner_id` + `spec_source` and requires `agent_id`/`soul_template_id` to
    be NULL;
  - drop the global `UNIQUE (name)` constraint and replace it with partial
    unique indexes `UNIQUE (name) WHERE kind='direct'` and
    `UNIQUE (owner_id, name) WHERE kind='task'`;
  - keep `cron_expr` and `next_run_at` `NOT NULL` for both kinds (v1 is
    cron-only).
- Extend `job_executions` additively with the run fields:
  `scheduled_for`, `trigger`, `schedule_version`, `status`, `card_id`,
  `card_key`, `card_url`, `task_id` (FK `tasks(id) ON DELETE SET NULL`),
  `pr_url`, `verdict`, `summary`, `artifacts JSONB`,
  `hold_reason`, `held_since`, `error`, `wall_clock_ms`, `budget_ms`,
  `admitted_at`.
- Add a unique index on `(job_id, scheduled_for, trigger)` where
  `scheduled_for IS NOT NULL`; add indexes for run history
  `(job_id, scheduled_for DESC)` and run status. Legacy rows keep
  `scheduled_for NULL` and their current meaning.
- Do not edit existing migrations. No `tenant_id`/RLS work in this card (F-5).

**Acceptance**

- Migration applies on a clean DB and on a DB with legacy `scheduled_jobs` /
  `job_executions` rows; legacy rows remain readable and selectable by the
  current dashboard queries until ST-07 switches them.
- A `kind='task'` row with no `owner_id` or no `spec_source`, or with a
  legacy target set, is refused by the DB constraint; a `kind='direct'` row
  with neither legacy target or no `prompt` is refused.
- Task rows insert with `prompt IS NULL` and per-owner duplicate `name`s are
  allowed, while duplicate names among `direct` rows remain refused and two
  task rows with the same `(owner_id, name)` conflict.
- Duplicate `(job_id, scheduled_for, trigger)` insert is a no-op/conflict, not
  a second run.
- Deleting a job cascades its run rows; deleting a task nulls `task_id` without
  deleting run history.

**Proof:** migration up/rollback test following the existing `dbtest.PgContainer`
pattern; constraint matrix test (direct/task, missing fields, task with legacy
target, missing prompt on direct); name-uniqueness matrix (direct global, task
per-owner) and task-with-null-prompt insert; unique-index duplicate test;
legacy-fixture compatibility query.

---

## ST-02 — Export the M0 admission primitive (capacity snapshot + single writer lock)

**Effort:** M (~1.5 d)
**Depends on:** ADR-0023 M0 (implement it first if it is not already present)
**Files:** new `internal/pipeline/admission.go` + tests; refactor
`internal/pipeline/bridge.go` (`promoteBacklog` / tick order); no ST behavior
yet.

**Scope**

- Implement/extract the ADR-0023 M0 admission primitive as one function/
  component used by the bridge tick:
  - capacity snapshot `free = SANDBOX_MAX_VMS − live legs` using the same
    session accounting as `cmd/maquinista/vm_hibernate.go` (not `ps`, not a
    board read);
  - inflight subtraction and the configured burst cap
    (`MAQUINISTA_PROMOTE_BURST_CAP`);
  - `Admit(n)` plus a typed `HoldReason` (`no_capacity`, `cost_cap`, …);
    ST-04/ST-06 persist it per run as `hold_reason`/`held_since`.
- Run `materialize`/`promote` candidates under one Postgres advisory lock
  (`pg_try_advisory_lock`) so multiple bridge replicas cannot admit in
  parallel. The lock is held only across the candidate snapshot + decision, not
  across slow provider calls where avoidable.
- Preserve ADR-0023 behavior and flags for the backlog lane. ST is not wired
  in this card.
- Record the pass counters the heartbeat needs (`free_slots`, `admitted`,
  `hold_reason`).

**Acceptance**

- With ST disabled, the bridge tick behavior and `MAQUINISTA_PROMOTE` off/on
  paths are unchanged; existing bridge tests pass.
- Two concurrent admission passes cannot both spend the same free slot (lock
  test with two pool connections).
- Capacity never reads `ps` or the board; a test mutates the session/live-leg
  fixture and asserts the derived free count.
- A zero/negative `SANDBOX_MAX_VMS` or zero `MAQUINISTA_PROMOTE_BURST_CAP` is
  handled as “no admission” with a visible hold reason, not an unbounded loop.

**Proof:** `go test ./internal/pipeline/`; concurrency test with two
transactions; fixture test for the capacity snapshot; existing ADR-0023 M0
tests (if they landed separately) remain green.

---

## ST-03 — Make the due loop a run-intent detector only

**Effort:** M (~2 d)
**Depends on:** ST-01
**Files:** `internal/scheduler/scheduler.go`, `scheduler_test.go`,
`cmd/maquinista/cmd_scheduler.go` / `cmd_start.go` wiring, config docs.

**Scope**

- Keep the 30-second transactional due loop and `robfig/cron` timezone/DST
  semantics. For `kind='task'`:
  - normal fire (`N=1` elapsed fire): insert exactly one run row
    `trigger='cron'`, `status='scheduled'`, `scheduled_for=claimed next_run_at`,
    `schedule_version`, keyed by `(job_id, scheduled_for, trigger)`;
  - missed window (`N>1` elapsed fires, latest `L`): insert exactly one row
    with `artifacts={missed_count:N, missed_from:claimed next_run_at,
    missed_through:L}`; under `coalesce` that row is `trigger='catch_up'`,
    `status='scheduled'`, `scheduled_for=L`; under `skip` it is
    `trigger='cron'`, `status='missed'`, `scheduled_for=L` (no catch-up);
  - never emit both a `missed` row and a catch-up row for the same window;
  - apply the RT-01 floor at create/update (actual next two fire gaps ≥15 min),
    the 20-enabled-per-owner cap, and `priority ∈ {1,2}` validation; reject
    invalid rows with explicit errors;
  - advance `next_run_at` to the first fire after `now` and commit atomically
    with the run insert.
- For `kind='task'`, never call `SpawnFunc`, enqueue `agent_inbox`, create a
  card/task, or touch the board. Remove/guard the direct path for task rows.
- Keep the legacy `kind='direct'` path byte-for-byte for internal jobs.
- Add validation helpers shared by the gateway (ST-07) so the API cannot create
  an invalid schedule.
- `run-now` becomes a manual run insert (`trigger='manual'`,
  `status='scheduled'`, `scheduled_for=request time`) subject to the same guard
  rails; it no longer rewrites `next_run_at` into the past.

**Acceptance**

- A due task job produces exactly one run row and no agent/inbox/task/card row;
  a duplicate scheduler pass is idempotent.
- Daemon restart with N>1 missed fires produces exactly one ledger row under
  `coalesce` (`trigger='catch_up'`, `status='scheduled'`,
  `scheduled_for=L`, `artifacts.missed_count=N`) and exactly one row under
  `skip` (`trigger='cron'`, `status='missed'`, `scheduled_for=L`), with no
  catch-up under `skip` and no extra `missed` row.
- A 5-minute cron expression is rejected; a 15-minute one is accepted; DST and
  timezone behavior matches the existing scheduler tests.
- 20 enabled task schedules per owner accepted; the 21st refused; p3/p4
  priorities refused. Manual run-now does not alter `next_run_at`.
- Legacy direct-job tests (inbox injection, soul-template spawn) remain green.

**Proof:** scheduler DB tests (normal fire, duplicate pass, restart/coalesce,
skip, floor, cap, manual run-now); a grep/test asserting the task path contains
no `SpawnFunc`/`EnqueueInbox`/card/task insertion.

---

## ST-04 — Materialize runs into Backlog and admit them through M0

**Effort:** L (~3 d)
**Depends on:** ST-01, ST-02, ST-03; F1 ONB-02 (`TicketIssueWriter`)
**Files:** `internal/pipeline/admission.go` (ST lane), new
`internal/pipeline/scheduled.go` + tests; `internal/pipeline/bridge.go` tick
wiring; provider capability use in `provider.go`/`linear.go` only via F1's
interface.

**Scope**

- Materialization requires both `MAQUINISTA_SCHEDULED_TASKS=on` and
  `MAQUINISTA_PROMOTE=on`. If ST is on while promotion is off, log the
  configuration error once and create no run cards (shadow due rows may still
  be written); never author cards that cannot be promoted.
- In the same bridge tick, under the ST-02 lock, after `claimReady`:
  1. `materializeScheduledRuns`: for each `scheduled` run whose schedule is
     enabled and whose per-schedule/owner caps and daily run cap allow it,
     create one **Backlog** card via `TicketIssueWriter.CreateIssue` with
     `pipeline`, the schedule's `priority` (`1` or `2`), `repo:<slug>` when
     set, and the hidden `maquinista-scheduled-run:<run-id>` marker.
     `CreateIssue` receives a caller-supplied `IssueDraft` initial state:
     ONB-02's `Todo` is the onboarding default, so ST explicitly passes
     `Backlog` and relies on `promoteBacklog` — not the writer — to move the
     card to Todo. Link the card to the run, mark `materialized`, and only then
     allow `computed` budget reservation. If a guard refuses before
     materialization, mark the run `suppressed` with `hold_reason`
     (`concurrency_cap`/`owner_cap`/`run_cap`).
  2. `promoteBacklog`: promote run cards and human Backlog cards through the
     existing M0 capacity decision. Mark the run `admitted` when its card moves
     to Todo (clearing `hold_reason`/`held_since`). If capacity or the owner
     daily compute ceiling holds a run, keep it `materialized` and stamp
     `hold_reason` (`no_capacity`/`cost_cap`) plus `held_since` on the run
     ledger; the UI reads those per-run columns, not just the heartbeat. Do not
     create tasks here.
- Failure handling: provider error/ambiguous create retries with backoff,
  records `materialization_failed`; an unresolved marker reconciles before a
  retry; never fall back to `dispatchJobSpawn`. A missing provider capability
  disables ST with one loud log.
- The existing bridge claim remains the only task creator. When `claimIssue`
  creates the task, copy `scheduled_run_id`, `scheduled_schedule_id` and the
  deadline into task `metadata`; the run reconciler (ST-05) flips it to
  `running`.
- Keep candidate ordering explicit: M0 backlog candidates and scheduled run
  cards compete under the same burst cap; do not reserve slots for ST.
- Add the hidden marker/Metadata helpers and idempotency tests.

**Acceptance**

- Due run → exactly one Backlog card → same/next M0 pass may move it to Todo →
  next bridge claim creates exactly one task. Re-running any step after a crash
  is a no-op.
- With capacity full, the run card waits in Backlog; the run is not failed and
  no direct spawn occurs; the heartbeat carries the hold reason.
- A scheduled run never jumps the queue: it is admitted by the same capacity
  and burst limits as a human card.
- Provider create failure surfaces as `materialization_failed` and retries; a
  deployment without `TicketIssueWriter` never runs ST.
- With ST on and `MAQUINISTA_PROMOTE` off, no run card is authored and one
  configuration-error log is emitted.
- A held run stays `materialized` with persisted `hold_reason`/`held_since`;
  admission clears both; a `run_cap` refusal is `suppressed` with its reason.
- The card carries priority `1`/`2`, repo label, marker and schedule version;
  task metadata links back to the run.

**Proof:** DB + fake-provider tests (materialize, duplicate marker, ambiguous
create/reconcile, no capability, full capacity); bridge integration test
proving the task is created by `claimIssue`, not ST; grep proving no
`SpawnFresh`/`EnsureAgent` call in the ST path.

---

## ST-05 — Project run status, artifacts and verdicts from the pipeline

**Effort:** M (~2 d)
**Depends on:** ST-04
**Files:** new `internal/pipeline/scheduled_runs.go` + tests; possibly
`internal/db` run helpers; hook into the existing bridge/sync tick.

**Scope**

- Add an idempotent run reconciler on the bridge tick (or a small pass next to
  it) that maps existing state to run states per ADR-0026 §5:
  `materialized → admitted → running → succeeded|failed|parked`, plus
  `suppressed`/`missed` from ST-03 and `materialization_failed` from ST-04.
- Use only durable sources: card mapping (`ticket_issue_map`), `tasks.status`,
  PR URL, verdict/task_context records. Do **not** parse transcripts or infer
  failure from silence.
- Copy `pr_url`, `verdict`, `summary`, `artifacts` (card/task/PR/run-log links)
  and `wall_clock_ms` into the run. Preserve `hold_reason`/`held_since` while
  a `materialized` run is held in Backlog and clear them on `admitted`;
  terminal success is task `done`; a parked task is `parked`;
  failed/spawn-churn/budget kills are `failed`.
- Feed terminal results into `consecutive_failures` and auto-off (ST-06 owns
  the policy/counter transaction, expose the hook).
- Keep legacy `job_executions` rows untouched; the reconciler only operates on
  rows with `scheduled_for`/task linkage.

**Acceptance**

- Every transition is guarded/idempotent; duplicate ticks cannot append more
  than one terminal record or overwrite a terminal run with a stale earlier
  status.
- A run that reaches a PR/reviewer/fixer cycle stays `running` until the task's
  real terminal state; a needs-human park surfaces the pipeline reason as
  `parked`, not `succeeded`.
- The web projection contains links and structured verdicts/failure reasons
  with no transcript reads.
- Daemon restart mid-run resumes projection from DB state without duplicating
  the terminal event.

**Proof:** table-driven state tests with fake tasks/mappings/verdicts; a
restart/duplicate-tick test; a grep asserting the reconciler does not open
transcript files.

---

## ST-06 — Enforce RT-01 guard rails and cost budgets

**Effort:** M (~2 d)
**Depends on:** ST-01, ST-03, ST-04, ST-05
**Files:** scheduler validation helpers, `internal/pipeline/scheduled.go`,
`internal/pipeline/admission.go`, `internal/taskscheduler` deadline/park hook
+ tests.

**Scope**

- Enforce and test the ADR-0026 §6 limits:
  - 15-minute floor, 20 enabled per owner, and `priority ∈ {1,2}`
    (create/enable paths);
  - per-schedule `max_concurrent` (default 1) and owner-wide in-flight cap
    (`MAQUINISTA_SCHEDULED_MAX_INFLIGHT_PER_OWNER`, default 1 until F2);
  - per-schedule daily run/compute caps from `budget`, plus per-owner daily
    ceilings `MAQUINISTA_SCHEDULED_OWNER_MAX_RUNS_PER_DAY` (default 100) and
    `MAQUINISTA_SCHEDULED_OWNER_MAX_COMPUTE_MINUTES_PER_DAY` (default 600,
    replaced by F2 plan quotas; never derived from schedule budgets). Owner
    caps aggregate across all of an owner's schedules and a run must satisfy
    both schedule and owner caps, with reservation at admission and
    reconciliation at terminal;
  - per-run wall-clock budget enforced via the existing task freeze/park
    machinery using `metadata.scheduled_deadline` (no transcript archaeology);
  - automatic disable on the 10th consecutive `failed`/`parked` run, one
    notification, `auto_disabled_at` stamped; manual re-enable resets the
    streak.
- Suppression/hold reasons are recorded on the run ledger
  (`hold_reason`/`held_since`: `concurrency_cap`, `owner_cap`, `run_cap`,
  `no_capacity`, `cost_cap`) and terminal budget kills as
  `failed`/`budget_exceeded` in `error`; admissions held by daily cost are
  not counted as failures.
- Platform ceilings clamp schedule budgets; invalid/negative values rejected.
- Use guarded transitions/atomic increments; no hand-edited counters.

**Acceptance**

- A second run of the same schedule cannot materialize while the first is
  in-flight; a second schedule over the owner cap is suppressed visibly.
- The 10th consecutive failure disables the schedule; the 9th does not.
  Success resets the streak; auto-off survives restart and does not resume on
  its own.
- A run exceeding `max_run_minutes` is stopped via the existing park/freeze path
  and recorded `failed`/`budget_exceeded`; daily `cost_cap` leaves the run
  `materialized` in Backlog with `hold_reason=cost_cap` and `held_since`, does
  not burn the streak, and clears both fields on `admitted`.
- Owner daily caps count the aggregate across two different schedules of the
  same owner, and per-schedule caps still apply independently.
- A budget reservation is released/reconciled on success and on every failure
  path; no double-count across retries.

**Proof:** policy table tests (9/10 failures, reset, caps, reservations,
deadline), DB atomicity tests, restart test for auto-off; a test proving a
cost-held run never reached a spawned agent.

---

## ST-07 — Gateway and web run-history surface

**Effort:** M (~2 d)
**Depends on:** ST-01, ST-04, ST-05
**Files:** `internal/gateway/dashboard_jobs.go` (+ routes/tests),
`arch/gateway.md` if the route table changes; `maquinista-ui` jobs/schedules
pages, hooks, types, Vitest/Playwright.

**Scope**

- Extend the existing jobs surface rather than adding a parallel API:
  - list/create/update/enable/disable task schedules (validation from ST-03);
  - `POST run-now` inserting a manual run, not a `next_run_at` hack;
  - run history per schedule and run detail (status, links, verdict, failure
    summary, next/last run, auto-off reason, per-run `hold_reason` and
    `held_since`);
  - owner scoping when an authenticated owner exists (F-5); until then the
    deployment owner only.
- Web app: schedule list + detail/run history in the existing authenticated
  shell. Minimal controls only; cron builder polish is out of scope. Never read
  transcripts or provider tokens in the UI.
- Preserve existing legacy direct-job rows in the list (read-only/legacy badge)
  so operators do not lose them during migration.
- Keep the route thin: gateway calls the scheduler/run projection helpers; no
  business logic duplicated in TypeScript.

**Acceptance**

- Create → due → materialized → running → succeeded links are all visible
  without a DB query or transcript; a failed/parked/auto-off run shows the
  structured reason and remediation (“re-enable” for auto-off).
- Invalid floor/cap/spec/budget/priority combinations are rejected with stable
  errors and actionable copy; run-now does not shift `next_run_at`.
- A cost/capacity-held run renders the persisted `hold_reason`/`held_since`
  from the run detail even when the heartbeat is stale.
- Legacy direct jobs remain visible and unchanged.
- Unauthorized/cross-owner access is refused and audited like existing
  dashboard routes.
- UI build/lint/type-check and Vitest pass; Playwright covers the happy path,
  auto-off, cost/concurrency hold, and both no-capability/invalid-schedule
  failure states with mocked gateway responses.

**Proof:** gateway handler tests; `make dashboard-web-test`; targeted
Playwright; source scan proving no transcript/provider-secret access from UI.

---

## ST-08 — Notifications and scheduler visibility

**Effort:** S (~1 d)
**Depends on:** ST-05, ST-06
**Files:** `internal/pipeline/notify.go` reuse or a thin scheduled-run notifier,
`internal/db/migrations/NNN_scheduled_heartbeat.sql` (or extend
`bridge_heartbeat` in ST-01), `arch/database.md` / `arch/pipeline.md` updates
after merge.

**Scope**

- Emit exactly one notification per terminal event worth surfacing (failure,
  park, auto-off, first cost-cap hold per day) through the existing pipeline
  notify / `agent_outbox` → relay → dispatcher path. Link the run/card/task/PR;
  include the budget/guard reason; no transcript or secrets.
- Extend the heartbeat with ST counters: `due`, `materialized`, `admitted`,
  `suppressed`, `hold_reason`, `last_fire_at`, `consecutive_failures` summaries.
  A schedule that is due but cannot materialize is visible.
- Web app reads the same run ledger; notifications are best-effort and never
  roll back a state transition.
- Add an operator alarm when a schedule is enabled but has not fired/moved for
  an unexpected window (no silent starvation).

**Acceptance**

- Auto-off, park, failure and cost/concurrency hold each produce at most one
  notification per run/episode across restarts and duplicate ticks.
- Notification text has links + reason and no tokens/transcripts.
- Heartbeat counters are updated on every admission/materialization pass and
  survive restart; an enabled schedule with a stuck due row is detectable.
- Delivery failure does not change the run/schedule state.

**Proof:** notifier tests with a fake mailbox, duplicate/restart test, payload
secret scan, heartbeat integration test.

---

## ST-09 — Restart/soak proof and architecture docs

**Effort:** M (~1.5 d)
**Depends on:** ST-04, ST-05, ST-06, ST-07, ST-08
**Files:** new `docs/scheduled-tasks.md` (operator + user flow), `arch/*.md`
updates (`pipeline`, `database`, `sandbox`, `dashboard`/gateway index),
e2e/soak script or runbook, `.specs/STATE.md` if used by the repo.

**Scope**

- Document the product flow and every guard-rail outcome: floor, caps,
  auto-off, missed-run policy, cost hold, provider outage/materialization
  failure, repo/scope validation.
- Add an end-to-end proof on a real microVM fleet: create an internal schedule
  → fire → materialize card → M0 capacity admission → claim → implementor →
  PR → review/merge → run `succeeded`; include capacity-full hold and
  provider-create failure runs.
- Restart test: stop the daemon across a due window; verify one coalesced
  catch-up, no duplicate run/card/task, in-flight runs survive adoption, and
  auto-off/streak state survives.
- Soak: one or more internal schedules run unattended for two weeks; record
  run counts, failures, auto-offs, cost holds, and demonstrate failures are
  diagnosable from run history + links without transcripts. If the two-week
  soak cannot be completed in the implementation PR, record the harness and a
  dated follow-up gate — the DoD is not “merged”, it is “soaked”.
- Update arch docs to the shipped behavior only; do not claim ST shipped while
  flags default off.

**Acceptance**

- A reviewer can follow the runbook to reproduce every status transition and
  guard-rail outcome with commands/links.
- The restart proof shows no duplicate runs/cards/tasks and no direct spawn.
- The soak report is a dated evidence file with schedule ids, run ids and
  failure links; it explicitly covers the `coalesce` and auto-off paths.
- Docs contain no stale “scheduler spawns directly” statements for product
  schedules; legacy `kind='direct'` is clearly marked frozen/internal.
- `go test ./...`, `go vet ./...`, and the ST gateway/UI tests pass; the
  no-second-writer/no-second-spawn grep assertions from ST-03/ST-04 are part of
  the gate.

**Proof:** run-log/evidence file with timestamps and links; restart transcript;
two-week soak report; full test/vet gate; arch link check.

---

## Filing note

The cards above are the derived implementation tickets for MAQ-386. They are
filed in this repository as the spec-first ledger (no Linear credential exists
in the sandbox). When mirroring to Linear, keep the card titles/bodies as
written and add the parent relation to MAQ-386; add a blocking relation from
every card to the ADR-0023 M0 implementation card (or ST-02 if it is the first
M0 code) and from ST-04 onward to F1 ONB-02. Do not split the admission
primitive across cards, do not add a second issue-writer/provider seam, and do
not let any card introduce a direct spawn for `kind='task'` schedules.
