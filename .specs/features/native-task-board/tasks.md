# Implementation tickets — Native task board (MAQ-504)

- **Parent ADR:** [`../../../ADRs/0034-native-task-board-behind-provider-seam.md`](../../../ADRs/0034-native-task-board-behind-provider-seam.md)
  (ADR-0034, Proposed)
- **Umbrella:** [MAQ-504](https://linear.app/brisaai/issue/MAQ-504/adr-0034-native-task-board-behind-the-provider-seam-spec-first-docs-only)
- **Filed:** 2026-12-28, as the authoritative implementation-card ledger for the
  spec-first card. Each card below is self-contained (scope, dependencies,
  acceptance, evidence) so it can be mirrored to Linear without re-deriving
  the design. The sandbox has no Linear credential; the spec PR review is the
  gate before the cards are worked.
- **Hard rule:** No card may introduce a second task state machine, a second
  board admission writer, or a second provider factory. `tasks.status` stays
  the execution truth; the native board is a projection behind the existing
  `TicketProvider` seam; `ticket_issue_map` stays the single-owner claim.

## Dependency graph

```
TB-01 (schema + invariants)
 ├── TB-02 (native provider core)
 │    ├── TB-03 (optional capabilities)
 │    │    ├── TB-04 (factory/config/wiring)   [also blocked by TB-02]
 │    │    └── TB-06 (gateway API + Tasks surface)
 │    └── TB-05 (ownership guard + operator verbs)
 │         └── TB-06 (write verbs)
 ├── TB-07 (one-shot Linear importer)
 └── (TB-03 also feeds TB-07)

TB-04 + TB-05 + TB-07 ──> TB-08 (zero-drift gate)
TB-06 + TB-08 ──────────> TB-09 (switchover/rollback + rehearsal)
TB-04 + TB-06 + TB-09 ──> TB-10 (soak, arch docs, Linear demotion)
```

`blocks` relations to encode when minting the sub-issues:

| Blocker | Blocked |
|--|--|
| TB-01 | TB-02 |
| TB-01 | TB-05 |
| TB-01 | TB-07 |
| TB-02 | TB-03 |
| TB-02 | TB-04 |
| TB-02 | TB-05 |
| TB-03 | TB-04 |
| TB-03 | TB-06 |
| TB-03 | TB-07 |
| TB-05 | TB-06 |
| TB-04 | TB-08 |
| TB-05 | TB-08 |
| TB-06 | TB-09 |
| TB-07 | TB-08 |
| TB-08 | TB-09 |
| TB-04 | TB-10 |
| TB-06 | TB-10 |
| TB-09 | TB-10 |

No card depends on Linear remaining available. TB-07/TB-08/TB-09 are the
only cards that may read the external source, and only when explicitly run.

## Linear mirror contract

Each TB card below is filed as a **sub-issue of MAQ-504** with the title
`[MAQ-504] TB-0N — <card title>` and the body prefixed with:

```markdown
Parent: MAQ-504 (ADR-0034)
Spec: .specs/features/native-task-board/tasks.md#tb-0n
Dependencies: <blocked-by keys; encoded as native `blocks` relations>
```

The `blocks` edges in the table above are the authoritative order. A card's
mirror body may expand its scope/acceptance from this file, but the TB
identifier, dependency set and acceptance floor must not change without
updating this ledger and its ADR.

### Minting manifest (apply after ADR approval)

The sandbox has no Linear credential, so this table is the exact mint source
for the ten sub-issues of MAQ-504. The title, blocked-by set and ledger
anchor are the immutable part; the body is the matching TB section below.

| TB | Sub-issue title | Blocked by |
|--|--|--|
| TB-01 | `[MAQ-504] TB-01 — Native board schema, migration and invariants` | — |
| TB-02 | `[MAQ-504] TB-02 — Native TicketProvider core` | TB-01 |
| TB-03 | `[MAQ-504] TB-03 — Native optional capabilities: relations, comments, priority, board snapshots` | TB-02 |
| TB-04 | `[MAQ-504] TB-04 — Provider factory, config and daemon wiring for provider=native` | TB-02, TB-03 |
| TB-05 | `[MAQ-504] TB-05 — Ownership guard, operator verbs and canonical projections` | TB-01, TB-02 |
| TB-06 | `[MAQ-504] TB-06 — Native board gateway API and Tasks surface` | TB-03, TB-05 |
| TB-07 | `[MAQ-504] TB-07 — One-shot Linear importer` | TB-01, TB-03 |
| TB-08 | `[MAQ-504] TB-08 — Zero-drift comparator and cutover gate` | TB-04, TB-05, TB-07 |
| TB-09 | `[MAQ-504] TB-09 — Switchover/rollback runbook, rehearsal and export utility` | TB-06, TB-08 |
| TB-10 | `[MAQ-504] TB-10 — Operations/soak, arch docs, Linear demotion and acceptance evidence` | TB-04, TB-06, TB-09 |

Mint order: TB-01 first, then the graph above; create each `blocks` edge
from the blocker row to the blocked row before starting the blocked card.

---

## TB-01 — Native board schema, migration and invariants

**Effort:** M (~1.5 d)
**Depends on:** spec accepted
**Files:** new `internal/db/migrations/NNN_native_board.sql` (next free
number), `internal/db/native_board*.go` + tests, `arch/database.md` only if
the migration is merged in this card.

**Scope**

- Add `projects`, `issues`, `issue_relations`, `issue_comments` and
  `issue_events` per ADR-0034 D1. Do not edit existing migrations.
- `issues.id` is TEXT to match `ticket_issue_map.issue_id`; `issues.key` is
  immutable and unique per project. Import identity rules (source issue/team
  ids preserved) are constraints on the importer, not on the schema.
- Add indexes needed by the seam reads: `(project_id, state, priority DESC,
  created_at ASC)`, labels GIN, relations reverse index
  `(blocked_id, blocker_id)`, comments `(issue_id, created_at)`, and
  `archived_at` partial indexes where useful.
- Add a per-project key allocator that is safe under concurrency (row lock
  on `projects` or a sequence-backed `next_issue_number` update), returning
  `KEY-N`. It must never reuse a number after a failed insert.
- Add a state CHECK that includes every canonical board state from ADR-0034
  D2, including board-only `Todo` and `Canceled`. Priority CHECK 0..4.
  Self-relations are refused; duplicate `blocks` edges collapse.
- Add an `updated_at` trigger that only bumps on a real field/state change
  (no-op writes do not raise updated_at), matching the task bridge's
  timestamp semantics.
- Add an append-only `issue_events` invariant: state/priority/label/relation
  changes through native write helpers write an event in the same
  transaction. Direct SQL is not the supported path, but the DB must keep
  events durable if a caller forgets the helper (trigger or helper-enforced;
  choose one and test it).
- No changes to `tasks`, `ticket_issue_map` or `task_deps`.

**Acceptance**

- Migration applies on a clean DB and on a DB already containing
  `tasks`/`ticket_issue_map` rows; rollback/reapply is safe in the test
  harness.
- Concurrent key allocation produces distinct sequential keys; a failed
  insert does not burn or reuse a key unexpectedly.
- Duplicate relation insert is idempotent; self-edge is refused; deleting an
  issue cascades its comments/relations/events but not unrelated issues.
- A no-op issue update does not bump `updated_at`; a real state/priority/
  label change does and records exactly one event.
- A state outside ADR-0034 D2, priority outside 0..4, or a malformed key is
  refused by the DB.

**Proof:** `go test ./internal/db/ -run 'TestNativeBoard|TestMigration<NNN>'`
(migration + constraint matrix + concurrent key allocation + event
invariant). Full `go build ./...` / `go vet ./...` at HEAD.

---

## TB-02 — Native `TicketProvider` core

**Effort:** M (~2 d)
**Depends on:** TB-01
**Files:** new `internal/pipeline/native.go` (or
`internal/pipeline/native_provider.go`) + tests; `internal/pipeline/provider.go`
only if a shared type needs a comment, never a vendor leak.

**Scope**

- Implement the base `TicketProvider` methods over the TB-01 tables:
  - `IntakeIssues`: state `Todo` with label `pipeline` or `heal`; provider
    returns `Issue` with ID, key, title, description, URL, priority,
    timestamps and labels. Ordering matches the current intake assumptions
    (oldest/priority as the board lane defines; do not invent a second queue
    policy).
  - `BacklogIssues`: state `Backlog` with label `pipeline`.
  - `PromoteIssue`: guarded `Backlog → Todo` only; actor=`engine` event;
    repeat/idempotency semantics owned by `promoteBacklog`, not duplicated
    here. A wrong source state is a typed no-op or conflict matching the
    current provider behavior.
  - `Columns`: return canonical `Column` names as native state ids for every
    lane the board exposes. Missing lanes are absent from the map, preserving
    the sync loop's backoff semantics.
  - `SetIssueColumn`: guarded projection write used by sync. It must accept
    the canonical `Column` lanes the sync owns — including `Backlog` for the
    terminal-infra requeue projection — and record actor=`engine`. It must
    not write the board-only `Todo`/`Canceled` states.
  - `AddIssueLink`: append the PR/link as an engine comment; safe to call
    again after failure (caller dedupes).
- Map DB errors to the seam's vocabulary: `ErrIssueGone` for a deleted
  issue; a normal error for transport/SQL failure; no empty success.
- Keep all vendor symbols out; this file is not allowed to import Linear or
  read Linear env.
- Preserve exact `Issue` shape semantics: nil labels for label-free cards;
  zero timestamps where the board has none; priority 0 = no priority.

**Acceptance**

- A test table seeds one card in each lane and asserts every base method's
  result, including label filtering (`pipeline`, `heal`, none), priority,
  timestamps and nil-vs-empty labels.
- `PromoteIssue` moves only Backlog→Todo; an already-Todo or wrong-state call
  is idempotent/no-op and does not write a second event.
- `SetIssueColumn` writes state + event; an unknown column id is an error,
  never a guessed state.
- `AddIssueLink` is idempotent at the caller boundary and creates no duplicate
  comment on a retried call when the caller passes the same dedupe key
  (if the seam has no key, document that the current caller's marker owns
  dedupe and test the raw append).
- `IntakeIssues` sees a newly created Todo card within the same transaction
  boundary the bridge expects; no task rows are created by the provider.
- Negative symbol test: no `linear`, `LinearClient`, GraphQL or external API
  host in the native provider file.

**Proof:** `go test ./internal/pipeline/ -run 'TestNative'` against the
`dbtest.PgContainer` harness, plus the negative-symbol grep and full
build/vet.

---

## TB-03 — Native optional capabilities: relations, comments, priority, board snapshots

**Effort:** M (~2 d)
**Depends on:** TB-02
**Files:** `internal/pipeline/native.go`, `internal/pipeline/relations.go`
only if the shared interface needs a comment, tests.

**Scope**

- Implement `IssueRelations.BlockedBy` over `issue_relations`:
  - every requested id appears in the returned map (empty slice when no
    predecessors);
  - predecessor `IssueBlocker` carries ID, key, canonical state, `Done`;
  - `Canceled` is returned as a state and is not treated as Done;
  - a missing referenced issue is an error (or an `unknown` blocker matching
    the core's fail-closed contract), never silently dropped;
  - cycles are returned faithfully; core detects them (do not pre-fix).
- Implement `IssueCommenter` and `CommentFetcher` over `issue_comments`,
  including `RecentComments(since)` and author/timestamp projection.
- Implement `IssuePrioritizer` (`IssuePriority`/`SetIssuePriority`) with an
  event row. Preserve the "read before repair" behavior the sync loop uses.
- Implement `BoardStateSource` and `OperatorQueueSource` with the same
  snapshots as the current Linear provider: open machine cards, all Todo
  cards (including untyped), and all `operator` cards in any state.
- Implement `IssueArchivalProbe` (`IssueArchived`, `ErrIssueGone`) over
  `issues.archived_at`.
- Only implement methods the seam actually probes. Do not add a new public
  capability to the base interface.
- Optional but in scope if the importer needs it: a read-only `IssueExport`
  capability used by TB-07/TB-08, defined as an internal/pipeline extension
  so the base seam stays small.

**Acceptance**

- Relation tests: empty set, one/many blockers, missing issue (fail-closed),
  Canceled blocker (not Done), cycle graph (returned, not hidden), and a
  mapped blocker whose task is `done` (local truth still wins in core).
- Comment tests: insert/read after `since`, id collision is an upsert or
  conflict with provenance preserved, fetch for multiple issues.
- Priority tests: read current value, set value 0..4, invalid value refused,
  event written; sync's existing infra-requeue repair test passes with the
  native provider.
- Board/operator snapshot tests include Todo cards without machine labels
  (anomaly guard) and operator cards in closed lanes (ledger).
- Archive/gone tests distinguish archived from deleted.

**Proof:** `go test ./internal/pipeline/ -run
'TestNativeRelations|TestNativeComments|TestNativePriority|TestNativeBoard'`.
Full build/vet.

---

## TB-04 — Provider factory, config and daemon wiring for `provider=native`

**Effort:** S/M (~1 d)
**Depends on:** TB-02, TB-03
**Files:** `internal/pipeline/provider.go`, `internal/pipeline/bridge.go`
(config only), `internal/config/config.go` if a provider-aware enabled check
belongs there, `cmd/maquinista/cmd_start.go`, tests.

**Scope**

- Extend the factory so the native provider receives the DB pool and the
  external Linear provider keeps its API key path. Preserve the single
  factory/registry decision from ADR-0006; do not add a second switch.
- Make the tickets-enabled contract provider-aware:
  - native: project/team id required, API key irrelevant;
  - linear: key + team required as today;
  - unknown provider: startup error naming the supported providers.
- Keep default `linear` through TB-09. `provider=native` is selectable and
  documented; TB-10 decides and documents the post-soak default only after
  the soak evidence.
- Wire the native provider into the existing `RunBridge`, `RunSync`,
  board reconciler, decision/comment loops, park fan-out and merge drain.
  No new goroutine family, no second bridge.
- Ensure the temporary provider used for Telegram approve verbs also gets
  the native instance; a nil provider must still degrade only board surfaces,
  never the pipeline.
- Add a startup log line naming provider + project/team and explicitly
  saying whether an external credential is in use. Never log the key.
- Update config comments/env documentation for the D5 contract.

**Acceptance**

- `provider=native` with a project id starts the bridge and reaches a green
  heartbeat without any Linear env set.
- Missing native project is a startup error, not a silent disabled bridge.
- `provider=linear` behavior and tests are unchanged.
- Unknown provider is refused with an actionable message.
- The daemon starts exactly one bridge/sync/reconciler/decision set; no
  duplicate native process. A smoke test transitions a task and observes the
  native issue lane change.
- The Telegram approve path has the same provider instance as the daemon
  (no nil-provider regression).

**Proof:** `go test ./internal/pipeline ./cmd/maquinista -run
'TestNativeProviderConfig|TestBridgeConfig|TestStart'` plus a DB-backed
native start smoke (or the closest existing cmd test). Full build/vet.

---

## TB-05 — Ownership guard, operator verbs and canonical projections

**Effort:** M (~2 d)
**Depends on:** TB-01, TB-02
**Files:** `internal/pipeline/native.go`,
`internal/pipeline/sync.go` (terminal mapping), new board write/verb helpers,
gateway/CLI layers only as needed, tests; `arch/pipeline.md` update if
behavior lands here.

**Scope**

- Enforce ADR-0034 D3 ownership at the native write surface:
  - engine writes are actor=`engine`;
  - human/API writes are actor=`operator` (or authenticated identity);
  - human writes to `In Progress` / `In Review` / `Changes Requested` /
    `Ready to Merge` / `Needs Human` / `Done` are refused with a typed
    conflict and current state, unless an explicit override verb is used;
  - `Backlog`/`Todo` admission moves remain allowed for operators;
  - `Canceled` is an explicit operator close for unclaimed/abandoned cards,
    not a task-status derivation.
- Make the canonical projection complete:
  - `DerivedStateFor` remains the shared mapping, with the D2 terminal rule
    for `rejected` (closed as Done with `outcome=rejected`). Decide whether
    this mapping is shared with external providers or native-only; if
    shared, update Linear tests and note the behavior change explicitly.
  - `ready_to_merge` without a PR still derives In Review (MAQ-326).
  - infra-failed cards still derive Backlog with priority repair (MAQ-466/
    MAQ-489), and the repair is an audited engine event.
- Add operator verbs/CLI/gateway paths for: create issue, edit title/body,
  set priority, set labels, move admission lane, add/remove `blocks` edge,
  close as Canceled, and explicit override. Reuse existing auth/audit
  conventions; do not invent a second permission system.
- Keep the G8 reconciler as a legacy/import belt; do not remove it in this
  card.
- No board body rewrite while a task is live.

**Acceptance**

- A table-driven ownership matrix proves every state × actor combination:
  engine projection allowed; operator admission move allowed; operator
  machine-lane write refused; override succeeds with reason + event.
- Every accepted write appends exactly one `issue_events` row with
  before/after; refused writes append no mutation and return a typed
  conflict.
- `rejected` reaches the declared terminal projection; a task with no mapped
  issue creates no board row.
- The existing sync/reconciler/promotion tests pass; no board write is
  duplicated by both sync and a human helper in the same transition.
- The mid-flight body invariant has a test: a live task's issue description
  is not changed by sync.

**Proof:** `go test ./internal/pipeline ./internal/gateway -run
'TestNativeOwnership|TestDerivedState|TestNativeVerbs'` plus the existing
sync/reconciler suites. Full build/vet.

---

## TB-06 — Native board gateway API and Tasks surface

**Effort:** M (~2 d)
**Depends on:** TB-03, TB-05 (write verbs)
**Files:** `internal/gateway/dashboard_tasks.go` (or new
`dashboard_board.go`), `internal/gateway/server.go` route registration,
`maquinista-ui/src/app/(dash)/tasks/*`, `maquinista-ui/src/lib/types.ts`,
`maquinista-ui/src/app/api/[...path]` needs no change unless routing, tests.

**Scope**

- Add read endpoints for the native board: projects, issue list/filter by
  lane/label/priority, issue detail with description, labels, relations,
  comments, mapped task id/status/PR, and issue events.
- Add write endpoints for the TB-05 operator verbs only; enforce the
  ownership guard and auth scopes at the gateway (thin handler, decisions in
  pipeline/native helpers). No direct SQL board writes from the UI.
- Build the Tasks surface: a board/list view with lane grouping and the
  existing task-detail link, plus a card detail view showing relations,
  comments and provenance. Keep the existing task detail page working. Add a
  Tasks tab to `maquinista-ui/src/components/dash/bottom-nav.tsx` (the nav
  currently has five targets — Channels, Agents, Inbox, Jobs, Operator — so
  this becomes six) and to the desktop nav; keep the ≥44 px touch target and
  ≤12-char label budget.
- The UI remains stateless: all reads/writes go through the router/gateway;
  no DB credential in `maquinista-ui`.
- Match existing dashboard patterns for auth, caching (`no-store` where
  mutable), errors, empty states and test IDs. Add Vitest/Playwright coverage
  only in proportion to existing surfaces.
- Do not surface Linear transport details; source provenance is a label/URL,
  not a dependency.

**Acceptance**

- Gateway tests: list board lanes, filter, issue detail with relations and
  comments, mapped task projection, operator write accepted/refused by
  ownership, unauthorized write refused.
- UI tests render lane columns/cards and the detail panel; a card with a
  blocked relationship shows the hold; an empty board renders an empty state.
- Existing task detail and operator pages still pass their tests.
- A read endpoint never calls an external provider when `provider=native`.
- A write endpoint audit row/event is visible through the issue detail.

**Proof:** `go test ./internal/gateway -run 'TestDashBoard|TestDashTask'`;
`make dashboard-web-test` (Vitest); optionally the existing Playwright board
smoke. Full build/vet.

---

## TB-07 — One-shot Linear importer

**Effort:** M (~2.5 d)
**Depends on:** TB-01, TB-03
**Files:** new `cmd/maquinista/cmd_board_import.go` (or equivalent),
`internal/pipeline/import*.go` + tests, an import ledger migration in TB-01
or this card, docs in the switchover runbook stub.

**Scope**

- Add an explicitly invoked, non-daemon command:
  `maquinista board import --from linear --team <team-id> [--dry-run|--apply]`.
  Credential comes from the existing Linear provider env/fallback; never
  logged.
- Read the full source board, not only Todo/Backlog: all workflow states,
  issues, labels, priorities, descriptions, comments, relations, archived/
  deleted markers. Page to exhaustion; a partial page/cursor failure aborts
  the run (never a "best effort" import).
- Map source states to the ADR-0034 D2 vocabulary. Refuse unknown states in
  `--apply` with an enumerated report; `--dry-run` reports them without
  writing. Canceled is preserved as `Canceled`; Done as `Done`.
- Preserve identity/provenance per D6: source issue/team ids become native
  ids; keys immutable; comment ids preserved; relation edges normalized;
  every write records actor=`importer` and an import-run id.
- Idempotent upserts by identity. Re-running `--apply` on an unchanged
  source is a no-op; re-running after a changed source updates only the
  changed rows and reports counts.
- Never create tasks or modify `ticket_issue_map.task_id`. Verify existing
  map rows and report mismatches.
- Add an import ledger (run id, source, team, started/finished, counts,
  digest/hash, error) for the zero-drift gate and rollback evidence.
- A `--dry-run` must be exactly read-only against native and produce the same
  counts a subsequent apply would.

**Acceptance**

- Fixture source (fake provider) with Backlog/Todo/all lanes, labels,
  priorities, relations (including cycle), comments, archived and a mapped
  task; dry-run counts match apply; second apply creates zero rows.
- Unknown source state: dry-run reports it and exits non-zero under a strict
  flag; apply refuses before partial writes (transaction or preflight).
- Identity preservation: imported issue ids/keys/team ids keep existing
  `ticket_issue_map` rows valid; task ids are unchanged.
- Relation cycle is imported and reported, not dropped; duplicate edges
  collapse.
- A paging error aborts without claiming success.
- Import ledger row records counts/digest; no secret appears in logs.

**Proof:** `go test ./internal/pipeline ./cmd/maquinista -run
'TestBoardImport'` against fixtures and a DB harness. Full build/vet.

---

## TB-08 — Zero-drift comparator and cutover gate

**Effort:** M (~1.5 d)
**Depends on:** TB-04, TB-05, TB-07
**Files:** new `cmd/maquinista/cmd_board_drift.go` (or equivalent),
`internal/pipeline/drift*.go` + tests.

**Scope**

- Add a read-only command:
  `maquinista board drift --from linear --to native --team <team-id>` with a
  human report and a machine-readable summary.
- Compare by stable identity: presence, key, project, canonical state,
  priority, labels, title/body hash, archived, relation edge set, comment
  id/author/body-hash set, and `ticket_issue_map` (issue/key/team/task).
- Compare native board vs engine for mapped issues: canonical state equals
  `DerivedStateFor(tasks.status, has_pr, stop_reason)` with the D2 terminal
  rule; report any mapped task with no derivable lane and any issue in a
  machine lane whose task disagrees.
- Exit non-zero on any difference; no writes, no repair. A repair mode is
  explicitly out of scope (re-run the importer or fix the source).
- Provide a `--json` (or equivalent) report suitable for the runbook log and
  the cutover gate.
- Tolerate no partial truth: a source/native read failure is a gate failure,
  never "no drift."
- Document the exact command, exit codes and evidence to preserve in the
  switchover runbook (TB-09).

**Acceptance**

- Tests cover equal boards (exit 0), one difference for each field class
  (exit non-zero), relation direction mismatch, missing/extra comment,
  task-map mismatch, derived-state mismatch, and an unreadable/erroring
  source (gate failure).
- Running the command twice produces identical output on an unchanged pair;
  no native/source rows are mutated.
- The report names the issue key and the exact differing field/values.
- The command does not appear in the daemon, cron or native job registry.

**Proof:** `go test ./internal/pipeline ./cmd/maquinista -run
'TestBoardDrift'` plus full build/vet.

---

## TB-09 — Switchover/rollback runbook, rehearsal and export utility

**Effort:** M (~2 d)
**Depends on:** TB-06, TB-08
**Files:** `docs/operator-cards.md` or a new focused runbook under `docs/`
(link from ADR-0034 and `arch/database.md`), `cmd/maquinista` export verb if
needed, rehearsal evidence in `.specs/features/native-task-board/` or
`STATE.md`.

**Scope**

- Turn ADR-0034 D8 into an executable runbook with literal commands,
  owners, preconditions, freeze announcement, backups, import dry-run, apply,
  no-op re-run, drift gate, env flip, restart, smoke checks, observation
  window and rollback decision points.
- Include a rehearsal on a disposable/staging Postgres using a source
  snapshot: measure import duration, row counts, drift exit, daemon start,
  smoke intake/promotion/relations/comment/merge surfaces.
- Provide the post-cutover reverse export/replay utility needed to roll back
  native-only priority/label/state/comments/edges when they occurred before
  the first native-only card. If the utility cannot be made safe for
  native-only cards, the runbook must explicitly bound rollback to the
  pre-cutover snapshot and require an operator decision for forward-only.
- Preserve the imported Linear snapshot/read-only period; do not delete
  Linear data or credentials. This card does not retire Linear.
- Record rehearsal evidence: counts, timings, drift output, smoke transcript,
  and any known gaps.

**Acceptance**

- A fresh operator can follow the runbook without reading implementation
  code; every command has expected output/exit code and a failure branch.
- Rehearsal: import dry-run/apply/no-op all pass; drift exit 0; native
  daemon starts with no Linear key; smoke Todo→task→lane transition and a
  blocked successor hold both observed.
- Rollback rehearsal before cutover returns to Linear with zero data loss.
- The runbook states clearly when rollback stops being an env flip and what
  evidence is required to proceed.
- No Linear credential/key is printed or committed.

**Proof:** docs-check `links,file-exists:<runbook>` plus the recorded
rehearsal evidence (commands + exit codes). No code-only proof substitutes
for the rehearsal transcript.

---

## TB-10 — Operations/soak, arch docs, Linear demotion and acceptance evidence

**Effort:** M (~1.5 d)
**Depends on:** TB-04, TB-06, TB-09
**Files:** `arch/pipeline.md`, `arch/database.md`, `arch/dashboard.md` (board
surface), `arch/README.md` if a new concern file is warranted, ADR-0034 status
update, `STATE.md` evidence.

**Scope**

- Update `arch/` to describe the implemented native board: tables, provider
  seam, state vocabulary, machine/human ownership, relation guard, importer/
  drift commands, cutover state and monitoring. Keep Linear described as the
  optional external provider.
- Update `arch/database.md` for the new tables/events/import ledger and any
  NOTIFY channels (only if implemented; do not invent one).
- Add operator-visible liveness to the existing heartbeat/dashboard surfaces:
  provider name, native board health, last import/drift evidence (if the
  command is run), and any relation/unmapped-state alarms. Reuse existing
  heartbeat structures rather than a new monitoring daemon.
- Run the agreed soak window after cutover: bridge heartbeat, intake,
  promotion, relation holds, comment verbs and reconciler all green; no
  Linear calls from the daemon; no board/DB divergence.
- Decide and document the provider default: keep `linear` or flip the
  documented default to `native` only after the soak evidence. The ADR is
  updated to Accepted only when the gate evidence is attached.
- Explicitly leave Linear-account retirement out: record it as a future
  decision gated on a calm period, not part of TB-10.

**Acceptance**

- `arch/` files link to each other and to the ADR; no stale statement says
  the board is only Linear.
- The daemon with `provider=native` has zero outbound Linear calls over the
  soak (audit/egress/log evidence), and the heartbeat shows native health.
- Acceptance evidence includes: zero-drift gate output, import counts,
  smoke transitions, relation hold, rollback rehearsal, soak window and any
  residual risks.
- The ADR status and Linear demotion statement match the evidence; no Linear
  account is deleted or retired.
- If any acceptance item is unmet, the card stays open and the ADR remains
  Proposed/Implementing rather than claiming completion.

**Proof:** docs-check (`links`, `file-exists:<arch files>`, `diff-scope`) plus
the soak/acceptance transcript. If this card changes any code path, add the
named Go proof for the touched packages.

---

## Test Coverage Matrix

| Requirement | Primary card(s) | Proof |
|--|--|--|
| Native board tables/constraints/events | TB-01 | `TestNativeBoard*`, migration test |
| Seam methods over native tables | TB-02 | `TestNative*` provider suite |
| Blocked-by relation fail-closed | TB-03 | relation matrix + existing ADR-0033 suite |
| Native daemon wiring/no key | TB-04 | config/start tests + smoke |
| Machine/human ownership | TB-05 | ownership matrix + event assertions |
| Tasks/board API and UI | TB-06 | gateway + Vitest tests |
| One-shot importer identity/idempotency | TB-07 | dry-run/apply/no-op fixtures |
| Zero-drift gate | TB-08 | drift matrix + exit codes |
| Cutover/rollback runbook | TB-09 | rehearsal transcript |
| Arch/docs/soak/demotion | TB-10 | docs-check + soak evidence |

## Out of Scope (all cards)

- Deleting or retiring the Linear workspace/account.
- A second task state machine, scheduler, admission writer or provider
  factory.
- Replacing `task_deps` with board relations (the internal task DAG remains
  for tasks that already exist).
- A general external-tracker framework beyond the existing seam.
- Automated merge authority changes.
