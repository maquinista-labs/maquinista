# ADR-0026: Scheduled tasks — engine-owned cadence, M0 admission, unattended microVM runs

- **Status:** Proposed (2026-12-18) — **spec-first**. This ADR fixes the
  product contract, cadence, data model and admission path; implementation is
  deferred to the derived cards in
  [`../.specs/features/scheduled-tasks/tasks.md`](../.specs/features/scheduled-tasks/tasks.md)
  (ST-01 … ST-09). No implementation code is attached to this ADR.
- **Date:** 2026-12-18
- **Deciders:** repo owner
- **Scope:** the scheduled-task (ST) product lane named by ADR-0009 Rev 6:
  user-owned recurring work that executes unattended on microVMs, its schedule
  and run model, the cadence of the engine-side due loop, admission against
  sandbox capacity, run history/verdict surfacing, and the RT-01 guard rails.
  **Product surface:** web app first (ADR-0019/0020), with Telegram as the
  existing notification/delivery leg.
- **Out of scope:** cron-expression UI polish, billing/metering tiers
  (postponed product-wide per ADR-0009 Rev 7, 2026-12-26),
  non-Linear providers, migration of legacy internal `direct` jobs to the
  product lane, replaying every missed fire, and a second task/admission state
  machine.
- **Depends on:** ADR-0023 (engine-owned admission; the M0 promotion machinery
  this ADR reuses), ADR-0005/0006 (pipeline + `TicketProvider` seam),
  ADR-0016 (repo registry + per-task worktrees), ADR-0022 (bounded VM
  lifetime), ADR-0011 RT-01 (routines guard rails), ADR-0009 Rev 6 (ST lane).
  F-5 (identity/ownership) and F1 ONB-02 (provider issue writer) are product
  dependencies for user-facing schedules.
- **Reuses, does not replace:** `internal/scheduler` (cron source),
  `scheduled_jobs` + `job_executions` (extended in place), the bridge intake
  and M0 promotion pass, `taskscheduler`, the pipeline reviewer/fixer/merger
  state machine, and the existing notify/outbox/relay/dispatcher legs.

## Context

Rev 6 names scheduled tasks as a core product lane: “automated scheduled tasks
run unattended on top of microVMs”, with compute fully opaque to the client.
The PRD places ST fourth (`F0 → F-5 → F1 → ST → F-4 → F-3`) and defines the
bar: schedules survive a daemon restart, run unattended for two weeks, and
failures are diagnosable without transcript archaeology. It also adopts the
RT-01 routines guard rails wholesale: a 15-minute floor, a per-person cap of 20
enabled routines, and auto-off after ten consecutive failures.

Today scheduling exists as an internal substrate, not a product:

- `internal/scheduler/scheduler.go` claims due `scheduled_jobs` rows
  (`FOR UPDATE SKIP LOCKED`) and advances `next_run_at` via `robfig/cron`.
  For a legacy row it enqueues an `agent_inbox` row; for a row with
  `soul_template_id` it calls `SpawnFunc` (`cmd/maquinista/cmd_start.go:407`).
- `cmd/maquinista/cmd_job_dispatch.go` (`dispatchJobSpawn`) spawns a fresh
  agent directly with `agentspawn.SpawnFresh`, then records a
  `job_executions` row. It performs **no capacity admission** of its own; a
  fire either lands or the provider later refuses the boot.
- `scheduled_jobs` (migrations 010/030) has cron/timezone, an agent or soul
  template, a prompt, and `next_run_at`; `job_executions` has only
  `started_at`/`ended_at`/`agent_id`. There is no ownership, repo/scope, spec
  source, budget, run status, task/card/PR link, verdict, or failure streak.
- The gateway jobs surface (`internal/gateway/dashboard_jobs.go`) is thin CRUD
  over those rows; “run-now” moves `next_run_at` into the past. Run history is
  an agent-row join, not a run ledger.
- The only known product-adjacent scheduler today is external Hermes crons.
  ADR-0023 rejected that pattern for backlog promotion: an external wall-clock
  script must reconstruct capacity from `ps`/the board and becomes a second
  writer over decisions the engine already owns. ST must not repeat it.

The engine already has the two pieces ST needs:

