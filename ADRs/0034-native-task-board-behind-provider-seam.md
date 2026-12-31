# ADR-0034: Native task board behind the provider seam — Postgres projects/issues, Linear as an optional external provider

| | |
|--|--|
| **Status** | Proposed |
| **Date** | 2026-12-28 |
| **Deciders** | Otavio (repo owner) |
| **Scope** | In: the board-is-native decision, provider-seam analysis, canonical state vocabulary, machine-vs-human column ownership, `IssueRelations.BlockedBy` over native edges, config/env plan, one-shot Linear importer, zero-drift gate, switchover/rollback outline, and the TB-01..TB-10 implementation ledger in `.specs/features/native-task-board/tasks.md`. Out: all implementation code (TB-01..TB-10), Linear-account retirement (a future decision gated on a calm period), new task states, new automated merge authority, and a second task state machine. |
| **Depends on** | ADR-0005 (ticket-first pipeline obligations), ADR-0006 (`TicketProvider` seam + canonical `Column`), ADR-0017 (operator cards), ADR-0023 (engine-owned Backlog admission), ADR-0033 (native `blocked by` chain edges) |
| **Related** | ADR-0015 (external clients), ADR-0016 (repo-generic pipeline), ADR-0026 (scheduled tasks reuse admission/issue writing), ADR-0031 (objective gates / shadow-mode-first), ADR-0032 (transcript persistence), `arch/pipeline.md`, `arch/database.md`, `arch/dashboard.md` |

## Context

The pipeline has exactly one engine-owned truth and one external board view:

- `tasks.status` is the execution state machine. It is written by the
  scheduler, dispatch/review/fixer/merge loops and operator verbs, and it is
  the only thing the engine uses to decide what happens next.
- The human board is an external Linear workspace reached through the
  nullable `TicketProvider` seam (`internal/pipeline/provider.go:220-249`).
  `ticket_issue_map` is the single-owner claim between a card and a task
  (`internal/db/migrations/034_ticket_bridge.sql`).

That split is not merely a UI choice. The bridge currently maintains two
truths in agreement with several mechanisms:

- `RunBridge` claims Todo cards and `ReclaimStale` re-enters a card when its
  mapped task is no longer live (`internal/pipeline/bridge.go`).
- `RunSync` derives a canonical column from `tasks.status` and pushes it with
  retry/backoff (`internal/pipeline/sync.go:45-69`, `:146-315`).
- `RunBoardReconciler` repairs the two contradictions the mirror cannot
  repair alone — a ghost In Progress card with no task, and a merged task
  whose card is still open (`internal/pipeline/reconciler.go`).
- `promoteBacklog` reads native relations to decide when a Backlog successor
  may enter the intake lane (ADR-0033).

Because the board is outside Postgres, every one of those is a remote call
and a possible partial failure. The operational cost is visible in the
system's own history: key/quota fragility (`USAGE_LIMIT` episodes), relation
reads and page-size bugs that only existed because the board was a third
party, and repeated reconciliation machinery for card/engine drift. The
product also wants a first-class Tasks surface, but the only durable backing
for that surface is an external workspace the product does not own.

The seam itself is in good shape and should not be replaced:

- Core code speaks only `TicketProvider` + canonical `Column`. Linear
  specifics live in `internal/pipeline/linear.go` (ADR-0006).
- Optional capabilities are already separated from the base interface:
  `IssueArchivalProbe`, `IssuePrioritizer`, `BoardStateSource`,
  `OperatorQueueSource`, `IssueCommenter`, `CommentFetcher`, and
  `IssueRelations` (`internal/pipeline/provider.go:261-362`,
  `internal/pipeline/relations.go:29-37`).
- The provider factory is intentionally a small switch
  (`internal/pipeline/provider.go:364-375`), not a plugin registry.

The decision is therefore not "invent a task board service." It is "make
Postgres the board behind the same seam, and make Linear one provider that
can be imported from and, for a transition period, still selected."

## Options Considered

