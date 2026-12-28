# Implementation tickets — Native task board (ADR-0034)

- **Parent spec:** [`../../../ADRs/0034-native-task-board.md`](../../../ADRs/0034-native-task-board.md)
  (ADR-0034, Rev 1)
- **Filed:** 2026-12-28, as the authoritative implementation-card ledger for
  the spec-first card. Each card below is self-contained (scope,
  dependencies, acceptance, evidence) so it can be mirrored to the tracker of
  the day without re-deriving the design. Mint nothing until Otavio okays the
  ADR; the closing report asks push/PR + minting.
- **Hard rule:** no card may add a second task state machine, a second board
  admission writer, or a second transition validator. Every write path
  (gateway, CLI, native provider, promoter) goes through `internal/board`;
  the machine lifecycle stays `tasks.status` and `internal/pipeline`'s
  `DerivedState` remains the only engine-owned column writer.

## Dependency graph

```
TB-01 (schema + seed)
  └── TB-02 (internal/board domain package)
        ├── TB-03 (native TicketProvider + IssueRelations + config)
        │     └── TB-06 (importer + zero-drift verifier)   ← falsify-first gate
        ├── TB-04 (gateway routes)
        │     ├── TB-07 (UI board page)
        │     └── TB-08 (UI issue detail)
        └── TB-05 (CLI verbs)
TB-06 dry-run green ──▶ TB-09 (switchover + copy/docs sweep)
TB-09 ──▶ TB-10 (decommission prep / read-only hatch)
```

## Cards

### TB-01 — Schema: board tables + accounts/projects seed

- **Scope:** one migration file (next free number; duplicates exist in the
  directory — follow repo convention, verify at execution): `accounts`,
  `projects` (unique `key_prefix`, `next_seq`), `board_issues` (state CHECK),
  `board_issue_deps`, `board_comments`, `board_events`; indexes for
  `(project_id, state)`, label GIN, `key` unique. Seed the house account and
  the `maq` project (`key_prefix='MAQ'`, `next_seq` set at import time by
  TB-06). Apply via `./maquinista migrate`.
- **Depends on:** nothing.
- **Acceptance:** migration up/down clean on a copy of prod-shaped data;
  `internal/board` sees the seed project.
- **Evidence:** `make test` green; migration applied in dev DB.

### TB-02 — `internal/board`: states, transitions, events

- **Scope:** the one domain package: state vocabulary
  (`Backlog, Todo, In Progress, In Review, Changes Requested, Needs Human,
  Ready to Merge, Done, Canceled`), transition validation (human land =
  Backlog/Todo/Canceled + comments/escalation; engine-owned columns come from
  pipeline `DerivedState` — see ADR-0034 §6), key minting
  (`{prefix}-{next_seq}`), event journalling, comment insert, label/assignee
  mutation. No HTTP, no CLI wiring — pure domain.
- **Depends on:** TB-01.
- **Acceptance:** table-driven tests cover the transition matrix, including
  the machine-owned-card escalation path; no package outside
  `internal/board` mutates board tables (enforced by review + grep gate in
  CI docs later).
- **Evidence:** `go test ./internal/board/...`.

### TB-03 — Native `TicketProvider` (+`IssueRelations`) + config

- **Scope:** `internal/pipeline/native.go` implementing the full seam
  (`provider.go:220-249`) plus `IssueRelations.BlockedBy`
  (`relations.go:32`) over `board_issue_deps` with ADR-0033's
  hold-on-unreadable semantics; `NewProvider` case `"native"`
  (`provider.go:365`); config note that `MAQUINISTA_TICKETS_API_KEY` carries
  a non-empty sentinel so `Enabled()` (`bridge.go:70`) stays true without a
  special case.
- **Depends on:** TB-02.
- **Acceptance:** the existing pipeline integration suite passes with
  `MAQUINISTA_TICKETS_PROVIDER=native` against a seeded dev DB — intake
  claim, promotion (ADR-0023), chain-edge gate (ADR-0033), sync writeback
  (`DerivedState`), `SyncIssueLinks` dedup — **without forking any test**.
- **Evidence:** test run log; no provider-name conditionals added outside
  `native.go`/factory.

### TB-04 — Gateway routes

- **Scope:** `internal/gateway/dashboard_tasks.go`: `GET/POST /projects`,
  `GET /projects/{id}/issues` (state/label/q filters, cursor paging),
  `POST/GET/PATCH /issues{,...}`, `GET/POST /issues/{key}/comments`,
  `GET /issues/{key}/events`; router bearer auth (`dashboard:read` /
  `dashboard:act`); every mutation via `internal/board`; arch/dashboard.md
  route-table row added.
- **Depends on:** TB-02.
- **Acceptance:** curl matrix through the router path (cookie → router →
  gateway) matches the auth law in `arch/dashboard.md:46-51`; PATCH on a
  machine-owned card to an engine column is refused with the ownership
  error.
- **Evidence:** `go test ./internal/gateway/...` + manual matrix transcript.