1. **An engine-owned due loop** — `scheduler.Run` is already a daemon goroutine
   with transactional claiming and idempotent fire keys.
2. **A capacity-aware admission design** — ADR-0023's M0 promotion pass runs
   on the existing bridge tick, computes free slots from the engine's own
   session accounting (`SANDBOX_MAX_VMS` − live legs, the same facts
   `cmd/maquinista/vm_hibernate.go:36` uses to evict), and moves a backlog card
   into intake only when capacity allows. It is the one place allowed to make
   an admission decision over the board.

What is missing is the ST-specific run model and the rule that a due schedule
is a **candidate for that single admission writer**, never a direct spawn.

> **Dependency note:** ADR-0023 is currently Proposed; its M0 pass may not be
> deployed yet. ST does not invent a parallel capacity rule while waiting.
> ST-02 lands/exports the M0 admission primitive first; ST remains disabled
> until it exists. If M0 is unavailable, a due run stays in the run ledger as
> `scheduled`/`materialized`; it never falls back to `dispatchJobSpawn`.

## Options considered

| Option | Verdict | Effort |
|---|---|---|
| **A. Keep external cron scripts as the ST implementation** | Rejected. Repeats ADR-0023's defect: an external writer reconstructs capacity, owns a second state file, and leaves slot-hours idle between wall-clock ticks. It also cannot satisfy restart-safe run history. | S |
| **B. Let the scheduler spawn directly, with its own capacity check** | Rejected. A second capacity rule and a second spawn path diverge from the pipeline's admission, freeze, retry and reviewer machinery; the scheduler would become a second writer over work admission. | M |
| **C. Engine cadence writes run intents; the M0 admission pass turns eligible runs into normal board work; the existing pipeline executes** | **Chosen.** One cadence owner, one admission writer, one task/pipeline state machine. The schedule never spawns. | L |
| **D. Build a separate ST queue and executor** | Rejected. Duplicates tasks, agent lifecycle, review/merge gates and run history; violates the state-machine-first rule. | L |
| **E. Full scheduling product surface now (calendar, cron builder, billing)** | Rejected for this ADR. Run history/status is required for the DoD; cron UI polish and billing are explicitly out of scope. | L |

## Decision

### 1. Lane boundary — what ST is, and what it is not

ST is a **recurring source of normal pipeline work**. A schedule describes
*when* and *what* to run; it does not own an executor.

- A schedule fires a **run**. A run becomes a card in the pipeline's Backlog,
  then passes through the same M0 admission, bridge claim, task scheduler,
  implementor, reviewer/fixer, and merge gates as any user-created card.
- ST adds **no new task statuses**, no new agent role, no new review loop, and
  no in-memory executor. The only new states are run-ledger states.
- The existing `kind='direct'` `scheduled_jobs` behavior (inbox injection /
  fresh-agent `SpawnFunc`) is **frozen for legacy internal jobs**. The product
  API only creates `kind='task'` rows. Direct jobs are not an alternate ST
  execution path and are not exposed as product schedules.
- When ST is enabled, it requires a provider issue writer (`TicketIssueWriter`,
  F1 ONB-02). A deployment without one logs once and keeps ST off; it must not
  fall back to direct spawning.

### 2. Task model

Extend `scheduled_jobs` in place; do not create a second schedule table.