| Option | What | Effort | Verdict |
|--|--|--|--|
| A | Status quo — Linear remains the only board; keep both sync bridges and reconcile drift | 0 | rejected: the board stays an external dependency with key/quota fragility, no native Tasks backing, and two truths kept in agreement by remote retries |
| B | Build a new native board service/API beside the pipeline, with its own state machine | L | rejected: creates a second admission writer and a second card/task lifecycle. The repo law is state-machine first; a new board must be a projection, not a parallel engine |
| C | **Chosen:** native Postgres projects/issues behind the existing `TicketProvider` seam; Linear becomes an optional external provider with a one-shot importer, zero-drift gate and runbook | M/L | chosen: preserves the seam and all existing bridge behavior, removes the third-party dependency from the hot path, makes relations/queue order native, and gives the product a Tasks surface with no second state machine |
| D | Put the whole UI directly over `tasks`, with no issue/card layer | S | rejected: Backlog/Todo cards exist before a task does, relations can connect unclaimed cards, and `ticket_issue_map` already encodes "one card may own one task." Collapsing issues into tasks loses that model and re-creates board-only rows as fake tasks |
| E | Copy the board into a read replica and keep Linear as the writer | M | rejected: a read replica still needs the external writer and cannot become the source of truth; it adds deployment surface without removing quota/key coupling |
| F | Make `issues` the new authority and demote `tasks.status` to a projection | L | rejected: the engine's execution state — claims, review rounds, PR/outbox artifacts, park reasons, retries — is richer than a board column. Inverting the dependency would make every scheduler transition a board write and break the deterministic task state machine |

## Decision

### D1 — Postgres becomes the board; the provider seam remains the only integration boundary

The native board is a set of Postgres tables (projects, issues, relations,
comments, immutable issue events) exposed by a `nativeProvider` that
implements the same `TicketProvider` interface and the same optional
capabilities as the Linear provider. The bridge, sync loop, reconciler,
promotion pass, comment verbs, park fan-out and merge paths keep calling the
seam; they do not learn about native tables.

The model separates **cards** from **executions**:

- `issues` are cards. They can exist in Backlog/Todo before any task exists,
  and they can carry labels, priority, descriptions and relations while
  unclaimed.
- `tasks` remain executions. `tasks.status` stays the only execution state
  machine.
- `ticket_issue_map` remains the one-to-one claim between an issue and a
  task. Its INSERT is still the single-owner claim; `issue_id` stays the
  card's stable primary key.

Proposed shape (the migration card owns exact DDL, constraints and indexes):

```sql
projects(
  id text primary key,              -- opaque; import keeps the source team id
  key text not null unique,         -- human project prefix, e.g. "MAQ"
  name text not null,
  next_issue_number bigint not null default 1,
  created_at timestamptz not null default now(),
  archived_at timestamptz
)

issues(
  id text primary key,              -- provider-stable id; Linear UUID survives import
  project_id text not null references projects(id),
  key text not null,                -- immutable, e.g. "MAQ-504"
  title text not null,
  description text not null default '',
  state text not null,              -- canonical board vocabulary, see D2
  priority smallint not null default 0 check (priority between 0 and 4),
  labels text[] not null default '{}',
  url text,
  created_by text,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now(),
  archived_at timestamptz,
  unique (project_id, key)
)

issue_relations(
  blocker_id text not null references issues(id) on delete cascade,
  blocked_id text not null references issues(id) on delete cascade,
  relation text not null default 'blocks' check (relation = 'blocks'),
  created_by text,
  created_at timestamptz not null default now(),
  primary key (blocker_id, blocked_id),
  check (blocker_id <> blocked_id)
)

issue_comments(
  id text primary key,              -- imported Linear comment id where available
  issue_id text not null references issues(id) on delete cascade,
  author text not null,
  body text not null,
  created_at timestamptz not null default now()
)

issue_events(
  id bigserial primary key,
  issue_id text not null references issues(id) on delete cascade,
  actor text not null,              -- engine | operator | importer | system
  kind text not null,               -- created | state | priority | labels | edit | relation | comment
  before jsonb,
  after jsonb,
  created_at timestamptz not null default now()
)
```

The importer is allowed to reuse the source team and issue ids. That keeps
existing `ticket_issue_map` rows (`issue_id`, `team_id`, `task_id`) valid
without a mapping rewrite. New native projects/issues get generated ids and
keys from `projects.next_issue_number`.

The native provider is not a second scheduler. It is the board adapter:

| Seam method | Native implementation |
|--|--|
| `IntakeIssues` | issues in state `Todo`, carrying `pipeline` or `heal`, oldest first |
| `BacklogIssues` | issues in state `Backlog`, carrying `pipeline` |
| `PromoteIssue` | guarded `Backlog → Todo` state write, actor=`engine`, event row |
| `Columns` | canonical column → canonical state id (the states are the ids) |
| `SetIssueColumn` | guarded state projection write, actor=`engine` |
| `AddIssueLink` | append an engine-authored comment/event (caller owns dedupe) |
| `IssueRelations.BlockedBy` | `issue_relations` join, every requested id present; query error is an error, never "no blockers" |
| `BoardStateSource` / `OperatorQueueSource` | issue snapshots with canonical state, labels and timestamps |
| `IssueCommenter` / `CommentFetcher` | `issue_comments` insert/read |
| `IssuePrioritizer` / `IssueArchivalProbe` | priority read/write and archived/`ErrIssueGone` probes |

### D2 — Canonical state vocabulary: board states project task states; they do not replace them

`tasks.status` keeps its current meanings. The board has one derived lane per
execution state, plus the human admission lanes that already exist. The
special board-only names `Todo` and `Canceled` are board states, not new
`tasks.status` values.

| Board state | Kind | Projected from `tasks.status` / rule | Write owner |
|--|--|--|--|
| `Backlog` | admission lane | no task yet; also derived for `failed` with `stop_reason=infra` (MAQ-466) | human triage + engine infra requeue |
| `Todo` | intake lane | no task yet; engine `promoteBacklog` moves Backlog → Todo | human + engine promotion |
| `In Progress` | execution projection | `ready`, `claimed` | machine (sync); direct human write refused unless explicit override |
| `In Review` | execution projection | `review`; also `ready_to_merge` while `pr_url` is still NULL (MAQ-326) | machine |
| `Changes Requested` | execution projection | `changes_requested` | machine |
| `Ready to Merge` | execution projection | `ready_to_merge` with a recorded PR | machine |
| `Needs Human` | park projection | `pending_approval`; `failed` without `stop_reason=infra` | machine |
| `Done` | terminal projection | `done`; `rejected` is closed as Done with `outcome=rejected` in the issue event (the current mirror has no `rejected` mapping; TB-05 makes the terminal projection explicit) | machine |
| `Canceled` | board-only terminal | human/operator closes an unclaimed or abandoned card; never derived from a task status | human/operator |

`Issue` priorities are the same 1..4 / 0 vocabulary as Linear. `pipeline`,
`heal`, `operator` and `repo:<slug>` labels keep their existing meanings
(ADR-0016/ADR-0017). Board URLs are relative/native (`/board/<key>`) or
absent; they are never a reason to require Linear.

Anything not in the table above is not a board lane. A status that has no
projection (for example `pending`, `draft`, or a non-ticket task) simply does
not move a card; the engine keeps executing it.

### D3 — Machine-owned vs human-owned: the board is a projection, not a second writer

The ownership rule makes drift structurally impossible instead of repairing
it after the fact:

**Machine-owned (engine)**
- Projection lanes: `In Progress`, `In Review`, `Changes Requested`,
  `Ready to Merge`, `Needs Human`, `Done`.
- The claim link (`ticket_issue_map`), issue key, project id, task link,
  derived timestamps and engine-authored comments/events.
- `Backlog` only for the explicit terminal-infra requeue projection
  (MAQ-466/MAQ-489), always audited as actor=`engine`.
- Priority repair only where the existing sync already owns it (infra
  requeue with a pushed artifact floors p2; p0 is replaced by an admissible
  lane value), always audited.

**Human/operator-owned**
- Creating a card (Backlog or Todo), editing title/description, triage
  priority, labels, and `blocks` / `blocked by` relations.
- Moving a card between the admission lanes `Backlog` and `Todo`.
- Closing an unclaimed/abandoned card as `Canceled`.
- Deliberate overrides such as a forced move out of a machine lane, which
  must be an explicit operator verb with a required reason, never an implicit
  board edit.

The native write surface — not the provider interface — enforces this.
Internal sync writes carry actor=`engine`; the gateway/CLI board verbs carry
the authenticated operator. A human write to a machine-owned lane is
rejected with a typed conflict and the current engine state unless the
operator uses the override verb; every accepted write appends an
`issue_events` row. This is the native replacement for the reconciler's
"repair hand moves" job: the hand move cannot happen silently in the first
place. The existing G8 reconciler stays as a belt for imported/legacy rows,
not as the primary ownership mechanism.