### TB-05 — CLI verbs

- **Scope:** `cmd_board.go` / `cmd_issue.go` per ADR-0034 §5
  (`board projects`, `board import-linear` stub → TB-06 fills,
  `issue add/ls/show/move/comment/label`); shared `internal/board` path;
  machine-side `add`/`tasks` untouched; README/docs touch.
- **Depends on:** TB-02.
- **Acceptance:** `issue add` mints `MAQ-<next>`; `issue move` validates via
  the same matrix; `issue comment` lands in `board_comments` with
  `author_kind=human`.
- **Evidence:** command transcripts in the card.

### TB-06 — Linear importer + zero-drift verifier (falsify-first)

- **Scope:** `maquinista board import-linear [--dry-run]`: reads the current
  Linear team via the existing provider creds; writes `board_issues` with
  **id := Linear UUID, key preserved**; maps workflow states → canonical,
  `blocks/blocked-by` → `board_issue_deps`, labels verbatim (incl.
  `repo:*`/queue labels), priorities, comments (author display names),
  `next_seq = max(seq)+1`, `ticket_issue_map.team_id` update reserved for
  the TB-09 flip migration. The verifier diffs a frozen snapshot per key
  (state/priority/labels/deps/comment-count) and exits nonzero on any drift.
- **Depends on:** TB-03 (runs against both providers).
- **Acceptance:** **dry-run against a frozen real snapshot: zero drift**;
  `internal/board` state of imported cards exactly matches Linear; this
  gates TB-07/08 merge and TB-09 scheduling. If it cannot reach zero drift,
  stop and re-decide per ADR-0034's load-bearing assumption.
- **Evidence:** diff report (empty) archived to the card.

### TB-07 — UI board page

- **Scope:** `(dash)/tasks/page.tsx` + `tasks-page-client.tsx`: project
  switcher (account→project), kanban columns by state, card chips (key,
  title, priority, labels, assignee), drag between human-writable states
  with a per-card state-menu fallback (same mutation path), filters
  (label/priority/text), react-query hooks, `lib/board-states.ts` shared
  vocabulary module, Tasks tab in `bottom-nav.tsx` + desktop nav (44px,
  ≤12-char label, e.g. `SquareKanban`), mobile horizontal column scroll
  (ADR-0028 patterns), visual baselines for the new pages.
- **Depends on:** TB-04 (routes), TB-06 green (falsify-first gate).
- **Acceptance:** Playwright e2e: create/move/comment round trip; visual
  gate green including mobile viewport; a11y labels on interactive cards.
- **Evidence:** `make dashboard-web-test` + `make dashboard-e2e` logs.

### TB-08 — UI issue detail (comments + activity)

- **Scope:** `(dash)/tasks/[key]/page.tsx`: markdown body, status pill,
  priority, labels, comments composer (optimistic insert), activity
  timeline from `board_events`, structured action bar (primary state move;
  secondary grouped — the 28/12 action-hierarchy pass is the visual law),
  deep-link support (`/tasks/MAQ-n` for Telegram cards).
- **Depends on:** TB-04, TB-07 (shared vocabulary module).
- **Acceptance:** e2e comment + escalation flows; visual baselines; keyboard
  navigation sane.
- **Evidence:** e2e + visual logs.

### TB-09 — Switchover + copy/docs sweep

- **Scope:** operator-scheduled cutover per ADR-0034 §8: intake quiesce,
  import (TB-06 executable mode), zero-drift gate, env flip
  (`PROVIDER=native`, sentinel key, `TEAM_ID=maq`) + `team_id` migration,
  resume; copy sweep: `notify.go` links → `/tasks/{key}` deep links,
  "Linear card" → "Tasks card" (cards' "Ways to approve" gains board
  comment), approve-by-board-comment leg under the existing
  `MAQUINISTA_TICKETS_APPROVERS` fail-closed contract (`approve.go:679`);
  docs: `arch/pipeline.md`, `arch/dashboard.md`, `.env.example`; dated
  `Amended:` line on ADR-0006 (native provider realized) once flip lands.
- **Depends on:** TB-06 (executable + green), TB-03/04/05/07/08 merged.
- **Acceptance:** one intake tick claims a natively-created Todo card
  end-to-end; a human board comment approves a parked task; rollback
  rehearsal documented (env flip back within the no-native-write window).
- **Evidence:** cutover runbook + logs in the card.

### TB-10 — Decommission prep / read-only hatch

- **Scope:** date and document the read-only status of `linear.go` and the
  Linear workspace after the flip (kept selectable, never deleted — the
  never-delete law); flag docs for turning intake back to `linear` in
  emergencies; the actual Linear-account retirement is a separate future
  decision, gated on a calm period, and out of this ADR.
- **Depends on:** TB-09.
- **Acceptance:** docs state exactly what still works against Linear and
  what does not; the emergency flip is a one-env-var change with a tested
  path.
- **Evidence:** docs diff.
