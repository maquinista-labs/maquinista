# ADR-0034: Native task board — Postgres-backed projects behind the TicketProvider seam, the Tasks panel, and Linear demoted to optional external provider

- **Status:** Proposed (2026-12-28) — **spec-first**. This ADR fixes the product
  contract, data model, provider mapping and switchover plan; implementation is
  deferred to the derived cards in
  [`../.specs/features/native-task-board/tasks.md`](../.specs/features/native-task-board/tasks.md)
  (TB-01 … TB-10). No implementation code is attached to this ADR.
- **Date:** 2026-12-28
- **Deciders:** repo owner
- **Scope:** the human-facing task board as a first-class maquinista product:
  the `internal/board` domain package, Postgres schema for
  accounts/projects/issues/comments/events/dependencies, a native
  `TicketProvider` implementation, gateway REST routes, CLI verbs, the
  `maquinista-ui` Tasks panel (board + issue detail), and the one-shot Linear
  importer + provider switchover.
- **Out of scope:** billing/metering, an auth overhaul for external tenants
  (the brisar lane, ADR-0014, keeps its own seam), realtime collaboration
  (presence/cursors), changing the machine task state machine (`tasks.status`
  stays, ADR-0026's single-admission-writer law holds), deleting the Linear
  provider in phase 1, and Linear integrations beyond the importer (webhooks,
  GraphQL writes after switchover).
- **Depends on:** ADR-0005 (Linear-PR pipeline), ADR-0006
  (`TicketProvider` seam — this ADR is the seam's intended payoff), ADR-0016
  (repo registry, `repo:*` labels), ADR-0017 (operator cards / approvals),
  ADR-0023 + ADR-0033 (backlog promotion + chain edges via `IssueRelations`),
  ADR-0019/0020 (monorepo slices, edge delivery), ADR-0028 (PWA/mobile shell
  patterns). Executes, for the human-board lane, the escape hatch ADR-0006 was
  written for.

## Context

The human board is Linear (SaaS, `brisaai` workspace, team Maquinista). The
engine side already lives in Postgres: task rows with the machine state machine
(`internal/db/migrations/001_initial.sql:2-26`), the DAG (`task_deps`), the
bridge claim (`ticket_issue_map`,
`034_ticket_bridge.sql:11-24`), operator cards and approvals. ADR-0006 made the
core provider-neutral (`internal/pipeline/provider.go:220-249`): intake claim,
sync writeback, promotion (ADR-0023, `internal/pipeline/promotion.go`) and
chain edges (ADR-0033, `internal/pipeline/relations.go:29-36`) all speak the
seam, and provider selection is already an env knob
(`MAQUINISTA_TICKETS_PROVIDER`, default `linear`,
`internal/pipeline/bridge.go:74-100`).

What Linear still owns is the *human* surface: creating and editing cards,
priorities, labels, comments, the Backlog/Todo pre-claim lanes, and the
key identity (`MAQ-n`). The costs of keeping it there:

1. **External dependency and tax.** Board availability, rate limits and
   per-seat billing for a single-operator system whose data is already ours.
2. **Split brain.** Two UIs (Linear app + dashboard), two vocabularies for the
   same lifecycle, and board facts Linear holds that guests can never see
   (MAQ-493: sessions rediscover that `git.relay` is the only outbound host —
   the board itself is invisible to them).
3. **Operation friction.** Every Telegram card links out to Linear; the
   operator leaves the dashboard to move a card or answer a comment. The
   28/12 UI pass (task-card action hierarchy, unified button formats) exists
   precisely because our surfaces must stop depending on a foreign one.
4. **The seam was built for this.** ADR-0006 explicitly priced in "adding a
   new tracker means one implementation of this interface plus one
   NewProvider case" (`provider.go:365`). The native board is that case, not a
   rewrite.

## Options Considered

| Option | What it is | Effort | Verdict |
|--------|-----------|--------|---------|
| A. Native board as a new `TicketProvider` | Board tables in Postgres + `internal/board` + native provider + UI/API/CLI + importer; Linear stays available behind the seam | ~10 dev-days | **Chosen** |
| B. Keep Linear, embed deeper | Webhook ingest + Linear embeds/iframes in the dashboard | ~4 dev-days | Keeps every cost of the SaaS (1–3); no editing exit; rejected |
| C. Replace Linear with another SaaS | GitHub Projects / Plane / Focalboard | ~6 dev-days | Same external dependency, new identity, weakest gate vocabulary (no Needs Human lane, no per-queue labels); rejected |
| D. Linear stays system of record, dashboard read-only mirror | Sync-only: dashboard renders Linear | ~3 dev-days | Two writers is exactly the drift law MAQ-320 exists for; no create/edit exit; rejected |

## Decision

**Adopt the native task board.** Postgres becomes the system of record for the
human board; Linear is demoted to an *optional external provider* behind the
existing seam (kept for history reads during the transition, never deleted —
the never-delete law applies to providers too).

1. **One board domain package.** New `internal/board` owns the board schema
   access, the state vocabulary and transition validation. The gateway, the
   CLI, the native provider and any future writer all go through it. There is
   **no second state machine**: the machine lifecycle stays `tasks.status`;
   board states are the provider layer's column vocabulary, validated in this
   one package, exactly as `Column.String()` names are stored today
   (`provider.go:34-67`).

2. **Data model** (next free migration number; the directory has duplicate
   numbers already — follow repo convention at execution):

   - `accounts` — `id` (slug PK), `name`, `created_at`. Minimal ownership
     grouping; the house account seeds first. External tenants bind later via
     the brisar lane (ADR-0014); no auth change in this ADR.
   - `projects` — `id` (slug PK, e.g. `maq`), `account_id` FK, `name`,
     `key_prefix` (unique, e.g. `MAQ`), `next_seq`, `description`,
     `created_at`. Keys mint as `{KEY_PREFIX}-{next_seq}` (`MAQ-501` style),
     one counter per project.
   - `board_issues` — `id` (UUID PK), `project_id` FK, `seq`, `key` (unique),
     `title`, `body_md`, `priority int`, `labels text[]`, `state text`,
     `assignee`, `created_by`, `created_at`, `updated_at`. This is the native
     provider's issue store — pre-claim cards (Backlog/Todo) live here, as
     they live in Linear today; a claimed card keeps its row here *and* its
     `tasks` row.
   - `board_issue_deps` — `(issue_id, depends_on)` pairs (blocks /
     blocked-by), the native substrate for `IssueRelations.BlockedBy`
     (ADR-0033 parity with `linear.go:256`).
   - `board_comments` — `id`, `issue_id`, `author`, `author_kind`
     (`human|agent|system`), `body_md`, `created_at`.
   - `board_events` — `id`, `issue_id`, `kind` (`state|priority|label|assignee|comment|link`),
     `detail jsonb` (from/to etc.), `actor`, `created_at`. This is the
     activity feed the UI renders and the audit trail promotion/approval
     already wants.

   `state` values (CHECK-constrained, one set owned by `internal/board`):
   `Backlog, Todo, In Progress, In Review, Changes Requested, Needs Human,
   Ready to Merge, Done, Canceled`. `Backlog` is already a canonical column
   (MAQ-466, `provider.go:29-33`); `Todo` and `Canceled` are provider-level
   state names, exactly as Linear holds them today (intake reads
   Todo+queue-label; `PromoteIssue` targets the `"Todo"` string).

3. **Native provider** (`internal/pipeline/native.go`, `NewProvider` case
   `"native"` at `provider.go:365`), all local SQL, no HTTP:

   - `IntakeIssues` → `board_issues` where `state='Todo'` and queue label
     (`pipeline`/`heal`), same `ValidateIntakeIssue` contract
     (`provider.go:139`).
   - `BacklogIssues` → `state='Backlog'` + queue label (ADR-0023 refill).
   - `PromoteIssue` → one UPDATE + `board_events` row (the caller owns the
     audit/repeat-window, unchanged).
   - `Columns` → identity map (native has no provider column IDs).
   - `SetIssueColumn` / `AddIssueLink` → UPDATE + event / comment with link.
   - `IssueRelations.BlockedBy` → `board_issue_deps` with the same
     state-holds-on-unreadable semantics as ADR-0033 (`relations.go:85-95`).

   Config: `MAQUINISTA_TICKETS_PROVIDER=native`, `TEAM_ID` = project id,
   `API_KEY` = a non-empty sentinel (the bridge's `Enabled()` gate is
   `APIKey != "" && TeamID != ""`, `bridge.go:70` — keep the contract, no
   special case).

4. **Gateway API** (mirrored through the router, `/api` stripped, zero SQL in
   the UI — `arch/dashboard.md:46-51`; implement in
   `internal/gateway/dashboard_tasks.go` alongside the existing
   `dashboard_*.go` family):

   - `GET /projects`, `POST /projects`
   - `GET /projects/{id}/issues?state=&label=&q=&limit=&cursor=`
   - `POST /issues` (project in body), `GET /issues/{key}`,
     `PATCH /issues/{key}` (title/body/state/priority/labels/assignee — every
     write validated by `internal/board` and journalled to `board_events`)
   - `GET/POST /issues/{key}/comments`, `GET /issues/{key}/events`

   Auth: the existing router bearer model (`dashboard:read` /
   `dashboard:act`). Writes that touch a machine-owned card obey the same
   ownership rule as today (see 6).

5. **CLI** (`cmd/maquinista/cmd_board.go`, `cmd_issue.go`), sharing
   `internal/board` with the gateway — one domain, two fronts:

   - `maquinista board projects [add <slug> --name --prefix --account]`
   - `maquinista board import-linear [--dry-run]` (one-shot importer)
   - `maquinista issue add <project> "<title>" [--priority N] [--label a,b]
     [--body f] [--dep KEY]`
   - `maquinista issue ls [--project p] [--state s] [--label l] [--q q]`
   - `maquinista issue show <key>` · `move <key> <state>` · `comment <key>
     "<text>"` · `label <key> --add/--rm <name>`

   The machine-side `maquinista add` (`cmd_add.go:27`) and `maquinista tasks`
   DAG verbs stay untouched.

6. **Ownership rule (who may write what).** Unclaimed states
   (`Backlog`, `Todo`) and `Canceled` are human/promoter land. Once a card is
   claimed, its column is engine-owned via `DerivedState`
   (`sync.go:28,45`): humans may comment, escalate to `Needs Human`, and set
   priority/labels, but column moves on machine-owned cards come from the
   sync loop, as they do today. This is today's semantics with no Linear in
   the middle.

7. **UI — the Tasks panel** (`maquinista-ui`, ADR-0019/0020 slice,
   ADR-0028 shell patterns):

   - Routes: `(dash)/tasks/page.tsx` (board) and
     `(dash)/tasks/[key]/page.tsx` (detail). Nav: new **Tasks** tab in
     `bottom-nav.tsx` (5→6 targets, ≥44px, ≤12-char label, e.g.
     `SquareKanban` icon) plus the desktop header nav; route group matches
     the existing `(dash)` pages.
   - Board: kanban columns by state; cards show key, title, priority chip,
     label dots, assignee. Drag between human-writable states (fallback:
     per-card state menu — same mutation path, so drag is sugar, never the
     only path). Horizontal column scroll on mobile; react-query hooks per
     the existing pages.
   - Detail: markdown body (`react-markdown` already a dependency), status
     pill, priority, labels, **comments composer**, **activity timeline**
     (`board_events`), structured actions (primary = the one state move that
     matters now; secondary grouped) — the 28/12 action-hierarchy pass is the
     visual law here.
   - One shared state→color/label module (`lib/board-states.ts`) so board,
     pills, fleet pulse and cards agree on vocabulary.
   - Visual e2e: new baselines via the existing visual gate
     (`tests/e2e/visual.spec.ts`, MAQ-376 machinery).

8. **Importer and switchover** (TB-06/TB-09 — the load-bearing part):

   - Identity is preserved verbatim: `board_issues.id :=` the Linear issue
     UUID and `key` stays `MAQ-n`, so existing `ticket_issue_map` rows
     (`issue_id` PK, `task_id` UNIQUE) keep pointing at the same cards with
     **zero rewire** of task rows. Importer updates only `team_id` on those
     rows to the native project id as part of the flip migration.
   - What imports: title/body, priority, labels (including `repo:*` and
     queue labels — ADR-0016/0017 contracts), workflow states → canonical
     states, `blocks/blocked-by` → `board_issue_deps`, comments (author
     mapped to display name), `next_seq` = max imported seq + 1.
   - Sequence: (a) intake quiesced briefly (poll pause), (b) import run,
     (c) **zero-drift gate** — frozen Linear snapshot diffed per key on
     state/priority/labels/deps/comment-count, (d) env flip
     (`PROVIDER=native`, sentinel key, `TEAM_ID=maq`) + `team_id` migration,
     (e) intake resumed. Rollback is the env flip back **while no native
     write has landed beyond the import**; after real native writes, it is
     forward-fix (Linear is then a stale mirror, honestly documented).
   - `linear.go` stays compiled and selectable after the flip (read-path
     hatch), with a dated note; decommissioning it (or Linear the SaaS) is a
     later, separate decision gated on a calm period.

9. **Approvals and cards ride along.** The approve verb's surfaces are
   already plural ("CLI, the Telegram Pipeline-topic verb and ticket-comment
   approves", `approve.go:66-67`): board comments join via
   `MAQUINISTA_TICKETS_APPROVERS` author matching, same fail-closed contract
   (`approve.go:679`). Telegram cards keep working; `notify.go` note links
   become dashboard deep links (`/tasks/{key}`) and the "Linear card" copy
   becomes "Tasks card" (TB-09 sweep). Bonus: guests get a board they can
   finally see — `maquinista issue show` needs no Linear credential, which
   MAQ-493's environment manifest can point at.

## Consequences

**For the better:** one system for the whole lifecycle (his ask: "parar de
usar o Linear"); board data stops leaving the house; per-seat tax ends; one
UI vocabulary instead of two; API/CLI parity means agents and the brisar lane
can create/move tasks through the same package guests already use; the
provider seam proves its worth instead of accreting adapters.

**Costs we accept:** we now own board uptime, migrations and UI bugs (the
board is on the same Postgres the pipeline already depends on — no new
storage class). The switchover is a deliberate, gated cutover with an honest
rollback window, not a flag dance. Visual e2e baselines grow. Linear the
account stays alive read-only until decommission is separately decided.

## Phases and derived cards

Cards live in
[`.specs/features/native-task-board/tasks.md`](../.specs/features/native-task-board/tasks.md)
(TB-01 … TB-10), each self-contained (scope, dependencies, acceptance,
evidence). **Mint nothing** until Otavio okays this ADR; the closing report
asks push/PR + minting.

## Effort Estimate

| Card | Slice | Estimate |
|------|-------|----------|
| TB-01 | Schema + accounts/projects seed | 0.5 d |
| TB-02 | `internal/board` package (states, transitions, events) | 1 d |
| TB-03 | Native provider + `IssueRelations` + config | 1 d |
| TB-04 | Gateway routes | 1 d |
| TB-05 | CLI verbs | 0.5 d |
| TB-06 | Importer + zero-drift verifier | 1.5 d |
| TB-07 | UI board page | 2 d |
| TB-08 | UI issue detail (comments + activity) | 1.5 d |
| TB-09 | Switchover + copy/docs sweep | 0.5 d |
| TB-10 | Decommission prep (read-only hatch, flag docs) | 0.5 d |

Sequencing: TB-06's dry-run against a **frozen real snapshot** must pass
before any UI merge; UI (TB-07/08) depends only on TB-04; switchover (TB-09)
is last and operator-scheduled.

**Load-bearing assumption to falsify first:** the importer reproduces the
real board with *zero drift* (per-key state/priority/labels/deps/comment
counts) and the pipeline integration suite passes unchanged with
`Provider=native`. If the diff is not clean or the suite needs
provider-specific forks, the native provider shape is wrong — stop and
re-decide.

## Revisit Triggers

- An external tenant (brisar lane) needs self-serve boards → accounts/auth
  get a real decision (new ADR).
- Linear-side automations we actually miss after 30 days on native.
- Comment-feed or events-table volume problems → partition/archive policy.
- A second deployment wants a different provider shape → revisit
  `Columns`/identity-map simplification.

## References

All read 2026-12-28 against `origin/main` @ `6eb368b` (worktree
`adr-0034-tasks-panel`); receipts re-verified at the worktree head.

- ADRs/0005 (Linear-PR pipeline), 0006 (ticket-provider abstraction,
  Proposed since 2026-10-01 — this ADR is its intended payoff), 0016
  (repo registry / `repo:*` labels), 0017 (operator cards), 0023 + 0033
  (promotion + chain edges), 0026 (spec-first pattern this ADR mirrors),
  0028 (PWA/mobile shell patterns).
- `internal/pipeline/provider.go:22-67` (canonical columns incl. ColBacklog),
  `:105` (queue label), `:139` (intake validator), `:220-249`
  (`TicketProvider`), `:365` (`NewProvider`).
- `internal/pipeline/relations.go:29-36,85-95` (`IssueRelations` capability);
  `internal/pipeline/linear.go:256` (Linear `BlockedBy` impl to mirror).
- `internal/pipeline/bridge.go:70-100` (env contract; `Enabled()`; default
  provider `linear`).
- `internal/pipeline/sync.go:28,45,146,176,312,352` (DerivedState, RunSync,
  ReconcileOnce, SetIssueColumn, SyncIssueLinks);
  `internal/pipeline/promotion.go` (ADR-0023 promoteBacklog).
- `internal/pipeline/approve.go:66-67,679` (plural approve surfaces,
  fail-closed approvers).
- `internal/db/migrations/001_initial.sql:2-26` (tasks + task_deps),
  `034_ticket_bridge.sql:11-24` (`ticket_issue_map`).
- `cmd/maquinista/cmd_add.go:27` (machine-side add), `cmd_tasks.go` (DAG
  verbs).
- `arch/dashboard.md:46-55` (route law: router mirrors, zero SQL in UI);
  `arch/pipeline.md` (queue-class labels).
- `maquinista-ui/src/components/dash/bottom-nav.tsx:22-38` (nav targets,
  44px/12-char laws), `maquinista-ui/package.json` (stack: Next 16, React 19,
  shadcn/radix, tailwind 4, react-query, react-markdown).
- `internal/pipeline/notify.go:137,179` (Linear URL carried in operator
  notes).