The "mid-flight law" from the current board still applies: the engine never
rewrites a card body while work is in flight. Descriptions are human-owned;
engine observations belong in `task_context`, PRs and comments.

### D4 — `IssueRelations.BlockedBy` is a native table read with the same fail-closed contract

ADR-0033 made the native `blocked by` relation the only chain edge. The
native board implements that decision directly:

- Edge direction is `blocker_id blocks blocked_id`; `BlockedBy(ids)` returns
  the predecessor set for each requested `blocked_id`.
- Every requested id must be present in the returned map, even with an empty
  slice. A missing id is an unreadable graph and core holds the card.
- A read error is an error, never an empty graph. `ErrUnsupported` is not
  applicable once the native provider exists, but the core remains
  fail-closed for any provider without the capability.
- Blocker state is the canonical board state. `Done` satisfies; `Canceled`
  holds the successor with `blocker_canceled`; unknown/missing blockers hold
  with `blocked_unknown`; cycles are detected by core and held loudly.
- Local truth still wins when a mapped task is already `done` (ADR-0033
  D2.2), so the import does not make a finished predecessor block a
  successor merely because the card mirror lags.

Relations are human-authored; the engine only reads them during admission.
This also removes the last third-party API call from the chain-edge gate.

### D5 — Config and environment: native needs no third-party credential

`MAQUINISTA_TICKETS_PROVIDER` remains the switch. The provider name is
configuration data, not a code fork in the bridge.

| Variable | Native | Linear (external) | Notes |
|--|--|--|--|
| `MAQUINISTA_TICKETS_PROVIDER` | `native` | `linear` | default stays `linear` through TB-09; TB-10 decides and documents the post-soak default only after the soak evidence |
| `MAQUINISTA_TICKETS_TEAM_ID` | native project id | Linear team id | still the one required routing identity |
| `MAQUINISTA_TICKETS_API_KEY` | not required | required | native must not inherit or require a Linear key |
| `MAQUINISTA_TICKETS_PROJECT` | optional default project mapping for created tasks | existing task project fallback | unchanged where possible |
| `MAQUINISTA_TICKETS_POLL` | same intake cadence | same intake cadence | unchanged |
| `MAQUINISTA_TICKETS_APPROVERS` | native operator identities | Linear identities | comment-verb authorization stays provider-scoped |
| `MAQUINISTA_BOARD_IMPORT_*` | importer flags/env | source credential/env | one-shot command only; no daemon process reads it |

`TicketsConfig.Enabled()` becomes provider-aware instead of hard-requiring a
key: a provider declares whether it needs a credential, or the factory
returns that fact. Enabled is `team id present AND (native OR api key
present)`. A missing native project is a startup error with the project id
named, not a silent no-op. `NewProvider` needs the database handle for the
native case; TB-04 owns the compatible constructor change (the bridge and
all call sites move together; no second factory).

The importer and drift checker are **commands**, not daemons. They read the
external provider only during an explicitly invoked switchover operation and
exit; the normal daemon never depends on Linear once `provider=native` is
set.

### D6 — One-shot importer: preserve identity, provenance and relations

The importer is a one-way snapshot from a source provider into the native
tables. It is idempotent and safe to re-run until cutover.

Command shape (TB-07; exact flags may move, the contract does not):

```text
maquinista board import --from linear --team <team-id> --dry-run
maquinista board import --from linear --team <team-id> --apply
```

Import contract:

1. **Identity is preserved.** Native `issues.id` = source issue id and
   `projects.id` = source team id, so `ticket_issue_map.issue_id/team_id/
   task_id` rows remain valid with no rewrite. `issues.key` is the source
   human key and remains immutable. Import provenance is recorded in an
   import ledger/event, not in the key.
2. **All board lanes are imported, not just intake.** Backlog, Todo, active
   lanes, Needs Human, Done and Canceled are included. Linear-only states
   are mapped onto the D2 vocabulary, with unmapped states refused loudly
   rather than guessed. Archived/deleted issues produce an explicit report.
3. **Fields.** Title, description, priority, labels, created/updated
   timestamps, URL (as provenance), and archived status are imported.
   Comments preserve source comment ids, author strings and timestamps.