| Field | Meaning |
|---|---|
| `kind` | `direct` (legacy internal job) \| `task` (product ST). Default `direct` for existing rows. |
| `owner_id` | Owning user/tenant from F-5. Before F-5 the deployment singleton is `deployment`. Required for `kind='task'`. |
| `name`, `cron_expr`, `timezone`, `enabled`, `next_run_at`, `last_run_at` | Existing schedule fields; timezone-aware cron semantics unchanged. `cron_expr` and `next_run_at` remain required for both kinds (v1 is cron-only). |
| `priority` | Issue priority for run cards: `1` \| `2`, default `2`. ADR-0023 M0 Layer 1 admits only `{1,2}`, so v1 rejects p3/p4 at create/update; every materialized run card is immediately eligible for the normal capacity pass (no idle-fill or reserved-slot dependency, and the §3 latency bound holds). |
| `repo_slug` | `MAQUINISTA_REPOS` entry (ADR-0016). Empty = deployment default repo. The run card carries `repo:<slug>` when non-default. |
| `scope` | Workspace scope. **v1 accepts only `task`** (per-run isolated worktree). `shared`/`agent` are rejected at create/update until their cross-run contamination rules are specified. |
| `spec_source` | JSONB describing where the run brief comes from. v1 ships `{"kind":"inline","prompt":"…","context":"…"}`. Reserved future kinds: `repo_file` (path+ref) and `issue` (copy from an existing card). Unknown kinds are rejected, never guessed. |
| `budget` | JSONB per-schedule operational caps: `max_run_minutes`, `max_runs_per_day`, `max_compute_minutes_per_day`. Schedule caps can only tighten, never raise, the owner daily ceilings below; platform ceilings clamp user values. |
| `max_concurrent` | Per-schedule in-flight cap. Default 1; hard platform ceiling. Counts runs in `scheduled`, `materialized`, `admitted` and `running`. |
| `missed_run_policy` | `coalesce` (default) \| `skip`. See §3. |
| `consecutive_failures` | Count of terminal failed/parked runs since the last success. |
| `auto_disabled_at` | Set when RT-01 auto-off fires; clears on an explicit manual re-enable, which also resets the streak. |
| `version` | Monotonic schedule revision. A run records the version it was created from. |

Owner-level daily ceilings are deployment config, not derived from schedule
budgets: `MAQUINISTA_SCHEDULED_OWNER_MAX_RUNS_PER_DAY` (default `100`) and
`MAQUINISTA_SCHEDULED_OWNER_MAX_COMPUTE_MINUTES_PER_DAY` (default `600`).
They apply to the aggregate across all schedules owned by the owner and are
replaced by F2 plan-quota fields when those land. A run must satisfy both its
schedule's caps and the owner aggregate; schedule budgets never sum or max into
the owner ceiling.

Migration must reconcile the legacy `scheduled_jobs` constraints in place:

- The existing `chk_job_has_target` constraint is replaced with a kind-aware
  constraint: a `direct` row still needs `agent_id` or `soul_template_id` and
  `prompt IS NOT NULL`; a `task` row needs `owner_id` + `spec_source`, and must
  leave `agent_id` and `soul_template_id` NULL.
- `prompt` is currently `NOT NULL`; drop `NOT NULL` so `kind='task'` rows use
  `spec_source` instead, while the kind-aware check keeps it required for
  `kind='direct'`.
- `name` is currently globally `UNIQUE`; drop that constraint and replace it
  with two partial unique indexes: `UNIQUE (name) WHERE kind='direct'`
  (preserves legacy operator names) and `UNIQUE (owner_id, name) WHERE
  kind='task'` (per-owner names; `owner_id` is required for task rows).
- `cron_expr` stays `NOT NULL` for both kinds.

The run ledger is the existing `job_executions` table, grown additively so old
rows stay valid. Product code calls these rows **runs**:

| Field | Meaning |
|---|---|
| `id`, `job_id`, `started_at`, `ended_at` | Existing identity/time fields. Legacy rows keep their original shape. |
| `scheduled_for` | The fire timestamp the run represents (not the wall clock when it was processed). |
| `trigger` | `cron` \| `manual` \| `catch_up`. |
| `schedule_version` | Version of the schedule that produced the run. |
| `status` | `scheduled` → `materialized` → `admitted` → `running` → terminal `succeeded`/`failed`/`parked`; plus `missed`, `suppressed`, `materialization_failed`. |
| `card_id`, `card_key`, `card_url` | The run card created for admission. |
| `task_id` | The normal pipeline task created when the bridge claims the run card. |
| `pr_url`, `verdict`, `summary` | Result projection from the existing task/pipeline records. |
| `artifacts` | JSONB links/metadata for the web app (card, task, PR, run log); no transcript parsing. |
| `hold_reason`, `held_since` | Per-run hold/refusal state: why the run is waiting or was refused (`no_capacity`, `cost_cap`, `concurrency_cap`, `owner_cap`, `run_cap`), and when the current hold began. `held_since` is NULL for non-held rows; both clear on `admitted`. |
| `error`, `wall_clock_ms`, `budget_ms` | Failure reason, actual compute, reserved budget. |
| `admitted_at` | When M0 admitted the run card (Backlog → Todo). |