4. **Relations.** Both directions of `blocks` are normalized into one
   `issue_relations` row per edge. Cycles are imported faithfully and
   reported by the zero-drift gate/validator; they are not "fixed" by
   dropping edges.
5. **Idempotency.** Re-running the importer upserts by source identity and
   never creates a second issue/key/comment/edge. A dry run emits the exact
   create/update/skip/unmapped/cycle counts without writing.
6. **Task links are never invented.** The importer does not create a task
   for a card. It may verify existing `ticket_issue_map` rows; a missing map
   means the card is still unclaimed, not an import failure.
7. **Freeze window.** The runbook stops the bridge/daemon and any external
   Linear automation before the final `--apply`, then runs the zero-drift
   gate against the same snapshot. A re-run after drift is detected is
   allowed; a partially applied import is not declared cut over.

### D7 — Zero-drift gate: one objective comparison decides the switch

The cutover gate is a read-only comparator, not a new sync loop. It compares
source and native boards by stable identity and exits non-zero on any
difference:

- project/key/state/priority/labels, title/description hash, archived status;
- relation graph normalized to `(blocker_id, blocked_id)`;
- comment ids/counts and author/timestamp digest (body hash);
- existing `ticket_issue_map` rows: issue id/key/team/task id;
- native board vs the engine: for every mapped `issue_id`, canonical state
  equals `DerivedStateFor(tasks.status, has_pr, stop_reason)` (with the D2
  `rejected` terminal rule), and no mapped task is in a state that derives
  nothing while the issue sits in a machine lane.

The gate is deliberately narrow: it proves the copy before cutover. It does
not keep watching Linear forever. After cutover, the board-vs-DB invariant
is already owned by the existing sync/reconciler and by the native write
guards.

### D8 — Switchover and rollback are an ordered operator runbook

**Preconditions:** TB-01..TB-08 merged; a fresh Postgres backup; the
zero-drift gate green on a dry-run import; a rehearsal on a staging database;
Linear workspace frozen for the final snapshot (no human edits, no external
scripts, bridge polling paused or daemon stopped).

**Cutover outline**

1. Announce the freeze and stop the bridge/daemon so no task transition can
   move a card during the snapshot.
2. Run the importer `--dry-run`; require zero unmapped states, zero failed
   rows and an explicit cycle report. Resolve unmapped states in the source
   (or extend the mapping in a reviewed change) before continuing.
3. Apply the import to a fresh native schema/snapshot; run the importer
   again and require a no-op.
4. Run the zero-drift gate against source and native; require exit 0. Record
   the counts/hashes in the cutover log.
5. Set `MAQUINISTA_TICKETS_PROVIDER=native`, the native project in
   `MAQUINISTA_TICKETS_TEAM_ID`, and remove the Linear key from the active
   daemon environment. Restart the daemon.
6. Verify: bridge heartbeat reports native; intake claims a smoke Todo card;
   task transitions project to the matching native lane; a `blocks` edge
   holds its successor; comment approve/comment fan-out and the G8
   reconciler run; no board call leaves the box.
7. Keep Linear read-only for the agreed calm period. It remains an optional
   external provider selected explicitly with `provider=linear`; this ADR
   does not delete the workspace or its credentials.

**Rollback outline**

- **Before any native write (during import/verification):** drop the newly
  imported native rows or point at a pre-import database snapshot, restore
  the daemon to `provider=linear`, and discard the freeze. The source board
  was untouched; no replay is needed.
- **After cutover, before native-only cards are created:** stop the daemon,
  flip `provider=linear`, restart. `tasks.status` is unchanged, so the sync
  loop re-projects the current task state onto the still-frozen Linear
  board. Re-run the comparator in the reverse direction on any native
  priority/label/comment edits made after cutover and replay them through
  the importer/exporter utility before resuming Linear as canonical.
- **After native-only cards exist:** rollback is not an env flip alone. The
  runbook must first export native-only issues/edges/comments back to the
  source, prove the reverse comparison, then flip. If that exporter has not
  been rehearsed, rollback is bounded to the pre-cutover snapshot and the
  operator must treat native writes as forward-only. This is why the
  cutover runbook requires a quiet observation window before broad use.