A unique index on `(job_id, scheduled_for, trigger)` makes a fire and its
catch-up idempotent. Legacy rows have `scheduled_for NULL` and are unaffected.
Run-card creation also carries a hidden `<!-- maquinista-scheduled-run:<run-id>
-->` marker so an ambiguous provider create can be reconciled instead of
duplicated.

### 3. Cadence — engine-owned, restart-safe, coalesced

One due loop owns wall-clock time. `scheduler.Run` keeps its 30-second poll and
transactional claim, but for `kind='task'` it **only** does this:

1. Claim a due row with `FOR UPDATE SKIP LOCKED`.
2. With `robfig/cron` in the row's timezone (honoring DST), compute `N` = the
   number of scheduled fire times in `[claimed next_run_at, now]`, `L` = the
   latest such fire, and the next fire strictly after `now`.
3. Insert **exactly one** run row for the claimed window, keyed by
   `(job_id, scheduled_for, trigger)`:
   - `N = 1` (normal fire): `trigger='cron'`, `status='scheduled'`,
     `scheduled_for = claimed next_run_at`.
   - `N > 1` (missed window — daemon down/behind across several fires):
     `artifacts` records `missed_count=N`, `missed_from = claimed next_run_at`,
     `missed_through = L`.
     - `coalesce` (default): one row `trigger='catch_up'`, `status='scheduled'`,
       `scheduled_for = L`. That single catch-up row represents the whole
       missed window; there is no separate `missed` row.
     - `skip`: one row `trigger='cron'`, `status='missed'`, `scheduled_for = L`;
       no catch-up row is created.
   - policy/guard refusal evaluated by the due loop (e.g. disabled/auto-off):
     one row with the applicable trigger and `status='suppressed'`,
     `scheduled_for = L` (or the claimed `next_run_at` when `N=1`), and
     `hold_reason` set.
4. Advance `next_run_at` to the first fire strictly after `now` and commit in
   the same transaction as the run insert.
5. **Never** create a card, task, agent, inbox row, or sandbox in this path.

Coalesce and skip both insert exactly one ledger row per missed window — never
an extra `missed` row alongside a catch-up — and neither replays earlier
firings. A manual `run-now` is separate: one row with `trigger='manual'`,
`status='scheduled'`, and `scheduled_for = request time`.

Effective cadence is subject to the RT-01 floor: a schedule whose next two
fires are closer than **15 minutes** is rejected at create/update. Manual
`run-now` is not a recurring fire and bypasses the floor, but still passes
concurrency/cost guard rails.

Cadence summary:

| Job | Today | After |
|---|---|---|
| Due detection | 30 s scheduler poll | unchanged (30 s, transactional) |
| Missed fires | implicit collapse to one catch-up | explicit `coalesce`/`skip`, exactly one run ledger row (`catch_up`/`scheduled` or `cron`/`missed`), never replay-all |
| Admission | direct spawn (legacy) or none | M0 pass on the bridge tick, capacity-aware |
| Board claim | not involved for ST | existing bridge claim of the run card |
| Execution | direct fresh agent | existing task scheduler → implementor → review/merge |
| Run status | start/end only | durable run ledger projected from card/task/pipeline |
| External cron | Hermes wall-clock scripts | none for ST; engine-owned only |

Worst-case start latency for a cron fire is one scheduler poll + one bridge
tick for materialization/promotion + one bridge tick for claim (≈2–3 minutes
at defaults), which is acceptable for scheduled work and does not justify a
second cadence.

### 4. Admission — reuse M0, never a second writer

The M0 admission pass from ADR-0023 is the **only** actor that admits work
against sandbox capacity. ST extends its candidate sources; it does not add a
new capacity calculation, spawner, queue, or board writer.

The pass runs inside the existing bridge tick, under a single Postgres
advisory lock so multiple bridge replicas cannot both admit:

```
claimReady()                    // existing: Todo cards -> task rows
materializeScheduledRuns()      // ST: eligible run -> Backlog run card
promoteBacklog()                // existing M0: Backlog -> Todo, capacity-gated
```