The native database is now board-of-record data. Backups, restore tests and
the migration discipline in `arch/database.md` apply to it exactly as they
do to `tasks`.

## Consequences

**Positive:** one board authority in the same transactional store as the
engine; no third-party key/quota dependency on the hot path; native
relations and queue ordering; a real backing for the Tasks surface; fewer
remote retries and less drift-repair machinery; the provider seam is proven
by a second real provider and Linear remains usable as an external option.

**Negative / risks:** Postgres now owns product-facing board data, so backup
and restore failure is more visible; the importer is a one-shot identity
operation and deserves a rehearsal; native write authorization must be
correct because a bad board write is now an engine-adjacent write; a
post-cutover rollback that includes native-only cards needs an exporter
that this ADR only outline-scopes. Linear-specific capabilities (relations
UI, third-party integrations) stop being available unless the external
provider is selected.

**Neutral:** `tasks.status` does not change. `ticket_issue_map` does not
change shape. The bridge, sync loop, reconciler, promotion and merge paths
keep their seams and their guarded transitions. Linear is not retired by
this ADR.

## Revisit Triggers

- Imported data shows a state/priority/label/relation mismatch that cannot
  be represented in the D2 vocabulary → extend the vocabulary in a reviewed
  change before cutover; do not silently coerce.
- Operators need a board write that the ownership model forbids → add an
  audited operator verb; never relax the machine-lane guard for convenience.
- Native board volume or concurrent UI edits expose lock contention on the
  issue row → revisit the state-write guard (advisory lock / optimistic
  version) before adding a cache.
- The post-cutover stable period is calm enough to consider Linear-account
  retirement → that is a separate decision/ADR, not this one.
- A second external tracker onboards → the seam still wins; add one provider,
  not a board service.

## Derived Cards

The authoritative, self-contained implementation ledger is
`.specs/features/native-task-board/tasks.md` (TB-01..TB-10). It is mirrored
1:1 to sub-issues of MAQ-504, with the dependency graph encoded as `blocks`
relations. No code belongs to this ADR.

| Card | Title | Depends on |
|--|--|--|
| TB-01 | Native board schema, migration and invariants | spec accepted |
| TB-02 | Native `TicketProvider` core | TB-01 |
| TB-03 | Native optional capabilities: relations, comments, priority, board snapshots | TB-02 |
| TB-04 | Provider factory + config/wiring for `provider=native` | TB-02, TB-03 |
| TB-05 | Ownership guard, operator verbs and canonical projections | TB-01, TB-02 |
| TB-06 | Native board gateway API + Tasks surface | TB-03, TB-05 |
| TB-07 | One-shot Linear importer | TB-01, TB-03 |
| TB-08 | Zero-drift comparator + cutover gate | TB-04, TB-05, TB-07 |
| TB-09 | Switchover/rollback runbook, rehearsal and export utility | TB-06, TB-08 |
| TB-10 | Operations/soak: arch docs, alarms, Linear demotion and acceptance evidence | TB-04, TB-06, TB-09 |

## References

- ADR-0005 — Linear-first pipeline obligations (intake bound, claim, mirror)
- ADR-0006 — `TicketProvider` seam, canonical columns, neutral schema/env
- ADR-0016 — repo registry and `repo:<slug>` labels
- ADR-0017 — operator cards, labels and queue classes
- ADR-0023 — engine-owned Backlog admission and capacity
- ADR-0026 — scheduled tasks reuse admission and the issue writer
- ADR-0033 — native `blocked by` chain edges and fail-closed promotion
- `internal/pipeline/provider.go` — base seam + optional capabilities
- `internal/pipeline/relations.go` — `IssueRelations` / `IssueBlocker`
- `internal/pipeline/bridge.go` — claim, reclaim and intake
- `internal/pipeline/sync.go` — `DerivedStateFor` and the mirror
- `internal/pipeline/reconciler.go` — G8 board reconciler
- `internal/pipeline/promotion.go` — ADR-0023 promotion and native relations
- `internal/db/migrations/034_ticket_bridge.sql` — `ticket_issue_map`
- `internal/gateway/dashboard_tasks.go` — current Tasks read surface
- `arch/pipeline.md`, `arch/database.md`, `arch/dashboard.md`
- `.specs/features/native-task-board/tasks.md` — TB-01..TB-10 ledger