- **`materializeScheduledRuns` is a card author, not an admitter.** For each
  `scheduled` run that passes per-schedule and per-owner concurrency caps, the
  schedule's daily run cap, and the owner aggregate daily run ceiling
  (`MAQUINISTA_SCHEDULED_OWNER_MAX_RUNS_PER_DAY`, default `100`), it creates one
  card in **Backlog** through the existing `TicketIssueWriter` capability. A
  run refused by these pre-materialization guards is marked `suppressed` with
  the matching `hold_reason` (`concurrency_cap`, `owner_cap`, `run_cap`) and
  `held_since` NULL. The `IssueDraft` initial state is
  caller-supplied: ONB-02's `Todo` default is onboarding-specific, so ST passes
  `Backlog` explicitly. The card carries:
  - title/body rendered from `spec_source`;
  - `pipeline` label and the schedule's `priority` (`1` or `2`, default `2`,
    never “No priority”), so the card is eligible for M0 Layer 1 admission;
  - `repo:<slug>` when configured;
  - the hidden run marker for idempotency;
  - the run's budget fields carried into the body/metadata.

  It links the card to the run and marks it `materialized`. It never moves the
  card to Todo and never creates a task.
- **`promoteBacklog` remains the only Backlog → Todo writer.** It computes
  `free = SANDBOX_MAX_VMS − live legs` from the engine's session accounting
  (`vm_hibernate.go`), not from `ps` and not from a board read, subtracts
  in-flight legs, applies the M0 burst cap, and promotes run cards exactly like
  human backlog cards. The run becomes `admitted` when its card enters Todo.
- **The bridge claim remains the only Todo → task writer.** On the next tick,
  `claimReady` claims the admitted run card through `claimIssue`, provisioning
  the per-task worktree and creating a normal `tasks` row. The run becomes
  `running` when that task is claimed/dispatched.
- **ST cannot bypass a full engine.** There is no “scheduled” priority flag,
  reserved slot, or direct `EnsureAgent` call. If capacity is full, the run
  card waits in Backlog with `status='materialized'`, `hold_reason='no_capacity'`,
  and `held_since` stamped on the run ledger (the heartbeat aggregates the
  same fact); the schedule is not failed for lack of capacity.

`MAQUINISTA_PROMOTE` continues to control the backlog lane, while
`MAQUINISTA_SCHEDULED_TASKS` controls ST. **ST materialization requires both
flags on.** With `MAQUINISTA_PROMOTE` off, `promoteBacklog` never runs, so an
ST-authored Backlog card could never be admitted; when
`MAQUINISTA_SCHEDULED_TASKS=on` and `MAQUINISTA_PROMOTE` is off/unset, the
bridge logs the configuration error once and keeps ST materialization disabled
(no run cards are authored). Due detection may still write shadow run rows for
observability, but they do not materialize. Enabling ST never enables a
separate promoter. If the admission primitive is unavailable (ADR-0023 not
deployed), ST refuses to materialize and logs once.

Cost admission is part of the same pass: before promoting a run card,
`promoteBacklog` checks the schedule's daily compute cap from
`budget.max_compute_minutes_per_day` and reserves `budget.max_run_minutes`
against the owner aggregate daily compute ceiling
(`MAQUINISTA_SCHEDULED_OWNER_MAX_COMPUTE_MINUTES_PER_DAY`, default `600`).
Both caps apply; neither is derived from the other. If either reservation would
exceed its ceiling, the run stays in Backlog with `status='materialized'`,
`hold_reason='cost_cap'`, and
`held_since` stamped (not a failure, not a retry storm); it can promote on the
next day/window. The hold columns are persisted per run and cleared when the
run becomes `admitted`; the reservation is reconciled to actual wall clock when
the run terminates.

### 5. Execution and result lifecycle

A materialized run card is ordinary pipeline work. The only ST-specific data
rides in task metadata (`scheduled_run_id`, `scheduled_schedule_id`,
`scheduled_deadline`) and the hidden card marker.

Run status projection is deterministic and idempotent:

| Run status | Source of truth |
|---|---|
| `scheduled` | Scheduler inserted a normal fire or catch-up run candidate. |
| `materialized` | M0 pass created the Backlog card; also the status while a run is held in Backlog (`hold_reason` = `no_capacity` \| `cost_cap`, `held_since` set). |
| `admitted` | M0 promotion moved the card to Todo; clears `hold_reason`/`held_since`. |
| `running` | Bridge task `claimed` / implementor dispatched. |
| `succeeded` | Task reached `done` (the existing pipeline's terminal success). |
| `parked` | Task is `pending_approval` / needs-human. |
| `failed` | Task `failed`, spawn churn cap, invalid worktree, or budget exceeded. |
| `suppressed` | Guard refused a fire/run before materialization (`concurrency_cap`, `owner_cap`, `run_cap`); reason recorded in `hold_reason`, `held_since` NULL. |
| `missed` | Missed-window row under `skip`; no catch-up is created. |
| `materialization_failed` | Provider/card-write failure; retried with backoff, never a direct spawn. |

“Held” is not a separate status: a run held for capacity or cost stays
`materialized` with `hold_reason` and `held_since` persisted on the run ledger,
and promotion to `admitted` clears both. Run detail/history surfaces these
columns directly; the UI never has to infer a hold from the heartbeat.

Result artifacts come from existing records, not transcript archaeology:
`ticket_issue_map` (card mapping), `tasks` status, PR URL, reviewer/fixer
verdicts, and `task_context`. The web app receives links and a short failure
summary; it does not read transcripts. Notifications reuse the existing
pipeline notify/outbox → relay → dispatcher path (web + Telegram delivery leg).

### 6. Guard rails

All limits are enforced by the engine, stored in Postgres, and visible in the
run ledger/heartbeat.

1. **15-minute floor** per schedule (RT-01), validated against actual next-fire
   gaps, not just the cron string's field width.
2. **20 enabled schedules per owner** (RT-01), enforced on create/enable.
3. **Auto-off after 10 consecutive failed/parked runs** (RT-01): the 10th
   consecutive failed/parked run disables the schedule, stamps
   `auto_disabled_at`, records the run's `failed`/`parked` reason, and notifies
   the owner once; the 9th consecutive failure does not disable it. A manual
   re-enable resets the streak; a scheduled fire never silently resumes an
   auto-disabled routine.
4. **Concurrency:** `max_concurrent` per schedule (default 1) plus an owner-wide
   in-flight cap (`MAQUINISTA_SCHEDULED_MAX_INFLIGHT_PER_OWNER`, default 1 until
   F2 plan quotas). Capacity admission still applies globally through M0.
5. **Cost/compute cap:** per-run `max_run_minutes`; per-schedule daily caps
   from `budget.max_runs_per_day` / `budget.max_compute_minutes_per_day`; and
   per-owner daily ceilings from
   `MAQUINISTA_SCHEDULED_OWNER_MAX_RUNS_PER_DAY` (default `100`) and
   `MAQUINISTA_SCHEDULED_OWNER_MAX_COMPUTE_MINUTES_PER_DAY` (default `600`),
   replaced by F2 plan fields when they land — never derived from schedule
   budgets. Owner ceilings aggregate across all of an owner's schedules; a run
   must satisfy both schedule and owner caps, and platform ceilings clamp
   schedule values. A run over its wall-clock budget is stopped through the
   existing task freeze/park path (no transcript parsing) and recorded as
   `failed`/`budget_exceeded`. Admission holds (`materialized` with
   `hold_reason=cost_cap`), not failures, are used when the daily cap is
   reached.
6. **Missed-run policy** as §3: coalesce by default, skip optionally, never
   replay-all.
7. **No second writer:** guard-rail counters and run state never mutate board
   columns directly; only the M0 pass and the bridge sync own board writes.

### 7. Surfaces

- **Web app:** extend the existing jobs surface (gateway
  `dashboard_jobs.go` family) into a schedule list and a run-history detail
  view: status, schedule version, card/task/PR links, verdict, failure summary,
  next run, last run, auto-off reason, and per-run `hold_reason`/`held_since`.
  Minimal create/edit/enable/disable and run-now are in scope; cron-expression
  builder polish is not.
- **Telegram:** milestone and failure notifications only, through the existing
  outbox/relay/dispatcher path. No configuration or token handling.
- **CLI/operator paths:** the existing `maquinista job-schedule` family remains
  for operators/legacy direct jobs; product schedules are created through the
  gateway. Both read/write the same tables; neither gets a second executor.
- **Observability:** extend the bridge heartbeat with scheduled-run counters
  (`due`, `materialized`, `admitted`, `suppressed`, `hold_reason`,
  `last_fire_at`) so an empty/starved schedule is a fact, not an inference.

### 8. Restart, idempotency and tenancy

- **Restart-safe by construction:** all schedule and run state is in Postgres.
  A daemon restart re-reads due rows; in-flight runs remain ordinary tasks and
  are adopted by reconcile. The run unique key and card marker make
  materialization/claim idempotent across crashes and duplicate bridge ticks.
- **Single writer under replicas:** the admission pass takes a Postgres
  advisory lock; scheduler claims use `FOR UPDATE SKIP LOCKED`. No shared
  in-memory state between processes.
- **Ownership:** `owner_id` is the tenant boundary. Until F-5 lands, only the
  `deployment` owner is accepted; the API does not pretend multi-user isolation
  exists. Run queries are owner-scoped whenever an authenticated owner exists.
- **Repo/scope:** v1 runs use `scope='task'` and the ADR-0016 registry; a
  missing/unknown `repo_slug` is a validation error at create/enable and a
  parked/`failed` run at materialization, never a guessed path.

### 9. Rollout

- **M0 — spec + schema (this ADR):** ADR and implementation cards land. Flags
  default off. No behavior change; legacy `direct` jobs and backlog promotion
  are untouched.
- **M1 — shadow due detection:** ST scheduler writes the run ledger for
  `kind='task'` schedules behind `MAQUINISTA_SCHEDULED_TASKS=on` but does not
  materialize (dry-run logs). Proves cadence, coalescing and idempotency on an
  internal schedule.
- **M2 — dogfood:** enable materialization + M0 admission for the deployment
  owner and a small set of internal schedules. Verify capacity holds, run
  history and restart behavior against a real microVM fleet.
- **M3 — product surface:** enable web create/edit/history for F-5 owners after
  F1 ONB-02 is available; roll out under plan quotas (F2).
- **Rollback:** unset `MAQUINISTA_SCHEDULED_TASKS` → no new ST runs
  materialize; existing run cards/tasks continue through the normal pipeline.
  No external cron is needed to restore anything; a future re-enable resumes
  from persisted `next_run_at` with the missed-run policy.

## Consequences

**Positive:** ST gets the correctness property ADR-0023 established for backlog
promotion — the actor that knows capacity admits the work — without a second
spawner or board writer. Schedules inherit the entire review/merge state
machine, freeze/watchdog, worktree registry, and run artifacts. Cadence is
engine-owned and restart-safe, missed runs become observable, and the RT-01
guard rails are enforceable in one place. The web app gets durable run history
instead of transcript archaeology.

**Negative / risks:** ST now depends on the board as its admission ledger, so a
provider outage can delay materialization (runs wait, never direct-spawn). A
schedule can create one card per fire; per-schedule concurrency and catch-up
coalescing bound board growth, but the run-card family needs an explicit label
so humans/operators can filter it. Cost caps are wall-clock-based, not billing
(F2); budget enforcement must not be mistaken for metering. M0 is currently
unimplemented in this branch, so ST is blocked on ST-02 and must stay dark
until the admission primitive exists. A provider that cannot create issues
cannot run ST v1; that is a deliberate fail-closed behavior.

**Revisit triggers:** board run-card volume exceeds the per-owner schedule cap
in practice (reconsider one persistent card per schedule with run comments);
M0 admission metrics show ST starving backlog or vice versa (revisit candidate
ordering/burst split); provider create latency makes the 2–3 minute start
latency unacceptable (revisit materialize-before-claim ordering, not a second
admission path); F2 plan quotas land (replace the env owner cap with plan
fields); `repo_file`/`issue` spec sources are needed (add as new
`spec_source.kind` values, not as a parallel model).
