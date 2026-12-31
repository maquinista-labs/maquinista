# Pipeline

The ticket-system ↔ maquinista bridge (ADR-0005, ADR-0006): how ticket-system
issues become tasks, and how task state mirrors back onto the board. Concern
owner: `internal/pipeline/`. Agents never call the ticket system directly —
the determinism boundary is the `tasks` state machine, the sync loop is the
only writer of derived board state, and the G8 reconciler only moves cards
whose state contradicts the DB (never a body). Provider-neutral by design
(ADR-0006): core speaks `TicketProvider` + canonical `Column`; vendor
specifics live in the provider implementation (`linear.go` for Linear).

## Intake (claim loop)

`pipeline.RunBridge` polls the ticket system every `MAQUINISTA_TICKETS_POLL`
(default 60 s, the ADR-0005 intake bound):

- fetches the team's issues in workflow state **Todo** carrying the
  **pipeline** label — via `TicketProvider.IntakeIssues` (provider chosen by
  `MAQUINISTA_TICKETS_PROVIDER`, default `linear`); since ADR-0016 R-01 the
  same query also selects `labels { nodes { name } }` and `priority`,
  surfaced as `Issue.Labels` and `Issue.Priority`; the `repo:<slug>` pointer
  travels here and drives per-task worktree provisioning (R-03). **Intake
  pages the connection to exhaustion**
  (`first: 250` + `pageInfo.endCursor`): an unpaged Linear connection stops at
  its default first page, so an old Todo card beyond it was invisible to the
  bridge while newer cards claimed and the heartbeat stayed green — the
  MAQ-86 "Todo + pipeline label, no task" stall
- **Intake validator (MAQ-366/MAQ-434):** before provisioning a worktree or
  claiming, `ValidateIntakeIssue` requires a machine queue label (`pipeline`
  or `heal`). A card with no machine label is rejected with an explicit
  intake-validator log line and creates no `tasks` / `ticket_issue_map` row.
  A card with priority 0 (Linear "No priority") is **self-healed, not
  rejected**: `claimIssue` claims it at `DefaultClaimPriority` (5), stamps
  `metadata.priority_defaulted=true`, and records an observation naming the
  default. Rejecting those cards stranded them in Todo with no task — the
  exact "Todo + pipeline label, no task" bridge-stall the ops validator
  reports (MAQ-434). `claimIssue` repeats the machine-label guard so no
  direct code path can mint a task for an untyped card. Cards already parked
  in Todo are listed by the periodic watcher audit (below) — the safety net
  for invalid cards that predate the validator.
- **Chain-edge guard (ADR-0033 / G2):** before claiming, the intake reads the
  provider's native `blocked by` relations (`IssueRelations.BlockedBy`). A
  card whose predecessor is not Done (or whose mapped task is not `done`)
  stays in Todo with no task; that is a hold, not an error. A relation-read
  failure, canceled blocker, unknown blocker state, or cycle holds the card
  and logs explicitly — the guard fails closed and never reads a failed graph
  as "unblocked".
- `ClaimIssue` inserts, in ONE transaction:
  - a `tasks` row — status `ready`, project `MAQUINISTA_TICKETS_PROJECT`
    (fallback `MAQUINISTA_PROJECT`), title `[<Key>] <title>`, metadata
    `ticket_issue_id` + `ticket_url`, and — since MAQ-13 — `worktree_path`
    pointing at the issue's sibling worktree. A refused claim (unknown
    `repo:<slug>`) inserts status `pending_approval` plus a `task_context`
    observation naming the slug instead (R-03)
  - a `ticket_issue_map` row — `pending_state` = "In Progress"
- the map row's primary key is the provider issue ID, so the INSERT **is**
  the claim: `ON CONFLICT DO NOTHING` + rollback makes re-claims no-ops
- **board-driven re-entry:** a card in Todo whose mapped task no longer owns
  the pipeline is intake again. "Owns" means a live status (`ready`,
  `claimed`, `review`, `changes_requested`, `ready_to_merge`); `done`,
  `failed`, and the `pending_approval` park do not. The intake pass claims it
  as a fresh task and repoints `ticket_issue_map.task_id` in the same
  transaction (the old task stays in the record, with a re-entry observation
  on the new row). A mapping to a live task keeps the single-owner no-op.
  For non-`done` stale mappings the card's provider `updatedAt` must normally
  be newer than the task's `status_since`: that is the difference between a
  deliberate move back to Todo and a card the sync loop simply has not mirrored
  yet. Two escape hatches keep a stale mapping from wedging the issue forever
  (MAQ-380): if the map already mirrors the stale status
  (`pending_state == last_synced_state` equals the derived column), sync has
  nothing left to push and only intake can recover it; and once the task has
  been non-live past the 15 min `todoReclaimGrace`, sync has had every
  reasonable chance to move the card, so intake reclaims even when the
  provider/DB timestamps disagree (clock skew). A `failed` mapping without a
  provider timestamp keeps the Todo-is-intake rule; a timestamp-less
  `pending_approval` park does not — it is a bridge-authored refusal waiting
  for a human, and re-claiming it every tick would clone the parked task.
  Without this the map row would block the issue forever — the other MAQ-86
  shape (Todo + pipeline label, no active task), and the MAQ-358 class where
  a promoted card's old mapping was failed/pending
- **Repo registry (ADR-0016 R-02):** `MAQUINISTA_REPOS` (`internal/pipeline/repos.go`)
  maps a ticket's `repo:<slug>` label to the repo it targets — slug →
  `{path, base, gate}` (inline JSON env value or `@/path/to/file`). Defaults:
  base `origin/main`, gate `go`; `none` is the one explicit per-repo opt-out
  (R-04: a claim-time task observation + claim/merge log lines — never a
  global off-switch). Validation is eager and typed (`ReposConfigError`
  for bad JSON/gate/path; `UnknownRepoError` for a label with no entry) —
  never guessed around. Unset env = zero-config: `ResolveOrDefault("")` → the
  deployment repo (`WorktreeRepo`), identical to pre-ADR behavior. The
  ticket-authoring recipe (label convention, registry authoring, per-repo
  `MAQUINISTA.md`, run-log placement) is
  [docs/operator-cards.md](../docs/operator-cards.md), the in-repo source
  for the maquinista-ops skill.
- **Per-task sibling worktree provisioning (MAQ-13, ADR-0016 R-03):**
  before claiming, the bridge resolves the ticket's repo and provisions the
  issue's worktree (`EnsureIssueWorktreeFrom`, `internal/pipeline/worktree.go`)
  — house convention unchanged, now per repo: `<repoBase>.<slug>` sibling of
  the task repo root (e.g. `~/code/maquinista.maq13`,
  `~/code/arapuka.maq62`), branch `<slug>` (`maq13`), branched from the
  registry entry's `base` (`origin/main` default; fallback `origin/HEAD`,
  `HEAD` only for the default base). A configured foreign base is
  authoritative — missing means provisioning fails loudly, never a different
  branch. Slug = lowercased issue key with non-alphanumerics stripped.
  Idempotent: existing worktrees are reused, existing branches are attached,
  non-git directories at the target path are refused. A label-free ticket
  uses the deployment repo (`MAQUINISTA_TICKETS_REPO`, defaulting to the
  orchestrator cwd's git root) exactly as before. An unknown `repo:<slug>`
  (or malformed registry) is **never guessed**: the claim lands
  `pending_approval` with one precise observation naming the slug, so a human
  can add the registry entry — and the fixed entry can actually re-enter:
  `maquinista requeue` re-reads the registry, provisions the worktree and
  only then flips the task to `ready` (see the requeue verb below). The
  observation states when the edit lands, because the two registry forms
  differ: `@file` is re-read per attempt, inline JSON is fixed at process
  start and needs a daemon restart. Provisioning otherwise remains best effort: a
  failure (including a configured `base` that does not resolve) claims the
  task WITHOUT `worktree_path` and the task scheduler parks it needs-human
  (below) — the loud path, never a spawn wedge. This
  replaces the manual `git worktree add` + SQL fix the MAQ-9..12 incident
  needed and closes the MAQ-62 wrong-repo worktree
- claimed tasks flow through the task-scheduler → EnsureAgent → agent_inbox
  path (wired in `orchestrator start` since EX-07, see "Task scheduler"
  below); bridge tasks carry no `metadata.role` and claim as default
  `implementor` (the pipeline-worker soul from migration 035) — except
  heal-labeled claims (MAQ-221): doctor findings claim as
  `metadata.role=healer` tasks at priority 7 (schema default is 5 and
  dispatch orders priority DESC), and the cmd-side worker spawns route the
  role to the pipeline-healer soul (migration 048) via
  pipeline.SoulTemplateForRole. Since MAQ-273 the card itself is the
  escalation tier: the doctor's deterministic heal registry
  (`internal/heal`) fixes known findings in place first — card filing is
  a scarce resource (07/12 quota exhaustion) — and only unknown or
  persistently recurring findings file, carrying their tier-1 attempt
  history in `operator_cards.metadata` (see arch/agent-lifecycle.md,
  ADR-0017 tier-1 amendment)
- **Intake heartbeat + stall alarm (MAQ-93):** the bridge used to leave no
  queryable trace — health had to be inferred from board lateness, and a
  ticket sitting in Todo without a task read as a "bridge stall". MAQ-60
  (an ADR-0017 operator card — carries `operator`, deliberately
  `pipeline`-label-free, invisible to intake by construction) sat in Todo
  for a morning and got reported as an outage; it was the designed resting
  state. The heartbeat makes bridge health a fact: migration `047` adds the
  singleton `bridge_heartbeat` row
  (provider, poll interval, `last_poll_at` = tick attempted, `born_at` = the
  row's birth — stamped once, never refreshed, `last_ok_at` =
  last clean intake fetch, `issues_seen`, cumulative `claims_total`, the
  last error's diagnosis, and `stall_notified_at` — the alarm's ledger);
  every poll upserts it (attempt + outcome, the outcome write survives
  only an ok tick's `last_ok_at`). **The premise-gate contract:** a bridge
  stall is `COALESCE(last_ok_at, born_at)` older than the stall bound
  (`BridgeStallBound`: 3× poll interval, floor 10m) — NEVER a Todo issue's
  age; the never-ok fallback anchors on the immutable `born_at`, not the
  per-tick-refreshed `last_poll_at`, so a live bridge failing every fetch
  since boot still goes stale and alarms (a continuing outage stays one
  note — the anchor must advance past the notification to re-arm). An
  `operator` card queued in Todo may sit indefinitely. The alarm
  rides the dispatch tick (`bridgeLivenessPass`, after the MAQ-54 belt): a
  stale heartbeat fires ONE 🆘 per stall episode on the Pipeline topic
  (exactly-once via the guarded `stall_notified_at` claim; any successful
  poll newer than the notification re-arms), and a disabled bridge (no
  heartbeat row) is a no-op. Notify-only — restarting the orchestrator is
  operator work; the belt exists so a dead bridge is loud instead of a
  Todo column that "looks stalled"

## Backlog admission — `promoteBacklog` (ADR-0023 M0)

The ring is engine-owned end to end: on every bridge tick `RunBridge` claims
the intake first (`claimReady`) and then refills it from **Backlog** with
`promoteBacklog` (`internal/pipeline/promotion.go`). There is no second
ticker and no external promoter in the write path; a leg that finishes just
after a tick is replaced on the next 60 s tick, not after an hourly cron.

**Flags (M0 defaults off).** `MAQUINISTA_PROMOTE` truthy enables board
writes; unset/false is the pre-merge behavior (nothing moves) while the pass
still records counters. `MAQUINISTA_PROMOTE_INTERVAL` throttles the pass
(default 60 s, floor 30 s), `_BURST_CAP` caps admissions per pass (default
3), `_REPEAT_WINDOW` is the no-repeat window (default 24 h),
`_DRY_RUN=1` logs the decision and writes nothing, `_IDLE_FILL` is the
empty-intake window that unlocks p3 (default 30 m, `0` off), and `_ALARM`
is the starvation alarm window (default 2 h). `SANDBOX_MAX_VMS` is the
capacity ceiling. Rollback is flipping `MAQUINISTA_PROMOTE` off — the pass
keeps observing, no card moves. The alarm note follows the board-write
switch: it fires only when `MAQUINISTA_PROMOTE` is on and not a dry run, so
the M0 default-off deployment is behavior-identical (counters only).

**Eligibility (ported, not re-invented).** A candidate is state `Backlog` +
label `pipeline`, a ready spec (`ValidateBacklogIssue`), and priority 1 or 2.
Idle-fill admits the oldest p3 with the same label/spec only after the
claimable intake has been empty for `_IDLE_FILL` and only into slots left
after the p1/p2 pass; p4, p0 and unlabeled cards never enter this lane. The
24 h window is durable Postgres state: table `promotions` (migration `074`,
audit columns issue/key/from/new state/priority/reason/actor/at, actor always
`engine` inside `promoteBacklog`). A candidate promoted in the window is held
with `repeat_window`.

**Single-gate invariant (MAQ-482, G5).** One validator owns admission
readiness, in the engine: `ValidateIntakeIssue` remains the Todo queue-label
guard, and its sibling `ValidateBacklogIssue` (`internal/pipeline/provider.go`)
is the ONLY readiness authority for Backlog admission, called inside
`promoteBacklog` before a candidate enters the lane.
It requires the three sections — Problem, Acceptance criteria, Out of scope —
plus the ~500-character floor, exact parity with the external promoter's
gate, not a new policy. The script's own readiness check is retired after
the M1 shadow-compare window (single-writer law): from then on one validator
owns admission readiness, in the engine, and no external writer re-applies a
second opinion. A rejected candidate is logged explicitly
(`pipeline: promotion: backlog validator rejected <key> (<title>): <reason>`)
and the pass records `not_runnable` on the heartbeat, never `no_candidates`.

**Chain edges and successor promotion (ADR-0033 / G2).** The order between
cards is the provider's native `blocks` / `blocked by` relation — never body
prose. Before choosing candidates, `promoteBacklog` reads the `blocked by` set
of every otherwise-eligible card (`IssueRelations.BlockedBy`, Linear
`inverseRelations` of type `blocks`) and drops any card whose blockers are not
satisfied. A blocker is satisfied when the provider reports it `Done` **or**
its mapped task is already `done` (local truth may lead the board mirror);
`Canceled` does not satisfy, and missing/deleted blockers, unknown states,
cycles, or a failed/partial relation read hold the card. The gate fails
**closed**: `ErrUnsupported`, a transport/auth error, a partial graph, or a
cycle promotes nothing and records the matching hold reason
(`relations_unavailable`, `blocked_cycle`, `blocker_canceled`,
`blocked_unknown`, `blocked`) with an explicit log line. An unreadable graph
or a cycle also lands one Pipeline-topic note per episode (the guarded
`promote_relations_alarm_at` / `promote_cycle_alarm_at` update is the
claim); a clean pass clears the episode and a fresh hold re-arms.
The successor enters the **same** pass's candidate set when its last blocker
reaches Done: `claimReady` runs first in the tick, so worst case Done →
next claim is two bridge ticks (promote, then claim), capacity permitting; a
capacity-bound successor stays eligible in Backlog with `no_capacity`.

**Target state.** A chain is a first-class relation on the board: a human
draws A blocks B, B blocks C once, and the engine promotes the unlocked head
of the chain as predecessors reach Done; no operator re-prioritization (the
old "p0 na mão") is part of the mechanism. `p0` returns to its documented
meaning, "not triaged yet" — it is no longer a chain hold. Existing prose
markers are documentation only; the one-time migration to relations is an
operator runbook (ADR-0033 D3), not a runtime parser.

**Capacity is engine-native.** `free_slots = SANDBOX_MAX_VMS − live legs`.
Live legs come from the sandbox provider's own `Destroyer.LiveLegs`
enumeration — the same authority `vm_hibernate` uses to evict, not
`ps`/`ssh` reconstructed and not a board read. The daemon's `agents` table is
the explicit deploy-transition fallback when the backend cannot enumerate
(tmux), never the old external `MAX(db, linear)` guess. Admission is
`min(free − inflight, burst cap)` under a Postgres advisory lock, so bridge
replicas cannot spend the same slot twice. Inflight is now an engine DB fact
(G8/MAQ-483): `tasks` rows in `ready`, `claimed`, `review`,
`changes_requested`, or `ready_to_merge` that do **not yet have a live
task-scoped agent**. A live leg is already in `live` and must not be
subtracted a second time; `pending_approval` is parked and has no leg, so it
never counts. The old `MAX(db, linear)` survives only as a
short deploy-transition fallback (`MAQUINISTA_INFLIGHT_FALLBACK_WINDOW`,
default 10m from process start, 0 off) and logs whenever it
uses the larger board count; normal admission never reads board cards.

**Leg-path hold is engine-native (G4).** A recent p1/p2 task parked in
`pending_approval` holds admission when the **motor's own park ledger** says
its leg path broke: the newest `task_context.cause` is one of
`first_token_stall` (prompt submitted, guest never started), `prompt_parked`
(submit never landed), `true_freeze` (freeze watchdog), `egress_loss`, or
`llm_error`; or the task carries `metadata.stop_reason=infra`; or the engine
wrote a dispatch-liveness marker / `watchdog:` verdict on it; or the doctor
has an open `doctor_stalled_no_artifact` card for it. The decision
never reads `tasks.title`/`tasks.body` or Linear card prose — reconstructing
substrate health from the board was the defect ADR-0023 removed. Priority is
still the board priority captured as `metadata.board_priority` at claim time:
`tasks.priority` is the engine queue class (`DefaultClaimPriority=5`, heal=7),
not a copy of the board card.

The hold clears automatically on the first pass after every such parked task
leaves `Needs Human`. It is announced once per 24h while it persists (the
guarded `bridge_heartbeat.promote_hold_notified_at` update is the claim, so
bridge replicas cannot double-post) and the reason is always visible as
`promote_hold_reason=leg_path_hold` in the heartbeat. An operator override
equivalent to the old script's `--force` is explicit and logged:
`MAQUINISTA_PROMOTE_FORCE_LEG_PATH=1` (or `MAQUINISTA_PROMOTE_FORCE=1`)
bypasses only this hold and emits a log line naming the native evidence.
`promote_hold_since` marks the current episode and is cleared with it. The
external `promote.py` leg-path rule is retired (M2) / shadow-compare only:
the engine is the sole admission and hold writer, per the ADR-0023
single-writer law — an external process may read the board and compare, but
must never hold or promote.

**Heartbeat + starvation alarm (G7).** `bridge_heartbeat` gains
`promote_candidates`, `promote_promoted`, `promote_free_slots`,
`promote_hold_reason` ∈ {`no_candidates`, `not_runnable`, `leg_path_hold`,
`repeat_window`, `no_capacity`, `blocked`, `relations_unavailable`,
`blocker_canceled`, `blocked_cycle`, `blocked_unknown`}, the ADR-0033 chain
counters (`promote_blocked`, `promote_relations_unavailable`,
`promote_blocker_canceled`, `promote_blocked_cycle`,
`promote_blocked_unknown` — migrations `075`/`076`), plus the idle-fill,
no-candidate, relation-unavailable and cycle episode anchors and alarm
ledgers, and the leg-path hold episode/announcement ledger
(`promote_hold_since`, `promote_hold_notified_at`). `not_runnable` is the
"Backlog is full of cards, but none has a runnable spec" stall and is
deliberately distinct from `no_candidates` ("the board has nothing in the
lane"): only the latter feeds the starvation alarm, so an unfit board is
visible as a readiness problem, not as starvation. The dashboard liveness
view reads these next to the existing bridge row. If promotion is enabled, `no_candidates &&
free_slots > 0` persists past `_ALARM`, one 🆘 note lands on the Pipeline
topic per episode (the guarded `promote_alarm_at` update is the claim); a
later candidate clears the episode and a fresh starvation re-arms.
`relations_unavailable` and `blocked_cycle` likewise each emit one note per
episode, independent of the starvation window, so an unreadable graph or a
cycle cannot hide behind an ordinary `blocked` hold.

**Rollout.** M0 (this change) lands the pass with flags off and counters on.
M1 sets `MAQUINISTA_PROMOTE=on` while `maq-promote-hourly` runs
`--dry-run` as a shadow for ≥24 h; M2 deletes the cron, retires
`~/.hermes/state/maq_promote.json`, and retires the script's own leg-path
hold (shadow-compare only — it may not write or hold). The engine leg-path
hold (G4) is live whenever `MAQUINISTA_PROMOTE` is on. M1/M2 are operator
follow-ups, not part of this PR.

## Shelf contracts and daily triage (G9)

Admission reads machine facts — the queue-class label, the board priority,
ADR-0023's readiness/repeat/capacity gates, and the native blocked-by relation
(ADR-0033 / G2). It cannot read intent. Each shelf therefore carries an
explicit contract; a card's shelf is a triage decision, never an accident.
The target state "Backlog → In Progress with no human push" holds **only**
for the shelves marked admitted below — a priority value never carries queue
policy by itself. This table describes **Backlog admission only**
(`promoteBacklog`); it does not govern cards already in `Todo`, which the
bridge intake claims independently (and still self-heals on a missing
priority at the default, MAQ-434).

| Shelf | Board shape | Automatically admitted? | Contract |
|---|---|---|---|
| Intake | Backlog + `pipeline`, p1 or p2 | Only with `MAQUINISTA_PROMOTE=on`, after the claimable intake is empty, and only when a free slot remains after inflight work, the burst cap allows it, no leg-path hold is active, the repeat window has passed, and the spec is ready | Runnable and spec-ready; leave at least one p1/p2 in Backlog while slots are free. `heal` cards are filed directly into `Todo` (`linear.go`) and claimed there, not promoted from Backlog. |
| Idle-fill | Backlog + `pipeline`, p3 | Only after the intake has been empty for `MAQUINISTA_PROMOTE_IDLE_FILL` | Runnable, lower-urgency work. The gate is ADR-0023 §Layer 2, implemented by `promoteBacklog` — not redefined here. |
| Deliberate shelf | Backlog + label, p4 | **No** | Closed on purpose: speculative, gated, or not yet worth a slot. A free slot never drains this shelf. |
| Untriaged | Backlog p0 ("No priority") | **No** | Post-G2: not triaged yet; p0 is never a chain hold (MAQ-480 retired "p0 na mão"). This is Backlog admission only: a p0 card already in `Todo` is still claimed and self-healed at the default priority (MAQ-434). |
| Unclassified | no queue-class label | **No** | Invisible to intake by construction. The 24 h contract below makes this transient. |

### p0 policy

**Post-G2 semantics (ADR-0033 D4).** With the blocked-by guard live
(MAQ-480), Linear priority 0 means exactly "not triaged yet". It is not a
queue policy, not a chain hold, and never an admission lane. Chain waiting is
represented by the native relation and reported as `blocked`; p0 only means
a human still owes the card a priority. The old manual hold (`p0 na mão`) is
retired: a successor's order lives in the relation, not its priority. The
daily-triage contract below is how the priority debt is discharged.

**Rollback note (ADR-0033 D3 step 5).** If G2 must be rolled back to a
pre-MAQ-480 binary, restore p0 on the still-held successors *before*
disabling the guard, otherwise the old promoter sees ordinary p2 cards and
promotes them without the blocked check. Relation data itself is harmless
and should stay.

### Daily-triage contract (standing rule)

Every card gets a triage decision within **24 h of creation**. Leaving it
unlabeled, at p0, or on the wrong shelf is not a neutral state; it is an
unmade decision.

- Exactly one queue-class label: `pipeline`, `heal`, or `operator`
  (ADR-0017). No card stays unclassified past the window.
- A real priority: p1–p4. p0 is allowed only as an explicitly dated triage
  note ("not triaged yet, revisit <date>"); it is never a chain hold and is
  not a parking spot.
- If the card is **not runnable yet** (missing spec, decision, dependency,
  repo/registry, or prerequisite), the triage comment follows the
  **not-runnable branch of the external `maquinista-backlog-triage` skill**:
  name what is missing, who owns it, and what would
  make the card runnable. Then place it on a deliberate shelf — p4 for
  speculative/blocked machine work, `operator` for a human action — instead
  of masking "not ready" as p0 or an absent label.
- Runnable but lower-urgency work goes to p3, where idle-fill may admit it
  after the empty-intake window. The idle-fill gate lives in ADR-0023
  §Layer 2 (`MAQUINISTA_PROMOTE_IDLE_FILL`, owned by the ADR-0023
  implementation card); this contract only states which shelf p3 is for and
  does not duplicate the eligibility rule.
- p4 is a decision, not neglect: a card only sits there because triage
  judged it not worth a slot now. Moving it out is a triage action (or the
  relation becoming Done, ADR-0033 / G2), never an admission surprise.

The cadence stays the existing daily triage job (`maq-backlog-daily` / skill
`maquinista-backlog-triage`, ADR-0023 §Layer 4); this section is the standing
contract it executes, kept beside the admission docs so the shelf state is
readable from the engine's own architecture, not only from the skill file.

## Queue-class labels: `pipeline`, `heal`, `operator` (ADR-0017)

Every active card on team MAQ carries exactly one **queue-class** label.
The label — not the column, not the issue type — decides who acts on it:

| Label | Queue class | Who acts | Bridge-claimable? |
|-------|-------------|----------|-------------------|
| `pipeline` | machine | implementor / reviewer / fixer / merger | yes |
| `heal` | machine | healer role at priority 7 (MAQ-221) | yes |
| `operator` | human | operator: walk a gate, decide, approve | **never** |

The machine classes (`pipeline`, `heal`) and the human class (`operator`)
are **mutually exclusive**: a card is either machine work or human action,
never both. Labels such as `profile:*`, `plan-gate`, and `repo:<slug>` are
orthogonal metadata and do not change the queue class.

**Intake semantics are untouched.** `IntakeIssues` still selects
`state = Todo` with `labels some { name in ["pipeline", "heal"] }`
(`internal/pipeline/linear.go`). `operator` is absent from that filter by
design, so labelling a card `operator` can never make it claimable — and a
card that accidentally carries both `operator` and `pipeline`/`heal` WILL
be claimed as machine work. That is a filing bug: remove the machine
label rather than relying on one label "winning".

**Gate/operator cards MUST carry `operator`.** The old pencil convention
(unlabeled card plus "OPERATOR CARD, bridge must NOT claim this" in the
body) is retired: silence was the failure mode (MAQ-60 sat invisible in
Todo for a morning, ADR-0017 §Context). Existing operator cards get the
label retroactively; MAQ-60 was the first live card. Filing instructions
live in [docs/operator-cards.md](../docs/operator-cards.md) (the in-repo
source for the maquinista-ops ticket-authoring section).

**Anomaly invariant:** an active (`Todo`) card carrying *none* of the
queue-class labels must not exist. Such a card is untyped — invisible to
intake by construction and invisible to the human queue too. A
machine-labelled (`pipeline`/`heal`) Todo card with **no priority** is no
longer an intake rejection: since MAQ-434 intake self-heals it at the default
priority and records the fact on the task, so it leaves Todo on the next
sync. The watcher still flags a no-priority machine card that *remains* in
Todo past the grace window — that persistence now means intake/sync is
stalled, not that the card is unpromotable. Operator cards deliberately carry
no machine label and are exempt. Since OC-2 the watcher enforces this: past
the grace window it posts an anomaly line on the Operator queue topic, so
MAQ-60's silent morning cannot recur. The board audit
(`state = Todo AND (labels none of (pipeline, heal, operator) OR (labels any
of (pipeline, heal) AND priority = 0))`) remains the manual cross-check;
expected empty once intake has run.

The label is a Linear board marker, not the local `operator_cards` table:
the latter is the daemon doctor's dedup ledger for cards it files
(ADR-0018 D5), not a queue classification.

## Operator watcher — the human-debt ledger (ADR-0017 OC-2)

`WatchOperatorQueue` rides the SAME `RunBridge` tick as intake and turns the
operator queue into a push surface. It reads a provider-neutral snapshot
(`OperatorQueueSource`, implemented by Linear: all `Todo` issues + every
`operator`-labelled issue in any state) and posts into the dedicated
**Operator queue** forum topic through the synthetic `operator` notifier
agent (migration 057). The watcher never claims or mutates a card; Linear
remains the source of truth.

- **Events** — exactly-once per episode, driven by the local state row:
  - **queue-entry** — a card becomes active (or receives `operator` while
    already active): `[MAQ-n] title`, the one-line ask (first body line,
    markdown stripped), and the Linear link.
  - **48 h aging re-ping** — an active operator card with no board-state
    change for `MAQUINISTA_OPERATOR_AGING` gets one re-ping per window. The
    entry itself stamps `last_ping_at`, so an already-old card announced for
    the first time does not immediately re-ping.
  - **closure** — an active operator card reaching Done/Cancel emits one
    ledger line. A card already closed before the watcher first saw it is
    history, not a fresh closure.
  - **anomaly** — a `Todo` card carrying neither `operator` nor a machine
    queue label (`pipeline`/`heal`), or a machine-labelled `Todo` card with
    no priority that *remains* unclaimed, past
    `MAQUINISTA_OPERATOR_ANOMALY_GRACE` posts the "unclaimed/untyped" or
    "no priority" alarm once per episode. Intake self-heals a missing
    priority (MAQ-434), so a persistent no-priority card is evidence of a
    stalled intake/sync leg, not a normal rejection.
- **State (migration 057, `operator_queue_state`)** — one row per observed
  card: board state/labels, active flag, aging and anomaly anchors, and the
  announcement ledgers (`entry_announced_at`, `last_ping_at`,
  `anomaly_announced_at`, `closed_at`). This is also the local mirror the
  dashboard Operator view reads; the view never calls Linear.
- **Dashboard view (OC-3)** — `/operator` in `maquinista-ui` answers "what do
  I owe the machine": active `operator` rows from `operator_queue_state`,
  sorted oldest first, with ID, title, Linear link, age, and last watcher
  event. Empty state is the explicit **"no human action pending"**. The
  page's `GET /api/operator` is a direct local-mirror read in this phase;
  MAQ-87/88 move it behind the gateway `dashboard:read` surface without
  changing the semantics.
- **Topic provisioning** — the bot's topic provisioner (`ensureOperatorQueueTopic`,
  same path as `ensurePipelineTopic`) creates the "Operator queue" topic +
  owner binding for the synthetic `operator` agent when the seed row exists
  and is unbound. It is a separate agent from `pipeline` on purpose: the
  relay fans every outbox row to all owner bindings of an agent, so sharing
  the pipeline notifier would mirror every merge/verdict note into the
  human-debt ledger.
- **Config** — `MAQUINISTA_OPERATOR_AGING` (default `48h`) and
  `MAQUINISTA_OPERATOR_ANOMALY_GRACE` (default `24h`); invalid values fall
  back loudly to the defaults. The watcher is enabled whenever the provider
  supports the snapshot extension (Linear does); a watcher failure is logged
  but does not mark the intake poll failed.

## Task scheduler (EX-07)

### Spawn substrate (MAQ-289 / ADR-0021)

SpawnFresh is provider-aware: it receives the daemon sandbox provider and,
under a firecracker fleet, boots guest-capable roles as real VMs
(`cmd=""` → static runner profile, cwd `/work`, no tmux readiness wait,
transcript mirror). `agentspawn.GuestCapableRoles` is the cutover seam —
adding a role there flips its spawns to VMs with no call-site change.
**Since the MAQ-304 P5 cutover, the full worker set is guest-capable**:
`reviewer` (MAQ-301 — RO stage snapshot, VERDICT parsed host-side) and
`implementor`/`fixer`/`merger` (MAQ-304 — all four ADR-0021 unblock
conditions landed: the credentialed git relay carries pushes, the vsock
completion channel carries done/pr_create, proofs execute in-guest since
MAQ-492 (the rootfs bakes go/make/python3/psql) AND the host re-runs them
on the pushed tree (reviewer round + the merge queue's quality gate), and
stage-in gained the RW write-back family: a thin REAL-SHA pack + `task.meta`; the guest branch
is created under the host branch name and pushes land on the exact
upstream ref the drainer/merge queue address; the merge queue
reconciles the task worktree with origin/<branch> before any local
operation — `git.SyncBranchToRemote`, the clobber guard (fast-forward /
keep unpushed / reset a clean divergence / defer a dirty one)). Write-back
roles refuse to spawn without the git relay armed. Stage failure kills
the spawn loud (no tmux fallback, no empty-VM boot). Every guest stage also
carries the generated environment manifest (MAQ-493): tools from the
deployed rootfs manifest (including the MAQ-492 proof toolchain), live
egress/credential policy, the role's proof pointer (in-guest `PROOF: go-test`
when the baked toolchain is present, `PROOF: host-gate` only for an image
predating MAQ-492) and any armed merge-conflict file list; `rc.sandbox` installs it as
`/work/.pi/APPEND_SYSTEM.md` so the runner starts with those facts. `healer` and
`arbiter` stay host-bound; the pin is default-deny for any new role.
Rollback stays one map edit + restart (tmux remains the sanctioned
fallback through P7, ADR-0010).

`taskscheduler.Run` runs inside `orchestrator start` (cmd_start.go), in the
same tickets-enabled block as review dispatch. Wake triggers: LISTEN
`task_events` + 30 s poll fallback. "Live" for task-scoped agent rows means
`status IN ('running','idle','working','spawning')` — `stopped` does NOT
block a claim (MAQ-18): SpawnFresh pre-registers rows as `stopped`, the
sidecar marks vanished windows `stopped`, and `maquinista stop` parks rows
that way; a task wedged behind such a row would be silently unclaimable.
The dashboard "stopped + empty instance_ref = needs provisioning" state is
role=`user`/task_id NULL only, so it never collides with this.
`DispatchOne` claims one `ready` task with no live agent (`FOR UPDATE SKIP
LOCKED`, `uq_agents_task_live` keeps replicas honest), releases stale
`stopped`/`archived` rows of previous attempts to `dead` inside the claim
TX (freeing the unique-live slot for the fresh spawn), flips the task to
`claimed`, then the cmd-side `ensureTaskWorker` adapter spawns the
implementor. Owner-addressed `ready` rows (`owner_agent_id` non-empty) are
skipped by the claim pass and journaled: they are reserved for the
coordinator's `a2a.DelegateTask` hand-off, so an autonomous implementor can
never double-dispatch the same ask while the specialist is working it
(MAQ-449). The shell `maquinista-claim` path applies the same reservation
(owner empty or equal to the caller). Every automatic requeue/reopen into
`ready` — the pre-review gate rejection and spawn-failure backoff included —
clears that live owner alongside `claimed_by`/`claimed_at`; delegation
cannot start on a non-`ready` or already-claimed row, and a failed first
hand-off releases a pre-set owner, so a reserved row always has a way out.

- worktree guard: the task must have a usable `worktree_path` — SpawnFresh
  does not stat; a bad path fails the spawn with a readable error and
  DispatchOne reverts the task to `ready` behind a backoff window (below)
  for a later tick
- **open-PR dedup (MAQ-436):** before claiming a ready task, DispatchOne
  checks for an open deliverable — a recorded `pr_url` whose `pr_state` is
  exactly `open` (an empty/NULL state is NOT open: the re-dispatch
  transitions deliberately clear `pr_state` while leaving `pr_url` to
  request a fresh implementation), or a live `merge_queue` entry
  (`pending`/`merging`). An open PR is never re-spawned as a fresh
  implementor for a ticket-mapped (pipeline) task: the claim tx flips it to
  `review` with a fresh `done_at` (a `task_context` observation records the
  dedup) and the dispatch pass follows up on the existing PR; a live
  `merge_queue` entry instead flips it to `ready_to_merge` so the merge
  drainer continues the queued merge. Dedup only fires when the task has a
  usable `worktree_path`; worktree-less tasks fall through to the MAQ-13
  park below (review/merge dispatch both require a worktree, so deduping them
  would strand the task). An open PR on a NON-pipeline task keeps the legacy
  fresh-spawn path: every review consumer (review dispatch, liveness, the
  doctor's stalled sweep) is pipeline-scoped, so `review` would strand the
  row. This closes the
  post-park resolver loop where a re-armed task with a deliverable already
  in review kept minting workers that failed on the existing PR
- **worktree-less park (MAQ-13):** a `ready` task with no `worktree_path` is
  never claimed at all — DispatchOne parks it `pending_approval` inside the
  claim tx with a `task_context` verdict note and ONE Pipeline-topic ping.
  This replaced the old revert-to-`ready` loop that spun ensure_agent errors
  at ~43 lines/sec during the MAQ-9..12 incident
- **unspawnable backstop (MAQ-13):** `taskscheduler.ParkUnspawnable` runs on
  every scheduler wake and parks `claimed` tasks that have no
  `worktree_path`, no live agent, and have been claimed longer than
  `MAQUINISTA_WORKTREE_GRACE` (default 10m) — legacy wedged rows and tasks
  that lost the race between claim and ensure. Exactly once by guarded
  transition (`claimed` → `pending_approval` + note in one tx)
- **runner-not-ready park (MAQ-299):** when `SpawnFresh` gives up — the
  smart readiness probe (pane process, pi session store) found nothing
  through the 15 s wait AND the one in-place retry (`ErrRunnerNotReady`) —
  DispatchOne parks the task `pending_approval` (guarded
  `claimed` → `pending_approval`, verdict note, Pipeline ping, park
  fanout) instead of reverting to `ready`. The old revert loop is what
  minted `-r4/-r5/-r7/-r8` on fake pi deaths; a dead runner now costs
  exactly two panes and one human ping, never another round
- **spawn-failure backoff + park (MAQ-339):** any other `EnsureAgent` failure
  (mint/insert error, instant spawn error) no longer reverts to `ready` and
  waits to be re-claimed on the next wake — that revert fires `task_events`,
  so the scheduler woke on its own write and re-claimed the same task at
  database round-trip speed (MAQ-342: ~33.5k attempts / 7 min, log storm,
  zero progress). Migration `055` adds `tasks.spawn_failures` +
  `tasks.spawn_backoff_until`; the claim pass skips tasks inside their
  window, the failure path bumps the counter, clears the lease and any
  delegated owner, and sets
  `NOW() + LEAST(30s * 2^n, 15m)`, and a successful dispatch resets both.
  After `spawnFailureParkThreshold` (5) consecutive failures — ~8 min of a
  broken ladder — the task parks `pending_approval` with a verdict note and
  ONE Pipeline ping: a spawn substrate that stays broken is human work, not
  a reason to churn. Both fields are also cleared on requeue, so an operator
  un-park starts with a fresh budget.
- **id mint always yields (MAQ-339/MAQ-344/MAQ-346):** `<role>-<taskID>[-rN]`
  via `pipeline.MintWorkerID` (role default `implementor`, overridable via
  `tasks.metadata->>'role'`; same shape as the reviewer mint). The next suffix
  is resolved in one `MAX(suffix)` query over `<base>` + `<base>-r%` (the base
  counts as suffix 1, `-rN` rows as N), so the whole readable space costs one
  query and `max+1` is the next free id. The mint walks the readable `-rN`
  ladder to `mintSequentialLimit` (1000) and then mints
  `<role>-<taskID>-r<limit>-<tag>` from `crypto/rand` instead of answering
  "exhausted". Dead agent rows are historical evidence and are never deleted,
  so a task that burned 99 legs in a retry loop still mints — the old `n < 100`
  ceiling had no case in the scheduler, and a churn event that burned r1..r94
  (the nemotron 429 loop) walked the ladder into a hard mint failure, which
  *was* the wedge. Exhaustion of an id space is no longer a reachable failure
  mode; the agents primary key remains the only uniqueness authority (a lost
  race surfaces as an insert error and takes the backoff path above).
- **mint/non-retryable park (MAQ-346):** an exhausted mint is immutable
  (older builds emitted `mintAgentID: exhausted retries`; the single-query
  mint above cannot hit the old 99-id ceiling) and DispatchOne parks
  `pending_approval` instead of bouncing back to `ready` and hot-looping the
  queue. Every park returns `(true, nil)`, so the next tick picks the next
  `ready` task instead of re-claiming the same one; other unclassified spawn
  failures keep the MAQ-339 backoff/park ladder rather than leaving a
  terminal `failed` row.
- exec contract: `pipeline.ResolveWorkerExec` reads the pipeline-worker
  soul's frozen extras (`default_runner` + `reasoning_class`); on read
  failure the spawn falls back to `cfg.DefaultRunner` (workers are cheap and
  replaceable — review dispatch treats the same failure as hard)
- everything else is `agentspawn.SpawnFresh`: soul clone (pipeline-worker),
  memory seed, tmux window (see **Spawn substrate**, below), sidecar inbox
  goroutine
- the scheduler then enqueues `/work-on-task <id>` (external_msg_id
  `task:<id>` dedup) and sets `tasks.claimed_by`; `HealMissingInbox` covers
  the crash-between-claim-and-enqueue wedge; once the spawn has an owner
  the claim announces itself on the Pipeline topic (MAQ-22 one-liner,
  `pipeline.Notifyf`; the exactly-once guard is the guarded claim itself —
  one `ready`→`claimed` flip per claim — not the agent id: `EnsureAgent`
  returns a non-empty id on both outcomes, so the `ErrAgentAlreadyLive`
  path (a racing spawn's already-live pane, which the claim routes a fresh
  /work-on-task to) announces too; the note interpolates the task's
  `metadata->>'role'`, defaulting to implementor)
- two MAQ-18 safety nets run each wake: `LogBlockedReadyTasks` journals
  every `ready` task skipped because a live agent still holds it (no
  silent skips), and `ReapStaleClaims` releases `claimed` tasks back to
  `ready` when all their task-scoped agent rows are non-live and the
  claim is older than 5 min (mid-flight implementor death; the bound
  protects fresh claims whose agent row is still in SpawnFresh's stopped
  pre-registration phase) — each release announces the requeue-after-heal
  on the Pipeline topic (MAQ-22; the guarded UPDATE's RETURNING is the
  exactly-once guard)
- **freeze arm + restart sweep (MAQ-31):** `RetireFrozenClaims` runs each
  wake BEFORE the reaper — a live row on a `claimed` task that meets the
  shared freeze predicate (pipeline.FreezeFilterSQL: no outbox row AND no
  transcript growth past `MAQUINISTA_WATCHDOG_IDLE`, older than
  `MAQUINISTA_WATCHDOG_SPAWN`) is retired (🆘 exactly once via the guarded
  retire) so the reaper's all-rows-non-live check passes on the same wake
  and the claim requeues to `ready` for a fresh `-rN` implementor. The
  respawn budget is capped per task (`MAQUINISTA_WATCHDOG_RESPAWN_CAP`,
  default 3 — the freeze observation rows are the ledger): once spent, the
  next freeze parks needs-human in the same retire tx instead of
  requeueing, so a systemic outage cannot loop
  freeze→requeue→claim→freeze forever.
  `HealRestartCohort` runs once per boot, on the first scheduler wake past
  a small post-boot grace (3× the monitor poll interval): live task rows
  whose `last_seen` predates the boot and that never signaled post-boot —
  no outbox row ever AND no transcript growth since the boot (the crash-
  restart cohort) — are healed — implementor ghosts via the reaper,
  reviewer ghosts via dispatchPass, fixer episodes re-armed (fix row
  released atomically with the retire), newborns spared; a pane that
  survived the crash and is mid-turn re-binds and streams, so its
  post-boot transcript growth vetoes the heal (MAQ-9, boot-relative). The
  grace is load-bearing: the monitor's first poll (and thus the first
  post-boot transcript touch) lands ~one poll interval after `go mon.Run`,
  so a sweep at +0s would race it, find every pre-boot row silent, and
  murder mid-turn survivors on sight — the veto would be dead code.
  Per-ghost failures don't abort the sweep; unswept survivors are logged
  and fall back to the continuous arms.
- **boot binding sweep (MAQ-38):** before any pane respawns,
  `agent.SweepStaleWindowBindings` runs once per orchestrator boot: every
  `agents.tmux_window` binding that does not resolve to a live pane named
  for the row's own id is cleared (stale corpses, collided ids), and live
  rows that held a collided id are reported ONCE, loud, on the Pipeline
  topic (🧹 with the row-by-row mismatch) instead of silently starving
  the watchdog round after round. Statuses are untouched — the state
  machine owns them; the sweep only releases dead bindings so fresh
  panes bind clean.

The standalone `maquinista task-scheduler` subcommand keeps the
orchestrator.EnsureAgent stub (row-only, no pty) for debugging alongside a
running bot.

## Mirror (sync)

`pipeline.RunSync` reconciles every 10 s. The bookkeeping is diff-based:
`pending_state` is the desired board column, `last_synced_state` the last
one successfully pushed; a row is due when they differ and
`next_attempt_at` ≤ now.

Mapping (`DerivedStateFor`), task status (+ whether a PR is recorded, +
`metadata.stop_reason`) → canonical column:

| tasks.status | Column |
|---|---|
| `ready`, `claimed` | In Progress |
| `review` | In Review |
| `changes_requested` | Changes Requested |
| `ready_to_merge` with `pr_url` | Ready to Merge |
| `ready_to_merge` without `pr_url` | In Review (MAQ-326: the column promises a mergeable PR — a card saying Ready to Merge with no PR in any repo is exactly the drift the vigia flags; the approval is banked but the artifact does not exist until the drainer stamps `pr_url`, at which point the derived column advances) |
| `pending_approval` | Needs Human |
| `failed` with `metadata.stop_reason=infra` | Backlog (MAQ-466: terminal for the leg, not for the work — the promoter reads Backlog and a fresh intake row can re-run it) |
| `failed` otherwise | Needs Human |
| `done` | Done |
| anything else | (skipped) |

Canonical names are the stored values; the provider maps them to its own
column ids via `TicketProvider.Columns` before pushing (`SetIssueColumn`).

- the board mirror is **purely derived** from `tasks.status` — dispatch
  (below) never writes board state, it only advances task statuses and
  lets the sync loop mirror them. The G8 board reconciler is the one other
  state writer, limited to the two contradiction classes above and always
  announced; it never rewrites a body. The explicit `pending_state` override
  mechanism remains as an escape hatch for future manual interventions;
  nothing in the automated loop writes it
- failed pushes retry with exponential backoff: 15 s base, doubling, 10 min
  cap; `attempts`/`next_attempt_at` carry the state across restarts
- diff-based reconcile is self-healing: a missed tick or an outage
  degrades to backoff, never to a lost transition
- a state name missing from the team (operator renamed a column) backs off
  like any other failure instead of hot-looping
- **PR-link sync (MAQ-10)** — the same tick also runs `SyncIssueLinks`:
  every mapped task whose `pr_url` is set and differs from
  `ticket_issue_map.pr_url_synced` (the last URL successfully written,
  migration 037) gets one `TicketProvider.AddIssueLink` write — for Linear,
  a comment carrying the raw URL. `pr_url_synced` is stamped only after a
  successful push, so ticks are idempotent (exactly one write per URL) and
  a failed push retries on the next tick. Tasks without a PR select
  nothing — no empty-link writes.
- **Hard-reject drain (MAQ-329)** — a writeback the board can never accept
  is not transient: an ARCHIVED Linear card answers "Entity not found:
  Issue" on every mutation while `issue(id:)` still resolves it (readable,
  not writable), so the MAQ-10 retry contract would re-charge the rejection
  every 10 s forever (MAQ-269: one row storming for ~2 days). After a failed
  push, `SyncIssueLinks` asks the provider's optional `IssueArchivalProbe`
  capability (`IssueArchived` → archived / `ErrIssueGone` / probe failure);
  archived or gone cards drain into `ticket_issue_map.pr_url_sync_failed`
  (migration 052) and are never re-selected for that URL — a different
  `pr_url` later still gets a fresh attempt. Probe failures (transport,
  auth) and providers without the capability keep the retry-on-next-tick
  contract unchanged. The board is never unarchived automatically: an
  operator's archive decision wins over a missing comment.

### Board reconciler (G8/MAQ-483)

`pipeline.RunBoardReconciler` runs beside `RunSync` (default 5m cadence)
through the optional `BoardStateSource` provider extension. With the engine
as the only admission writer, the board is a projection of `tasks`; the
reconciler is the cosmetic-hygiene belt for the two contradictions sync
cannot repair on its own. It moves **state only** and announces every move
on the Pipeline topic — it never rewrites the body of a mid-flight card
(the board's §9c law).

- **Ghost In Progress** — a machine-labelled card in `In Progress` with no
  `ticket_issue_map`/`tasks` row (the MAQ-430/431 shape) is moved to
  `Backlog` (or `Needs Human` when the board has no Backlog lane). Parking
  removes the phantom inflight; the engine's admission decides whether the
  card is real work again. Operator/untyped cards are invisible by
  construction (the provider snapshot filters machine labels).
- **Merged but open** — a mapped task with `status='done'` whose card still
  sits in an open lane is moved to `Done` (the post-merge window the
  MAQ-353/354 ambiguity exposed).
- **Evidence, not authority** — every pass records `board_reconcile_runs`
  (board vs DB inflight, ghost/merged findings, moves, failures) and mirrors
  the current counts + rolling 24h ghost metric onto `bridge_heartbeat`.
  Both sides cover the same population: the DB count joins
  `ticket_issue_map` (unmapped engine tasks have no board card) and includes
  `ready`, which derives to `In Progress`; the board count is the machine
  snapshot of active lanes. The DB remains the admission source; the board
  count is only compared. A non-zero divergence keeps an episode anchor
  (`inflight_divergence_since`) and is logged once it ages past 5m; a clean
  pass resets it. `BoardGhostCount24h` is the before/after regression read.

## Review dispatch (EX-03)

`pipeline.RunDispatch` (in `internal/pipeline/dispatch.go`) runs its passes
per tick (default 10 s, same cadence as sync): orphan sweep (MAQ-41),
reviewer spawn, prompt heal, verdict parse + transition, fixer, merger
spawn/verdict/watchdog, freeze watchdog, and merge enqueue. It never talks
to the ticket system — everything below is `tasks`/`agents` bookkeeping,
and the board sees the results only through the sync mirror. Parked
branches are frozen (MAQ-364): the old MAQ-42 periodic heal is gone.

**Entry.** `db.MarkDone` branches: a pipeline task (metadata
`ticket_issue_id`) marked done by its worker goes to `review`, not `done` —
review is part of the done path, not an optional extra. Plain tasks are
unaffected.

**Dirty-tree veto at done (ADR-0031 VG-1).** Both done sinks (`db.MarkDone`
and `scripts/maquinista-done`) evaluate the dirty-tree gate before the
guarded transition and still record the VG-2 telemetry row
`task_context` `kind='shadow_done'` (verdict `clean`, `would_refuse` or
`bypassed`, plus the tracked dirty file list and D2 bypass reason).

- **D1: refuse.** A task with a worktree whose
  `git status --porcelain --untracked-files=no` reports any tracked file
  cannot complete: the guarded UPDATE is skipped, the task stays claimed
  (same round), a `kind='done_refused'` row names the dirty files, and the
  one-shot ADR-0008 nudge (same `agents.turn_end_nudged` + inbox dedup as
  every nudge) tells the agent to commit and retry. The Go transport
  returns the typed refusal over the completion channel; the pane script
  prints the files and exits non-zero. Untracked files are ignored by
  design — they were never part of the PR, so the gate stays sound.
- **D2: silent-success bypass.** If the tree is dirty but the branch
  already carries fresh work — HEAD commit time ≥ episode start, or
  worktree HEAD == the latest recorded `pr_head` — the done is accepted:
  pipeline tasks land in `review` (whose dispatch leg syncs to the PR
  head) and a `kind='verdict'` row records the `silent_success` reason. No
  refusal, no nudge.

Episode start is the task claim, or the newer `fix` context row. D3 and D4
both block at the merge gate (VG-3 + VG-4, below); `maquinista verify replay`
re-runs the pseudo-assertion / assertion-removal patterns over the last N
merged PR diffs (`gh pr list --state merged` + `gh pr diff`), and `maquinista
verify summary` prints the weekly D1 counters, names each `would_refuse` task
with its dirty files, and lists per-hit `file:line` D3/D4 candidates for human
precision review.

**Evasion telemetry (ADR-0031 VG-5).** Every gate interaction writes one
`task_context` `kind='gate_event'` row (JSON `{gate,outcome,sha,attempt}`)
— done clean/refuse/bypass from both done sinks, each merge-gate leg's
pass/reject/error, the routing outcome (`retry` when a rejection re-opens the
task for a fixer, `park` at the round cap, `review` for a VG-4 note), and
explicit VG-4 clears. Events are written at the interaction they describe but
are deliberately best-effort, not transactional with the state transition:
merge-leg pass events follow the already-pure scan, a VG-4 clear is recorded
when it resolves a note or when the merge actually proceeds over the D4 hit,
the routing event (`retry`/`park`/`review`) runs after its transition commits,
and the Go done pass/bypass event runs after the guarded done UPDATE commits
(so a lost claim race or rolled-back transaction records nothing); the pane
done route puts its pass event in the flipped CTE. No daemon and no new
state-machine edge: the counters ride the existing ledger. `maquinista verify
evasion --days N` aggregates them into per-gate outcome counts and the ADR revisit rates — assertion removals, same-gate fixer
retries, and bypasses (VG-1 silent-success + VG-4 clears) — plus a per-task
retry list that names cycling candidates.

**Pre-review compile gate (MAQ-362).** Before the spawn pass, a host gate
proves the review candidate's fetched branch tip compiles, so a red tree
costs no reviewer leg. The review sandbox is read-only and, even with the
MAQ-492 in-guest toolchain, a reviewer's job is the diff; this host gate is
what catches the red tree before spawn. For every candidate (`review`, no
live reviewer) the gate:

- resolves the task branch and pins `origin/<branch>` to a SHA (`Fetch` +
  `RevParse`), then materializes **that SHA** in the merge gate's throwaway
  `--shared` clone tree (`gateTree`) — never the task worktree's dirty or
  stale checkout;
- runs `go build ./...` and then `go vet ./...` per module (`goModuleRoots`,
  same nested-module rule as the merge gate) under `gateEnv`; `GO*` is
  preserved so `GOMODCACHE`/`GOCACHE` stay warm. The merge gate already
  measures ~60–90 s for the build leg alone on this repo with a warm cache;
  vet adds tens of seconds, so a typical pre-review gate is ~1–2 min.
  `preReviewGateTimeout` (10m, `internal/pipeline/pre_review_gate.go`) is
  runaway insurance, and a timeout is reported as infrastructure.
- **green** — records `pre-review gate passed on <sha>` in `task_context`
  and leaves the task in `review`; the same tick's spawn pass dispatches
  the reviewer. The SHA-keyed marker makes a later spawn retry reuse the
  verdict instead of recompiling.
- **deterministic build/vet failure** — transitions `review → ready` with
  the failing command and its first 20 output lines attached as a task
  observation (and the Pipeline notification), so the implementation is
  re-dispatched with the compiler output. `review_rounds` is untouched: a
  red tree never reaches the reviewer and never consumes a review round.
  The `n`th failure (`maxPreReviewGateFailures`, 3) parks
  `pending_approval` instead of cycling.
- **infrastructure failure** (missing toolchain, timeout, fetch/materialize
  error) — parks `pending_approval` with a `needs_human` infra verdict and
  an observation explicitly saying the branch was **not** rejected. It is
  never routed back as `ready`/`changes_requested`, so a broken host
  toolchain cannot be mistaken for broken code.

Per-repo `gate: "none"` (ADR-0016 R-04) skips the pre-review legs exactly
as it skips the merge legs; a non-Go worktree takes the same loud vacuous
pass as the merge gate. The clone is cleaned up on every outcome via
`gateTree`'s cleanup.

**PR hygiene pre-lint (MAQ-363).** Before spawning a reviewer, dispatch
normalizes the PR shape through `prhygiene.go`: the title must carry its
sentence-case `[MAQ-n]` form, and the body must contain `## What?` then
`## Why?` and cite the key. Violations are repaired in place through the
optional `PRHygieneClient` seam (`gh pr view` / `gh pr edit`); no reviewer
round or verdict is involved. The key must be cited in `## Why?` (the
section that anchors the change to the ticket). Transient `gh` reads/writes
are retried with a short bounded backoff before parking. Only an
unrepairable shape (no resolvable issue key, gh read/write failure after
those retries) parks `pending_approval` with a distinct
`pr_hygiene_failure` context row and 🆘 note — a mechanical failure, not a
review verdict. The PR-creation drainer renders the same contract from the
repo's `.github/pull_request_template.md`, so a pipeline-created PR is never
empty or improvised. The reviewer prompt explicitly leaves PR shape out of
scope; it judges the diff, not formatting.

**Spawn pass.** For every pipeline task in `review` with a worktree and no
live reviewer agent:

- **PR-head checkout sync (MAQ-435)**: before any gate or mint, the task
  PR's `headRefOid` is fetched (`GhRunner.PRHeadSHA`), the object is
  verified in the worktree's object store after `git fetch origin`, and the
  checkout is reset (`git reset --hard <sha>`). A leg that cannot be synced
  (gh/git failure, missing object, reset failure) is refused for that tick
  and counted against the bounded retry ledger; it never judges an unknown
  tree. The synced SHA
  is recorded as a per-agent `task_context` row (kind `pr_head`) so the
  verdict comment quotes the exact head that was reviewed. Fixture paths,
  runners without the optional surface, and tasks without a PR keep the
  legacy no-sync path.
- **poisoned-PR heal (MAQ-485)**: before the sync, a `pr_url` whose pull
  number is not positive (`/pull/0`) is treated as no PR and healed by
  adopting the existing PR on the task branch (head first, then ticket
  key) and re-recording its URL. The heal never creates a PR: no adoptable
  PR is a failure for the retry ledger, so the task parks instead of
  spinning. The same rejection applies at every record seam
  (`RecordGuestPRURL`, the guest done envelope, `openPRForTask`).
- **delivery gate (MAQ-364)**: the branch is checked against `origin/main`
  with `git.CheckDelivery` before a reviewer is minted. A branch with zero
  commits or zero changed files is not a reviewable round: the task goes
  back to `ready` (fresh implementation) with a `pipeline: no delivered
  artifact` observation and no review round burned; three empty deliveries
  park it `pending_approval`. Infrastructure git errors are logged and
  fall through to the normal spawn path, never treated as a verdict.
- mints a fresh id `reviewer-<task>[-rN]` (never reuses an id)
- **zero-author guard**: the task's author is the agent that recorded the
  latest `task_context` result; a minted id equal to that author is
  pathological — the task parks in `pending_approval` instead of spawning
  (structural: fresh mints can't collide; the explicit check catches
  identity corruption). A review entered without a usable result row (a
  silent-success retire, manual `MarkReview`, a PR-comment round, or a
  result row whose agent id was nulled with its agent row) falls back to
  the newest history row carrying a worker id, then to no author —
  absence is not an error and never blocks the dispatch.
- **dispatch retry cap (MAQ-297, extended MAQ-485)**: consecutive
  reviewer/fixer dispatch failures — spawn failures, PR-head sync
  refusals, and poisoned-PR heal failures — for one review episode are
  recorded as `dispatch_failure` context rows; at
  `MAQUINISTA_DISPATCH_ATTEMPTS_MAX` (default 6) the task parks
  `pending_approval` with an observation and a park fan-out instead of
  looping the 10 s tick forever. A successful spawn clears the markers;
  the park clears them too so a human requeue gets a fresh budget.
- resolves runner + model from the `pipeline-reviewer` template's frozen
  extras (`default_runner`, `reasoning_class`) — `ResolveExec`: class
  `high` → `MAQUINISTA_PI_MODEL_HIGH`, else `MAQUINISTA_PI_MODEL`, empty
  model = the runner's own chain
- spawns via `ReviewSpawner` (wraps `agentspawn.SpawnFresh`: agents row
  task-bound, soul clone, tmux pane, sidecar), then records the round via
  `dispatchReviewerRound`: a GENUINE dispatch bumps
  `tasks.review_rounds` (autocommit — its presence makes the next tick a
  no-op for the spawn pass; the bump is also the exactly-once guard for
  the MAQ-22 "code review round N starting" one-liner), while a
  first-token-stall respawn (MAQ-324 — the newest reviewer freeze
  observation is `first_token_stall` and no verdict landed after it)
  RE-ISSUES the same round: same prompt key (`review:<task>:<round>`,
  freed by the retire's undriven-prompt drop), no bump, and a
  "re-dispatched — no new round burned" note instead of the claim.
  Either way the round prompt is built (see **Human PR comments**, below
  — deliberately with NO transaction open, so the gh comment fetch never
  holds a DB tx) and written in its own tx (`external_msg_id =
  review:<task>:<round>`). The spawn path UPSERTS the global key so a
  stale prompt row left by a retired leg is repointed at the fresh
  reviewer instead of swallowing its prompt. `agents.spawned_round`
  records the round that leg actually received. A crash between record
  and enqueue heals via the prompt pass
- on a `uq_agents_task_live` spawn failure, runs the **stuck-worker
  self-heal (MAQ-14)**: if the blocking live row is the task's worker —
  implementor or healer, the `CompletionRolesSQL` set (the heal queue's
  rows wedged review forever until MAQ-271's round added the role) —
  whose last outbox activity is older than
  `MAQUINISTA_IMPLEMENTOR_IDLE_AFTER` (default 10m), it is auto-retired
  (`status='dead'`, guarded UPDATE — fires once, which is also the
  exactly-once Pipeline-topic notification dedup) and the reviewer spawns
  next tick. Fresh workers are left alone (silent retry); the same
  heal guards the fixer pass.

**Prompt heal.** A crash between spawn and enqueue leaves a live reviewer
with no prompt; the heal pass re-enqueues it on the next tick. The heal
builds the prompt through the same code as the spawn pass, so it carries
the human-comment section too. The expected key is derived from the
reviewer row's `spawned_round`, not the moving `tasks.review_rounds`: a
reviewer tied to a superseded round is a permanent gap and raises the
stuck alert immediately. A normal missing prompt may be healed at most
three consecutive times; at the cap the pass stops enqueueing and writes
`metadata->'prompt_heal_stuck'` (error log + expected `external_msg_id` +
the inbox ids/key rows actually present). A fresh reviewer (new agent id)
starts with a fresh counter.

**Human PR comments (MAQ-16).** When a round prompt is built, dispatch
fetches the PR's issue comments (`GhRunner.PRComments` — `gh pr view --json
comments` in production) and folds the human ones into the prompt as
verdict INPUT:

- **cutoff** — the start time of the previous round's reviewer agent
  (newest `agents` row with role reviewer, other than the current one;
  `started_at` is the row's creation time). No prior reviewer row (round 1)
  = the PR-open baseline: every human comment counts.
- **filters** — bot authors (all three spellings: `is_bot`, `__typename
  Bot`, `[bot]` login suffix — plus the configured pipeline bot login,
  MAQ-323), the pipeline's own comments — the MAQ-16
  `[review round N]` verdicts and the MAQ-25 pickup markers
  (`isOwnPRComment`, defense-in-depth since MAQ-323: the author is primary
  now, the marker still guards pre-cutover or token-unset posts), blank
  bodies, and everything at/before the cutoff.
- **framing** — the section is rendered explicitly as INPUT ONLY (never
  approve/request_changes verbs; the verb surface stays MAQ-11's
  Telegram/Linear/comments path). Oversized bodies are trimmed per comment
  (1000 chars) and the section as a whole (4000 chars) keeps the newest
  comments.
- **degradation** — no `GhRunner` wired, no `pr_url`, or any gh failure →
  the prompt ships without the section; nothing else changes.

**Repo review criteria (MAQ-35).** A repo may carry `MAQUINISTA.md` at its
root — per-repository review criteria the reviewer must honor. Both prompt
builders (spawn + heal share `buildReviewPrompt`) load it from the task
worktree — the reviewer's repo root (`reviewcriteria.go`) — when present,
and inject it as a BINDING section placed before the human-comments input:
binding means the criteria constrain the verdict (unlike the comments,
which are input only), and a criterion demanding human approval escalates
(`request_changes` / `needs_human`) unless an explicit human approval is
visible in the PR comments. Loading is best-effort: no file (the common
case), no worktree, an unreadable file, or an oversized one (capped at
4000 chars with a truncation marker) ships the prompt without or with a
degraded section — criteria never block a round. The reviewed branch's own
copy governs the round (a branch proposing new criteria is reviewed
against its own proposal); a branch weakening or deleting its own copy is
visible in the diff it ships, and the diff still decides the round (PR
shape is handled by the MAQ-363 pre-lint). This repo's seeded `MAQUINISTA.md`: any change touching
`DOMAIN.md` or `ARCH.md` requires human review/approval — the reviewer
must not approve such a PR on its own.

**Terminal-action contract (MAQ-36).** The round prompt's closing paragraph
makes verdict DELIVERY the round's terminal action: the state machine parses
nothing but the final `VERDICT:` line of the reviewer's reply (that line
becomes the round's verdict comment on the PR), so a complete findings
write-up that never ends with the verdict line does not finish the round —
the watchdog retires it as frozen and a fresh round re-runs. The paragraph
ends with the verdict vocabulary line (`VERDICT: approve |
VERDICT: request_changes | VERDICT: needs_human`) and nothing after it.
Both prompt paths share `reviewPromptBody`, so spawn and heal carry the
contract on every round.

**Salvaged findings on watchdog respawn (MAQ-36).** A reviewer freeze
usually kills delivery, not review: the write-up is already in the outbox
while the verdict never landed. So the watchdog's reviewer arm captures the
frozen reviewer's write-up BEFORE the retire — the newest `agent_outbox`
text row long enough to be a findings list (≥ 200 chars, tail-capped at
6000) — and records it in the same retire tx as a `task_context` row of
kind `salvage`. The respawned round's prompt (`buildReviewPrompt`) then
renders that row as a verify-and-deliver section: the predecessor completed
its review but failed to deliver, so this round verifies the findings
against the diff and posts the verdict instead of re-reviewing from
scratch. The salvage goes stale once any verdict row lands after it (its
round ended) and stops rendering; a frozen reviewer with no writeup-length
row inserts nothing and the respawn falls back to today's full re-review.
All of it is best-effort: capture or lookup failures log and degrade to the
plain round.

**Spawn pickup markers (MAQ-25).** At spawn time — before the agent does
any work — dispatch posts a one-line pickup comment on the task's open PR
(`postPickupComment`, the MAQ-16 `PRComments`+`PRPostComment` transport),
so the PR page reads as a timeline while a round is mid-flight:

- reviewer round N (in the spawn pass, after the round bump): `🔁 [MAQ-n]
  review round N started`
- fixer episode (in the fixer pass, after the fix row): `🔧 [MAQ-n] fixer
  round N picked this up - <first finding line>` — the reason is distilled
  from the reviewer's findings (`fixPickupReason`: first non-blank,
  non-`VERDICT:` line, capped at 120 chars; fallback "addressing review
  findings"). A MAQ-30 comment-triggered round posts the same line with
  the triggering comment as the reason (`commentPickupReason`)
- merge leg (in `ProcessMergeGH`, after the human-gate/status/merger-episode
  guards pass): `🚀 [MAQ-n] merge gate running`

The `[MAQ-n]` tag is the task's Linear issue key (`ticket_issue_map
.issue_key`, title-prefix fallback; keyless tasks ship without it). Exactly
one comment per spawn: a round-scoped needle scan of the PR's existing
comments (`reviewPickupNeedle` / `fixerPickupNeedle` / `mergePickupNeedle`)
dedups reposts; every failure — no PR, gh outage — only logs and never
blocks or fails the spawn/record path. The same emoji+fragment markers
(`pickupMarkers`, via `isOwnPRComment`) identify the pipeline's own
comments for the MAQ-16 human-comment feed and the MAQ-30 reround guard as
defense-in-depth — MAQ-323 makes the author primary (machine comments post
through the bot identity), and the needles cover posts made before the
cutover or with the token unset (MAQ-319). The MAQ-34 park fan-out card
ships its own needle (`parkCardNeedle`, the fixed "This task is parked
pending human review" sentence): on a deployment whose gh token is the
owner's PAT the card posts under a human-voiced login, and without the
needle it re-opened the very round it reported (live-found on MAQ-304's
review round 1 — parked → card → comment fixer → re-parked → card…).

**Verdict pass.** Scans each live reviewer's newest outbox rows for the
contract verdict line (`ParseVerdict`, line-anchored, exact three-value
vocabulary). The first well-formed line wins; a malformed `VERDICT:`-ish
line is logged loudly and never transitions. On a verdict:

- **PR verdict comment (MAQ-16)** — BEFORE the guarded transition, dispatch
  posts one `[review round N]` comment on the PR (`GhRunner.PRPostComment`):
  marker + the verdict line + the reviewer's findings tail — the PR page is
  self-describing. Since MAQ-435 the header also quotes the PR head SHA the
  leg was synced to (`(head <sha>)`), so a verdict names the exact commit it
  judged. Posting runs first so a crash between post and
  transition heals on the next tick (verdict re-parsed; the round marker
  dedups the repost — exactly one comment per round across
  requeue/prompt-heal paths), whereas the other order would lose the
  comment (the transition retires the reviewer). Everything is best-effort:
  no `pr_url`, a gh outage, or an unreadable findings tail logs and falls
  through — the verdict transition is never blocked.
- task transition: `approve` → `ready_to_merge`,
  `request_changes` → `changes_requested`, `needs_human` →
  `pending_approval` (guarded on the task still being in `review` — a raced
  row is left untouched). **Round cap (EX-04):** the transition is decided
  atomically inside the guarded UPDATE — a `request_changes` landing when
  `review_rounds` has already reached
  `MAQUINISTA_REVIEW_ROUNDS_MAX` (default 3) parks the task in
  `pending_approval` instead, with the verdict row noting the cap.
- verdict recorded in `task_context` (kind `verdict`)
- reviewer retired (`agents.status = 'dead'`) — frees the one-live-slot
  per task (`uq_agents_task_live`) for the next round's mint — and its
  tmux window is killed (best-effort)

**Fixer pass (EX-04).** A pipeline task parked in `changes_requested` with a
worktree and a `request_changes` verdict row is re-claimed by a fresh fixer
session in the SAME worktree/PR:

- **PR-head checkout sync (MAQ-435)**: the same pre-spawn sync runs before
  the delivery gate/fixer mint, so a fixer continues from the pushed PR
  head rather than a stale local generation. A sync failure refuses the
  episode for the tick, counted by the same bounded retry ledger as the
  reviewer arm; the SHA is recorded for the
  leg's prompt/comment attribution. A poisoned `/pull/0` row is healed by
  adopting the branch PR first (MAQ-485), never retried unbounded.
- **delivery gate (MAQ-365)**: before a fixer is minted, the branch is
  checked against `origin/main` with `git.CheckDelivery`. A branch with
  zero commits or zero changed files has nothing for the fixer to resolve:
  the task goes back to `ready` (fresh implementation) with a `pipeline:
  no delivered artifact` observation, sharing the same re-dispatch
  ledger/cap as the approval and review arms; the cap parks it
  `pending_approval`. Infrastructure git errors are logged and fall
  through to the normal spawn path, never treated as a verdict.
- mints `fixer-<task>[-rN]` (role `fixer`), resolves exec from the
  `pipeline-fixer` template's frozen extras (class `standard` →
  `MAQUINISTA_PI_MODEL`), spawns via the same `ReviewSpawner`
- the episode is keyed by `review_rounds` (frozen while parked — it only
  bumps at the next reviewer spawn); a `task_context` fix row
  (content `round <N>`) commits FIRST and stops re-spawning for the episode;
  that marker is also the exactly-once guard for the MAQ-22
  "fixer round N started" one-liner (rendered task-stamped, MAQ-37: links
  + reply key ride along)
- **the episode claims the task (MAQ-41)**: `tasks.claimed_by` is set to
  the fixer (guarded on `status='changes_requested'`), because the
  completion route (`scripts/maquinista-done`) only advances a task whose
  `claimed_by` matches the finishing agent. A `changes_requested` task
  carries no live worker claim (the implementor's was released at its own
  done, or went stale through a park — the MAQ-37 PR #44 incident had the
  dead implementor's claim still on the row), so without the claim the
  fixer's done flipped only the agent row and the episode wedged with its
  fix row consumed. `done` clears the claim again (`claimed_by=NULL`) as
  the done path always does. The comment-triggered reround arm claims the
  same way, inside its episode tx (after the pending_approval unpark)
- the fix prompt (`external_msg_id = fix:<task>:<round>` dedup) embeds the
  reviewer's newest message tail (≤6000 chars — the soul contract puts the
  numbered findings at the top of the final reply); a prompt miss heals on
  the next tick (same shape as the reviewer prompt heal)
- **no zero-author guard by design** — a fixer continuing the previous
  fixer's work is the point; the round N+1 reviewer is always a fresh mint
- **loop closure needs no new transition code**: the fixer ends with
  `maquinista-done` — which matches because the episode claimed the task
  (MAQ-41, above) — done-path branch → `review` → the reviewer spawn pass
  mints a fresh reviewer and bumps the round

**Completion-verb reachability (MAQ-94).** The completion route is a real
script — `scripts/maquinista-done` inside the task's repo-checkout
worktree — and the 06/12 fixer stall (task e4202261, PR #83) was that
script resolving to NOTHING in the agent's shell: the verb came out as
message text twice and the round waited ~15 min for a nudge + a human.
Two independent legs fix it, the verb protocol untouched (ADR-0008):

- **Spawn-side (authoritative):** `agentspawn.ResolveRunnerCmd` puts the
  pane cwd's `scripts/` dir on PATH (with `MAQUINISTA_SCRIPTS_DIR` as the
  deployment-wide fallback the bot leg already injects) and exports
  `MAQUINISTA_DONE` as the explicit absolute pointer when
  `<cwd>/scripts/maquinista-done` exists — so every pipeline role
  (implementor, reviewer, fixer, merger) can run the verb from its FIRST
  shell. `$PATH` in the env value is safe: `tmux.NewWindow` expands env
  values against the daemon environment before exporting them into the pane.
- **Prompt-side (belt):** every prompt that names the verb — the fix
  briefing (`fixerPromptBody`), the comment-reround briefing
  (`commentRoundFixPromptBody`), and the shared completion nudge
  (`pipeline.NudgePrompt`, both legs) — resolves the ABSOLUTE path from the
  task's worktree (`pipeline.TaskDoneScript`, existence-checked) and names
  that; when the worktree is empty or carries no script (foreign repos,
  ADR-0016), the bare command name is the honest fallback. The reviewer
  nudge is untouched: the VERDICT line is not a script, no path belongs
  there.

Regression tests pin both legs (`internal/agentspawn`,
`internal/pipeline/verb_test.go`).

**Orphan sweep (MAQ-41).** The dispatch tick's first pass reconciles live
(`status <> 'dead'`) pipeline-role rows (`implementor`/`healer`/`reviewer`/
`fixer`/`merger`) whose `task_id` went NULL — the completion route releases agents
worker-pool style (`task_id=NULL, status='idle'`), and a NULL binding makes
the row invisible to every completion leg (they all JOIN
`tasks ON agents.task_id`), so the turn's end can never be processed (the
MAQ-37 wedge). Each row gets exactly one disposition, never silence:

- id parses as the pipeline mint shape `<role>-<task>[-rN]` and the task
  exists:
  - mid-flight rows (`running`/`working`): the binding is BACKFILLED (one
    🩹 observation + notification; guarded against stealing the task's
    unique-live slot from another live row — on conflict the orphan is
    retired instead), so the verdict/fixer/watchdog legs resume processing
    it, still bounded by the freeze watchdog;
  - post-turn rows (`idle`/`stopped`): binding restored for the record AND
    row retired dead in one statement (a live row with a binding would
    hold the task's unique-live slot forever). If the shape says the
    completion was never processed — a fixer whose task still sits
    `changes_requested` with the current round's fix row — the episode is
    RE-ARMED in the same breath (the frozen-fixer arm's transition: fix
    row released, undriven prompts dropped, one 🆘) so the next fixer pass
    mints a fresh fixer instead of the task wedging behind a consumed
    episode. Every other post-turn case (the task advanced) is a benign
    remnant: retire + log, no alert noise.
- anything else (no parseable task id, or the task row is gone): retired
  dead with exactly one 🆘 on the Pipeline topic.

Exactly-once rides the guarded-retire pattern (the single winner of the
status→dead UPDATE notifies); a backfill is its own dedup
(`task_id IS NULL` guard). `agentspawn.SpawnFresh` is the upstream guard:
pipeline-role spawns with an empty TaskID are refused outright, and a
pre-existing NULL-task_id row that the `ON CONFLICT DO NOTHING` would
silently keep is explicitly repaired and logged.

**Watchdog (freeze detection, MAQ-31).** The liveness signal is
`agent_outbox` freshness — the ground-truth activity stream (§3) — with a
second veto channel: a live pipeline agent (reviewer in `review`, fixer in
`changes_requested`, merger in `ready_to_merge`) is **frozen** when it has
no outbox row AND no transcript growth (`agents.last_transcript_at`,
MAQ-9 — a healthy agent mid-command streams tool events, not outbox text)
for `MAQUINISTA_WATCHDOG_IDLE` (default 30m), past the newborn grace
`MAQUINISTA_WATCHDOG_SPAWN` (default 10m — prompt delivery races pi cold
boot, so younger agents are untouchable). Pane existence and
`agents.last_seen` are explicitly NOT signals: on the 06/10 night two
agents (an implementor pre-PR, a reviewer mid-review) sat `running` for
60+ min with live panes and zero outbox rows while the old watchdog — whose
newborn exemption was the full 2h stall bound, and which had no arm for
implementors at all — never fired. On freeze the row is retired (the
guarded UPDATE is the exactly-once 🆘 dedup; the retired agent's undriven
task prompts are dropped so episode dedup keys free up), the pane is
killed, and the work re-dispatches per role: reviewer → fresh `-rN`
reviewer IN-ROUND (task stays `review`; the spawn pass mints), fixer →
either a straight-to-review transition or an episode re-arm (see MAQ-92
below), implementor → claim requeued to `ready` by the
stale-claim reaper (the task scheduler runs the same freeze predicate
every wake — `taskscheduler.RetireFrozenClaims`). Every auto-retire
notifies; silence is never a heal.

**Fixer churn guard (MAQ-92).** A fixer that pushed commits and then ended
its turn without `maquinista-done` used to be re-armed onto the same
findings forever: the fix row was released for free, the round counter never
advanced, and the request_changes round cap could never fire (PR #77 /
task 02d72630: r6→r7→r8 with zero new commits and untouched budget). The
watchdog now asks whether the branch moved during the episode. The
`fix_base` task_context row records the round's starting local HEAD and
remote tip at the first fixer spawn; comparison covers both host-worktree
and guest-relay pushes (legacy episodes without a baseline fall back to
commit time vs the fix-row timestamp). If commits landed, the retire tx
flips `changes_requested → review` (the MarkDone done-path shape) and the
next reviewer judges the push — no new fix round, no budget burn. The same
check runs on the turn-end signal before the one-shot nudge, so a pushed
fix is re-reviewed within one tick instead of waiting out the freeze bound.
If no commit landed, the retire carries `silent_success_no_work` and DOES
spend the respawn budget; past `MAQUINISTA_WATCHDOG_RESPAWN_CAP` the task
parks `pending_approval` with the standard park fan-out + operator card,
so a commit-less churn loop has a terminal state. MAQ-54's role-contract
split still applies below the cap: a standard episode releases the fix row
for `fixerPass`, a superseded comment-reround episode requeues to ready.

**Turn-end completion contract (ADR-0008).** The watchdog is a BACKSTOP,
not the completion detector. The monitor records a sticky turn-end signal
(`agents.last_turn_end_at`) whenever a transcript batch closes on an
assistant message with no pending tool call — but never when the raw
transcript tail is a terminal error run (MAQ-447: error entries carry empty
content and are dropped by the parser, so the batch could trail older text
while the runner actually stopped on an error; that false close nudged a
dead session and re-armed the round as a silent success). The pipeline consumes it
through the missing state machine edge — `turn-end-no-done → nudge → done
| retire(silent_success)` (the 08/10 r8 incident: work done, PR clean, no
done verb — 30m of dead latency, the last respawn slot burned, and a
false needs-human park):

- **One-shot completion nudge.** On turn-end-without-done the owning leg
  (`taskscheduler.NudgeTurnEndedClaims` for the implementor phase,
  `pipeline.nudgePass` for reviewer/fixer rounds) sends exactly ONE nudge
  per round — "your turn ended; finish with `maquinista-done`" (reviewers:
  deliver the `VERDICT:` line). Exactly-once is two independent guards:
  the guarded UPDATE (`agents.turn_end_nudged`, single-winner — the same
  pattern as the retire's status flip) and the `agent_inbox` dedup key
  `nudge:<task>:<agent>` (agent rows are per-round mints, so the key is
  round-scoped). The nudge never completes on the agent's behalf;
  `maquinista-done` / the verdict line remain the only accepted
  completion verbs. Nudge candidates EXCLUDE frozen agents — a wake sees
  a nudge (fresh turn end) or a retire (silence past the bound), never a
  wasted prompt into a corpse; a nudge lost to a concurrent retire
  degrades to today's behavior, never to a double fire. A FIXER turn end
  whose branch moved is not nudged at all: it is retired and sent straight
  to review (MAQ-92, see the fixer churn guard above).
- **Cause-aware freeze ledger.** Every freeze observation row
  (`task_context.cause`) classifies WHY the agent froze, from the
  signals' ordering (`pipeline.FreezeCauseOf`): `silent_success` — the
  last observable event was a clean turn end (turn end at/after the last
  transcript growth) — vs `true_freeze` — transcript growth after the
  last turn end (a later turn started and died mid-way) or no turn end
  ever. `silent_success` retires WITHOUT burning respawn budget:
  `CountFreezeRetires` counts `true_freeze` rows plus a fixer's
  commit-less `silent_success_no_work` rows (MAQ-92 churn guard); real
  `silent_success` and `first_token_stall` rows stay free. For the
  implementor phase, when the artifacts allow (PR `pr_state='open'`,
  branch clean and current with base — `git.BranchUpToDate` — and the
  task ticket-mapped), the retire tx flips the task straight to `review`
  (the MarkDone done-path shape); otherwise the same wake's reaper
  requeues to `ready` — either way no respawn is spent and a board full
  of finished work can no longer park itself needs-human. `true_freeze`
  keeps MAQ-31's behavior exactly: budget burns, past the cap the task
  parks. Reviewer silent successes respawn in-round for free, and a fixer
  silent success with new commits transitions straight to review (salvage
  still applies — a turn-ended reviewer very likely wrote its findings).
  A fixer with NO new commit pays the churn budget. Below the cap the
  fixer re-arm is a state transition, never just a log line: an episode
  the fixer pass can
  re-derive (newest verdict `request_changes`) releases its fix row for
  the next fixerPass; a superseded episode (comment-reround from a park —
  no `request_changes` verdict behind it) requeues the task to `ready`
  with the claim released, so the scheduler re-derives the leg instead of
  the task wedging unclaimed. A fixer silent success WITH new commits is
  the third arm: it transitions straight to review and never re-arms the
  same findings (MAQ-92). Mergers are out of scope: the money path
  keeps its needs-human park (unclassified cause).
- **First-token stall class (MAQ-324/MAQ-343/MAQ-361/MAQ-374).** Within
  the true freezes there is a finer split, decided at the retire site by
  `AgentStalledBeforeFirstToken`: it trusts the sidecar's explicit
  `first_token_stall` observation (no outbox row, no transcript advance
  after that observation) so pre-drive transcript noise (boot banner,
  prompt echo) cannot misclassify a never-started leg as `true_freeze`;
  with no sidecar observation it falls back to `AgentProducedOutput` (≥1
  outbox row ever, or transcript growth during the row's life). A sidecar
  give-up observation (`FirstTokenStallGiveUpClause`) is terminal even if
  a late token/outbox row arrives afterwards: `FirstTokenStallGaveUp`
  keeps that abandoned leg in the stall class, and `verdictPass` retires
  it BEFORE applying any late verdict. The late `request_changes` is
  therefore never recorded and the round cap cannot park the task on
  abandoned output (MAQ-374). Its retire carries cause
  `first_token_stall`, and the stall policy is:
  - **Budget & infra stop (MAQ-361):** stall rows do NOT count against
    `CountFreezeRetires` (`true_freeze` remains the only budget-burning
    class), but they have their own per-round infrastructure retry cap
    (`CountStallRetries` + `MAQUINISTA_WATCHDOG_RESPAWN_CAP`). Below the
    cap the task requeues / re-issues its round for a fresh leg; at the cap
    it stops with status `failed` + metadata `stop_reason=infra` and an
    explicit infra verdict note — never `pending_approval` / Needs Human.
    The board mirror parks that stop in Backlog, not the human gate (MAQ-466).
  - **Review rounds:** a reviewer respawn whose predecessor was a stall
    RE-ISSUES the same round (`dispatchReviewerRound` →
    `reviewerStallReuseRound`: newest reviewer-freeze observation is a
    stall AND no verdict landed after it → re-enqueue the round prompt on
    the same `review:<task>:<round>` key, no bump). Rounds measure
    reviewer iteration, not infra retries — before MAQ-324 a leg that
    hung pre-first-token burned a round per respawn AND reset the
    round-scoped freeze budget (the bump moved the prefix), which is how
    MAQ-318 parked with zero work done. A freeze AFTER output
    (`true_freeze`) still means a genuine new round: there was review
    work to lose. The reuse un-pins once a verdict lands after the stall
    (the round completed; the next review entry is real).
  - **Observability & parked diagnosis (MAQ-361):** the sidecar's give-up
    path files the stall events (task_context observations, one Pipeline
    note, one deduped `first_token_stall` operator card); every guarded
    retire resolves the retired leg's open card (a dead leg cannot produce
    its first token), and the watch itself resolves on recovery. Every
    parked-card diagnosis (doctor task card + park fan-out) names the
    VERDICT that parked the task or explicitly says no VERDICT landed.
  - **Drive-time sibling (MAQ-342):** a prompt that never leaves the input
    box is not a model stall — the sidecar files cause `prompt_parked` as
    soon as the clean Enter retries are exhausted, so the inbox row owns
    the retry instead of the freeze watchdog. The first-token watch still
    covers the case where the box clears but the transcript never grows.
- **Bounds unchanged.** 30m idle / 10m spawn grace / respawn cap 3 — the
  watchdog stops being the primary completion detector and becomes the
  crash/hang safety net it should have been. Rows written before the
  cause column carry NULL and stop counting against budgets: a
  deploy-time reset per task+round, bounded and harmless.

**Retire hygiene (MAQ-38/MAQ-521).** Every guarded retire (all roles) also
clears the row's canonical `agents.instance_ref` and its tmux-specific
`agents.tmux_window` binding: tmux window ids (@N) restart with
the tmux server, so a corpse holding @N is a collision timebomb — the
next pane to draw that id would share it with a dead row, and every
window-scoped consumer (monitor outbox attribution, transcript-liveness
touches, freeze-arm pane kills) resolves through that binding. The
implementor arm's retire LEDGER note (task_context observation) states
whether a tmux pane existed for the retired id (name-based probe — panes
are created `-n <agentID>` and agent ids are never reused, so id-based
lookups cannot answer this across restarts): "no" means the round never
had a pane (a spawn failure wearing a freeze costume — different
remediation), "yes" during an apparent freeze is the stale-id starvation
signature. MAQ-37 keeps that machine block in the ledger; the 🆘 carries
prose and only surfaces the pane when it contradicts the freeze ("went
silent … even though its terminal pane was still open"). That
distinction is what turned the 07/10 false-freeze churn (post-crash
window-id reuse routed whole rounds' outbox rows under stale pre-crash
ids while the live rows starved both freshness channels) from an
undiagnosable loop into a one-glance diagnosis in the 🆘. Window→agent
resolution itself (`monitor.resolveAgentFromWindow`) is deterministic and
live-preferring: exact id, then live status, then newest row — a collision
never again feeds a corpse.

The merger freeze still parks
needs-human (the money path keeps a human gate). A **restart-cohort sweep**
(`taskscheduler.HealRestartCohort`) runs once per boot — deferred by the
scheduler to its first wake past a small grace (3× the monitor poll
interval), because the monitor's first poll only lands ~one interval after
`go mon.Run` and the boot-relative veto is meaningless before it: a sweep
at +0s would find every pre-boot row silent and kill live mid-turn panes
on sight. Live task rows whose `last_seen` predates the boot (crash
restart — a graceful stop deletes task agents outright) and that never
signaled post-boot — no outbox row ever AND no transcript growth since
the boot — are healed on that first sweep instead of waiting for a human
to notice a stalled board. The boot-relative transcript veto keeps the
sweep honest about panes that SURVIVED the crash: one that is mid-turn
re-binds and streams tool events (never outbox text) moments after start,
and growth since the boot is liveness — not a ghost. Rows younger than
the spawn grace are left to the continuous arm (the 04/10 lesson: never
murder a newborn on sight). The malformed-verdict case is still left to
the watchdog: the parser never guesses, the freeze bound is the backstop.
The reviewer arm additionally salvages its victim's undelivered write-up
(see **Salvaged findings on watchdog respawn**, above) so the respawned
round verifies + delivers instead of re-reviewing from scratch.

- **Infra-error class (MAQ-357/MAQ-427/MAQ-447).** The monitor writes a
  fresh error observation while the leg is still alive (assistant
  `stopReason=error` turns with zero tokens; three consecutive for the
  retrying connection class, a single entry for other terminal errors). The
  connection class
  is `cause=egress_loss`; every other terminal error — 429 quota/rate limit,
  provider rejection, empty response — is `cause=llm_error` (MAQ-447).
  `egressPass` runs after the verdict passes and turns either signal into a
  leg transition immediately, instead of waiting out the freeze bound:
  - the first error in an episode retires the leg and re-drives it on the
    same round/episode (reviewer re-issues the round, fixer re-arms the fix
    row, implementor/healer requeues the claim, merger re-arms the merge
    episode). The merger retire also releases the task's `merger_locks` row
    in the same tx, so the fresh leg can acquire it on the next dispatch
    tick instead of waiting out `MAQUINISTA_MERGER_LOCK_STALE`. Infra-error
    retires never spend the true-freeze respawn budget, and egress + general
    LLM errors share one re-drive budget so alternating classes cannot chain
    fresh legs forever. Reviewer/fixer/merger default to `EgressRetryCap`
    (one re-drive); the implementor/healer arm defaults to
    `ImplementorEgressRetryCap` (five) and requeues behind the same
    exponential `spawn_failures`/`spawn_backoff_until` ladder as a failed
    spawn (MAQ-466 — admission/VM outages must not strand a card after two
    legs). Both defaults are overridden by `MAQUINISTA_INFRA_REDRIVE_CAP`
    (floor 1, MAQ-489), so a prolonged provider/network flap can be ridden
    out without a code change; an absent or malformed value preserves the
    role defaults.
  - when that episode budget is exhausted the task stops as an explicit
    infrastructure failure: status `failed`, metadata `stop_reason=infra` /
    `infra_cause=<cause>`, and a verdict row that names the error class and
    says no VERDICT landed. The merger arm also consumes its episode marker
    and fails the pending `merge_queue` entry (and drops the lock) so a
    terminal stop leaves nothing to re-spawn or churn. This is deliberately
    distinct from the round-cap `request_changes` park — an error-frozen
    reviewer never read the diff, so no review verdict may be fabricated.
    The sync loop mirrors this stop to **Backlog** (never Needs Human, never
    the stale In Progress the old skip left behind) and, in the same push,
    repairs the card priority (MAQ-489): the live priority is preserved,
    work with a pushed branch/PR is floored at p2, and a p0/no-priority
    card is moved to the p3 idle-fill shelf (never left at p0, which no
    admission lane reads). The priority write precedes the column move and
    a failure backs off the whole transition, so the card cannot strand in
    Backlog at p0. The dispatch tick's
    `recoverInfraFailedPass` also re-arms a failed implementor infra stop
    once (metadata `infra_recovered_at` + an `infra_recovery` ledger
    checkpoint, so the old retry budget — egress, general LLM, first-token
    stall AND true-freeze respawn counters — cannot immediately fail the
    fresh leg). It skips a card whose `ticket_issue_map` no longer points at
    the failed task (a fresh intake row owns it) or whose last synced column
    is Done, so an already-reclaimed card cannot be resurrected alongside
    its replacement in the shared issue worktree. Later failures follow the
    terminal Backlog path.
  The signal is fresh-gated (5m) so a stale observation cannot retire a leg
  that recovered while the daemon was down. The nudge legs also exclude a
  fresh infra-error observation: a dead session must not receive a
  completion prompt.

**Respawn cap (MAQ-31, round-2 review).** The in-round re-dispatch is a
loop, and a systemic silent-worker outage would spin it forever —
freeze→respawn→freeze every ~31m, one 🆘 per cycle. So each episode has a
respawn budget: `MAQUINISTA_WATCHDOG_RESPAWN_CAP` (default 3)
`true_freeze` retires per task+round for the reviewer/fixer arms, per task
for the implementor arm — plus, since MAQ-92, a fixer's commit-less
`silent_success_no_work` retires — the `watchdog:` observation rows each
guarded retire writes are the ledger. `first_token_stall` retires never
spend this true-freeze budget (MAQ-343), but they are bounded separately
per round (MAQ-361): past the cap the task stops as an explicit infra
failure (`failed` + `stop_reason=infra`, never Needs Human).
Once the true-freeze budget is spent, the next freeze parks the task needs-human in
the same retire tx (guarded `pending_approval` transition + verdict row,
exactly once with the 🆘; the fixer's episode is released too, so a human
flip back re-arms clean). At the default bounds that spans ~2h — the old
stall watchdog's accidental circuit-breaker window, now deliberate.

**Dispatch-liveness belt (MAQ-54).** Every retire/verdict transition ends
at a spawn leg owned by another pass — fixerPass mints fixers,
dispatchPass mints reviewers, the task scheduler claims `ready` rows — and
a spawn leg that silently fails (a worktree that evaporated between
transitions, a candidate query that stopped matching the task's shape, a
dead scheduler) strands the task in a state that EXPECTS a next agent row,
with no live agent and nothing spawning, forever. `dispatchLivenessPass`
(`liveness.go`, runs every dispatch tick after the watchdog) is the alarm
for exactly that: a pipeline task sitting in `ready`/`claimed`/`review`/
`changes_requested` with NO live agent row and no spawn attempt since the
last piece of leg activity (anchor = newest of last agent-row start, last
non-marker `task_context` write, task creation, and — for an owner-addressed
row — the recorded A2A delegation delivery's enqueue/claim/process time,
resolved by `metadata->>'delegation_msg_id'` with the derived
`delegate:<task>:<owner>` fallback), past the spawn grace (`MAQUINISTA_WATCHDOG_SPAWN` — the same window a newborn
may legitimately take to boot), fires ONE needs-human note on the Pipeline
topic. Exactly-once per drop episode rides the claimParkFanout anchor-and-marker
pattern: the single-statement claim inserts a `liveness` marker only when no
newer marker exists, and any fresh activity re-arms the alarm for the NEXT drop.
Notify-only by design — the auto-recovery is the transitions' job (MAQ-54
made the silent-success re-arm one); the belt exists so a dropped dispatch
is loud, not so it becomes a second dispatcher. `ready_to_merge` and the
terminal/parked states are excluded: waiting for the approve verb there is
the designed resting state. A `ready` row with a durable `owner_agent_id` is
NOT excluded: its hand-off is keyed on the recorded delegation delivery, so a
specialist that never consumed the A2A message (or died after consuming it
without claiming the task) still fires the belt (MAQ-449).

## State machine first (recovery flows through transitions)

The pipeline is a state machine: builder/fixer → independent review →
rebaser/merger (merge queue + gates). Every automated rejection — review
`request_changes`, a red gate leg, a rebase conflict — is handled by a
STATE TRANSITION that hands the task to the next role (fixer, reviewer,
merger), each with its own round cap and a final escape to
`pending_approval` (needs human). Do NOT handle new failure modes by
covering the instance manually: no shell SQL pokes, no hand-built queue
rows, no hand-merges. If a case has no transition, ADD the transition
(with its cap and escape) — exactly like `parkGateFailure` routes gate
failures back to the fixer and parks only at `maxGateFixRounds`.
Corollary: automated steps must not inherit ambient runtime config (see
`gateEnv`) — a step that behaves differently from a developer shell or
CI gates nothing.

The human side of the same rule: releasing a parked task is a VERB, not a
shell UPDATE. `maquinista requeue <task-id>` (`db.RequeueTask`, MAQ-40) is
the sanctioned `pending_approval → ready` transition, and MAQ-364 gives the
same node an explicit approve spelling (`approve --reround`); `approve
--head` is the other exit (`pending_approval → ready_to_merge`), while
`reject` stays terminal. Requeue re-enters the machine at
the normal `ready` node with worktree/branch/metadata untouched, so the
next implementor round updates the same PR instead of spawning a
duplicate; it releases stale claim fields (the reaper's requeue
semantics) and stamps a task_context observation naming the `--by` actor
(manual-ops traceability; `created_at` carries the when), plus a courtesy
one-liner on the Pipeline topic. A non-`pending_approval` task is a hard
error — the guarded UPDATE's rowcount is the exactly-once guard.

A task parked by a REFUSED claim is the case that rule alone could not
release: it has no worktree, so flipping it to `ready` re-entered the claim
with nothing to spawn and the scheduler parked it again (ready → refused →
`pending_approval` → ready …), leaving a hand-written UPDATE as the only
exit. `RequeueParkedClaim` closes it as a transition rather than a
workaround: from `pending_approval` with a NULL (or empty) `worktree_path`
it re-reads `MAQUINISTA_REPOS` (fresh, per attempt — a cached copy would
re-report the failure it was called to fix), resolves the `repo:<slug>` and
`issue_key` the claim recorded in `metadata` (`issue_key` falls back to the
`[KEY]` title prefix for rows that predate the field), provisions the
sibling worktree, and only then flips to `ready` with `worktree_path` set
**in the same UPDATE** (`db.RequeueTaskProvisioned`, guarded on
`pending_approval AND (worktree_path IS NULL OR worktree_path = '')`,
rowcount = exactly once) — so the scheduler can never observe the
ready-without-worktree state.
Every failure leaves the task parked and names what is still missing
(unknown slug, invalid registry, unprovisionable repo); a park with no repo
evidence is refused rather than guessed into the deployment repo. Tasks that
already own a worktree take the plain verb, unchanged.

## Env contract

| Variable | Meaning | Default |
|---|---|---|
| `MAQUINISTA_TICKETS_PROVIDER` | provider name for `pipeline.NewProvider` | `linear` |
| `MAQUINISTA_TICKETS_API_KEY` | ticket-system API key | required to enable |
| `MAQUINISTA_TICKETS_TEAM_ID` | team/board id intake polls | required to enable |
| `MAQUINISTA_TICKETS_PROJECT` | project_id stamped on claimed tasks | falls back to `MAQUINISTA_PROJECT` |
| `MAQUINISTA_TICKETS_REPO` | repo root the bridge provisions sibling worktrees from (MAQ-13); also the deployment repo default when a ticket carries no `repo:` label | the orchestrator cwd's git root |
| `MAQUINISTA_REPOS` | repo registry (ADR-0016): slug → `{path, base, gate}`, inline JSON or `@/path/to/file`; per-repo merge base (default `origin/main`) and gate profile (default `go`, `none` = explicit loud opt-out) | unset = deployment repo only |
| `MAQUINISTA_WORKTREE_GRACE` | how long an unspawnable claimed task (no worktree, no live agent) sits before the scheduler parks it needs-human | `10m` |
| `MAQUINISTA_WORKSPACE_TMP_DIR` | root for throwaway pipeline trees (merge-gate clone, merge-up worktree) and the gate's TMPDIR/GOTMPDIR (ADR-0022 L2, MAQ-298); per-repo `workspace_tmp_dir` in `MAQUINISTA_REPOS` wins | `os.TempDir()` |
| `MAQUINISTA_TICKETS_APPROVERS` | ticket-system identities (email or display name, comma-separated) allowed to drive comment verbs; empty = fail-closed | (nobody) |
| `MAQUINISTA_TICKETS_POLL` | claim-loop interval; also the heartbeat's stall-bound unit (bound = 3× interval, floor 10m — MAQ-93) | `60s` |
| `MAQUINISTA_PROMOTE` | ADR-0023 backlog admission: truthy enables engine `Backlog → Todo` writes; unset/false observes counters only | off |
| `MAQUINISTA_PROMOTE_INTERVAL` | admission pass throttle inside the bridge tick (floor 30s) | `60s` |
| `MAQUINISTA_PROMOTE_BURST_CAP` | maximum promotions per pass | `3` |
| `MAQUINISTA_PROMOTE_REPEAT_WINDOW` | durable no-repeat window, read from the `promotions` table | `24h` |
| `MAQUINISTA_PROMOTE_DRY_RUN` | log the admission decision (candidates/slots/chosen ids) and write nothing | off |
| `MAQUINISTA_PROMOTE_IDLE_FILL` | empty-intake window before p3 idle-fill; `0` disables | `30m` |
| `MAQUINISTA_PROMOTE_ALARM` | starvation alarm after `no_candidates && free_slots > 0` persists this long; `0` disables | `2h` |
| `MAQUINISTA_PROMOTE_FORCE_LEG_PATH` | explicit, logged override of the engine-native leg-path hold (the script's `--force` equivalent); `MAQUINISTA_PROMOTE_FORCE` is honored as an alias | off |
| `MAQUINISTA_INFLIGHT_FALLBACK_WINDOW` | G8/MAQ-483 deploy-transition window after process start in which admission may take `MAX(db, board)` inflight; `0` retires the fallback immediately | `10m` |
| `SANDBOX_MAX_VMS` | capacity ceiling for admission (also the VM hibernation cap; `MAQUINISTA_SANDBOX_MAX_LIVE_VMS` is honored as the legacy alias) | `8` |
| `MAQUINISTA_OPERATOR_AGING` | operator-watcher aging re-ping window (ADR-0017 §2, OC-2): an active operator card unchanged for this long gets one re-ping on the Operator queue topic | `48h` |
| `MAQUINISTA_OPERATOR_ANOMALY_GRACE` | grace before an untyped `Todo` card (neither `operator` nor `pipeline`/`heal`) is announced as an anomaly (ADR-0017 §4) | `24h` |
| `MAQUINISTA_WATCHDOG_IDLE` | freeze silence bound: a live pipeline agent with no outbox row AND no transcript growth this long (past the spawn grace) is auto-retired and its work re-dispatched (MAQ-31); the effective value is shown on the dashboard health card (MAQ-343) | `30m` |
| `MAQUINISTA_WATCHDOG_SPAWN` | freeze newborn grace: agents younger than this are never frozen (pi cold boot); also the dispatch-liveness bound (MAQ-54) — a spawn-expecting task with no live agent past this fires its one needs-human note | `10m` |
| `MAQUINISTA_WATCHDOG_RESPAWN_CAP` | freeze→respawn circuit breaker: after this many `true_freeze` watchdog retires of one episode (task+round for reviewer/fixer, task for implementor) the next freeze parks needs-human instead of re-dispatching; `first_token_stall` (never-streamed) retires do not spend it (MAQ-343) | `3` |
| `MAQUINISTA_INFRA_REDRIVE_CAP` | infra-error re-drive budget (MAQ-489): overrides both role defaults — reviewer/fixer/merger and implementor/healer — before the task stops as an infrastructure failure; floor 1, malformed/below-floor values fall back to the role default | `1` review legs / `5` implementor |
| `MAQUINISTA_FIRST_TOKEN_TIMEOUT` | first-token bound at the LLM boundary (MAQ-324): a task leg whose transcript shows no growth this long after a drive is stalling pre-first-token; the sidecar interrupts (ESC) and re-drives the same prompt in place | `2m` |
| `MAQUINISTA_FIRST_TOKEN_RETRIES` | consecutive stalled windows the sidecar repairs in place before giving up to the freeze watchdog (and filing the stall events) | `2` |
| `MAQUINISTA_SUBMIT_CONFIRM_TIMEOUT` | drive-path submit measurement (MAQ-342): the transcript watermark must advance this soon after the drive's submit phase; otherwise the sidecar logs a loud `submit UNCONFIRMED` and the first-token watch continues the recovery | `20s` |
| `MAQUINISTA_IMPLEMENTOR_IDLE_AFTER` | stuck-worker self-heal bound: outbox idleness past this retires a `uq_agents_task_live`-blocking worker row (implementor or healer) | `10m` |
| `MAQUINISTA_REVIEW_ROUNDS_MAX` | fixer-loop cap: the request_changes landing at/after this review round parks the task | `3` |
| `MAQUINISTA_DISPATCH_ATTEMPTS_MAX` | reviewer/fixer dispatch retry cap (MAQ-297/MAQ-485): consecutive spawn, PR-head sync, or poisoned-PR heal failures for one review episode park the task pending_approval instead of looping forever | `6` |
| `MAQUINISTA_PI_MODEL_HIGH` | model for `reasoning_class: high` reviewers | falls back to `MAQUINISTA_PI_MODEL` |
| `PIPELINE_MERGE_MODE` | merge driver: `local` (MergeNoFF in repo) or `gh` (remote PR flow) | `local` |
| `PIPELINE_AUTO_MERGE` | gh mode only: truthy (`1`/`true`/`yes`/`t`/`y`) lets the queue merge without the approve verb | `0` |
| `PIPELINE_MERGE_AGENT` | gh mode only: truthy arms the merger-agent conflict leg (MAQ-15) — rebase conflicts spawn a `pipeline-merger` agent instead of parking needs-human | `0` |
| `MAQUINISTA_MERGE_ATTEMPTS_MAX` | red-PR reclaim cap before the task parks needs-human | `5` |
| `MAQUINISTA_MERGER_LOCK_STALE` | merger-leg lock takeover bound (MAQ-438): a lock with no transcript heartbeat for this long may be claimed by a replacement leg | `15m` |
| `PIPELINE_GH_ALLOWED_LOGINS` | GitHub logins allowed to issue PR comment commands; unset = repo-collaborator check via gh | (collaborators) |
| `PIPELINE_GH_COMMENTS_POLL` | comment-command poll interval (floor 30s) | `60s` |
| `PIPELINE_GH_BOT_TOKEN` | posting identity for every machine PR comment (verdicts, pickups, merge-up notes, park fan-out — MAQ-323): a GitHub App installation token or bot-account PAT; unset = ambient gh auth (human identity, needles-only guard) | (ambient) |
| `PIPELINE_GH_BOT_LOGIN` | the bot identity's GitHub login — the read-side `IsBot` match (a bot-account token's comments keep REST Type=`User`); consult regardless of which runner reads | (unset) |

Without key + team the bridge is a logged no-op; nothing else in the
orchestrator changes. The Linear provider additionally honors the legacy
`LINEAR_API_KEY` as a key fallback (migration sugar; core never reads it).
Core neutrality is enforced by check: under `internal/pipeline/` only
`linear.go` + `linear_test.go` may mention linear; under `internal/db/` and
`cmd/` none may.

### Merge mode: gh (EX-05)

`PIPELINE_MERGE_MODE=gh` extends the determinism boundary to merging. The
driver is still the merge_queue entry — one row per merge attempt, same
statuses (`pending → merging → merged|conflict|failed`) as the local flow:

- **Enqueue pass** — each dispatch tick, tasks landing in `ready_to_merge`
  with a PR URL and a worktree get an entry (branch derived from the
  worktree's HEAD, base from `origin/HEAD`). Before any entry is created,
  the ADR-0016 R-05 merge-leg guard compares the worktree's `origin`
  owner/repo with the repo named by `pr_url`; a mismatch parks the task
  `pending_approval` with one observation naming BOTH URLs (and no queue
  entry) — never a guess or an automatic re-parent. The approve verb's
  on-demand enqueue applies the same guard, and a claimed entry is
  re-checked before the rebase/push/squash legs (old rows cannot sneak a
  mismatched merge through). A `ready_to_merge` task
  WITHOUT a PR URL is passed over silently — it can never be enqueued —
  and is the doctor's mirrored alarm instead: the state-vs-artifact sweep
  (`internal/doctor`, MAQ-321) files a NOPR operator card past its grace;
  likewise pipeline `review`/`pending_approval` stalls with no PR and no
  live agent (the dispatch pass only spawns reviewers for `review` tasks
  WITH a worktree; `pending_approval` is watched by no leg). Card/notify
  only — the fix leg is the merger-phase transition ticket (P-01).
- **Drain — daemon-native executor (MAQ-21)** — the orchestrator runs the
  merge executor itself: `pipeline.RunMergeDrain` (started next to the
  dispatch loop, gh mode + auto-merge only) claims the OLDEST `pending`
  entry every 10 s and drives it through the full flow below. Exactly-once
  by claim (`pending → merging` held for the duration; every terminal arm
  records queue+task state before returning); an infra error with no
  terminal arm releases the entry back to `pending` for a later pass. This
  replaces the external bash watcher (`merge-watcher.service` →
  `~/.local/bin/merge-watcher.sh`), which re-ran `maquinista approve` in a
  polling loop, could not reuse the daemon's guarded transitions, and
  caused the 03/10 attempt-counter flood (128 duplicate notifies) — with
  the daemon draining, no second executor may poll beside it (the
  orchestrator tick's legacy claim-and-forget hook retired with the
  drain). At startup the drain also releases `merging` entries whose claim
  is older than 30 min — a dead executor's unreleased claim would
  otherwise wedge forever (claims are not leased; the threshold clears a
  full gate pass with margin, so no in-flight pass is ever stolen).
  Inert in local mode and when auto-merge is off (those merges belong to
  the approve verb). `maquinista merge` remains as a manual one-shot on the
  same code path.
- **Processing** — `maquinista merge` (or the approve verb, below, or the
  drain above) claims an entry and drives the remote: `fetch` → up-to-date
  fast path (MAQ-26: if `origin/<base>` is already an ancestor of
  `origin/<branch>`, skip the rewrite) → `rebase origin/<base>` →
  `push --force-with-lease` → CI gate
  (`gh pr view statusCheckRollup`) → `gh pr merge --squash`. After the
  squash lands: entry `merged` with the squash SHA, task
  `ready_to_merge → done` with `pr_state=merged`, one observation, a
  best-effort board push to Done, then worktree + local + remote branch
  cleanup. The done flip and the agent-row cascade commit in one tx
  (MAQ-437): every non-dead row bound to the task is marked dead, so a
  retired/stopped leg from an earlier round cannot be read as a live claim
  afterward. The same cascade rides the manual `mark-merged` / `mark-closed`
  doors and the `maquinista resolve` comment (before it spawns a fresh
  merger), via `db.RetireTaskAgents`.
- **CI gate** — pending checks release the entry back to `pending` (a later
  pass retries); failed checks bump `attempts` and release below the cap
  with a `🟥 gate red (ci)` one-liner (MAQ-22 — one per distinct red,
  bounded by the cap); at the cap (default 5,
  `MAQUINISTA_MERGE_ATTEMPTS_MAX`) the entry fails, the task parks
  `pending_approval`, and the Pipeline topic gets the question (EX-06).
  No checks configured counts as green.
- **Verdict pin (MAQ-352)** — before the quality gate the merger pins the
  PR's immutable head commit (`gh pr view --json headRefOid`), fetches it,
  and gates that commit SHA, not the ref: the gate spends minutes building
  and testing, and any push inside that window (a fixer, the implementor, a
  human) moves the PR head, so a verdict taken on the ref could green-light
  a tree that is no longer what the squash takes. `merge_queue.commit_sha`
  records the pinned SHA. After the gate the head SHA is re-read: if it
  moved, the verdict is discarded, the entry is released back to `pending`,
  and the next pass gates the new tip — a commit no gate saw is never
  merged (fail-forward, same shape as the CI-pending leg). The squash is
  also pinned to that SHA (`gh pr merge --match-head-commit`), closing the
  last read-to-merge window: a push landing there makes GitHub reject the
  merge instead of landing an ungated tree. A runner without the head-SHA
  surface falls back to resolving `origin/<branch>`.
- **Named proof contract (MAQ-494)** — before the quality gate,
  `runProofContractGate` loads the newest worker `result` row and, when that
  leg ran in a sandbox VM (`agents.runner_type='vm'`), requires exactly one
  named `PROOF:` line from `internal/proofcontract`: `go-test` (toolchain),
  `host-gate` (push is the hand-off; names branch+commit) or `docs-check`
  (enumerated structural checks only). A missing/malformed/improvised proof
  is gate-red and routes through the normal fixer transition; host legs are
  left to the build/test gate below, which is their proof. The sandbox
  merger verdict pass applies the same validation to its final reply before
  consuming `VERDICT: merged`; a bad proof parks needs-human. The reviewer
  prompt also ships the newest worker completion summary in a
  "PROOF-contract input ONLY" section (migration 078 narrows the
  builder-summary boundary) so the reviewer can validate the supplied `PROOF:`
  line without trusting summary prose for code claims. Per MAQ-471/ADR-0031
  the validator is a denylist, never proof itself.
- **Quality gate (MAQ-20 build + MAQ-21 tests + ADR-0031 VG-3/VG-4
  pseudo-assertion and assertion-removal scans, per-repo profile ADR-0016
  R-04)** — between the CI gate and the squash, four legs in order
  (`runMergeGate`): the branch is never merged uncompiled, red, with a
  high-confidence read-only pseudo-assertion, or with deleted test witnesses
  unless a reviewer/human explicitly cleared that commit. The registry entry whose path is the task worktree's
  repo supplies the gate profile: `go` (default, including
  zero-config/undeclared repos) runs the build/test legs byte-identically;
  `none` is an explicit operator opt-out that skips all legs and logs at
  claim + merge (the claim also writes a task observation, so the opt-out
  is a visible per-task fact; the verdict pin above still records
  `commit_sha`, it just has no leg to consume it).
  Claim-time resolution reads the ticket label while the gate itself is
  worktree-authoritative (`gateProfileForWorktree` →
  `RepoRegistry.EntryForRepoRoot`). Since R-03 provisions the worktree from
  that same registry entry, the two agree by construction; a
  hand-provisioned/pre-ADR worktree whose repo differs from the label is
  logged and records no skip observation — the gate follows the ACTUAL
  worktree, never the label. An undeclared non-Go worktree (no registry
  entry, no `go.mod`) keeps the interim vacuous pass, now with a loud log.
  Both build/test legs materialize the pinned SHA (see the verdict pin
  above) — the exact tree a squash-merge takes, rebase included — in a
  detached worktree of a throwaway `--shared` clone under `os.TempDir()`
  (`maquinista-gateclone-*`, own refs and own worktree registry — never a
  worktree of the task repo: the suite's own leak checks run inside the
  gate, and a gate tree they can see reds every pipeline-touching branch;
  the checks are concurrency-scoped — the host tree and clones born during
  the run are skipped since several gates share this box, while trees
  already present when the suite binary starts — abandoned by an earlier
  run — still red)
  and run there (`internal/pipeline/mergegate.go`):
  1. **build** — `go build ./...`, once per Go module the tree holds: the
     root module plus every nested one (`goModuleRoots`). The slices of
     ADR-0019 each carry their own `go.mod`, and the root module's `./...`
     wildcard never descends into a directory holding one — so a
     single-invocation gate compiled none of the slice's code and would have
     merged the branch that introduced it green (MAQ-85 review round 3).
     Directories Go's wildcard ignores (`vendor`, `testdata`, dot- and
     underscore-prefixed) are not treated as modules. (MAQ-20: PR #21
     redeclared consts across files and merged green; duplicate consts are
     invisible in a per-file diff read but loud in compiler output —
     `adding a file to a package` is exactly what a nested slice does.)
  2. **test** — `go test -p 1` on the packages the branch touches, module by
     module (`touchedModules`): a changed file belongs to the DEEPEST module
     that contains it, that module's own `go.mod`/`go.sum` change widens only
     it to `./...` (a nested dependency shift must not drag the root suite
     along, nor the reverse), and the run happens from the module's root, so
     a nested failure is named `cd <module> && go test …` in the payload.
     (MAQ-21,
     decision C(b): `go build` does not compile `_test.go` files, so a red
     test or a removed test-only dependency slips past the build leg;
     `-p 1` since 2026-12-07/MAQ-277: DB-backed suites spin a disposable
     Postgres container per test process (`dbtest.PgContainer`, fresh
     database per test), and the default multi-package parallel churn on
     this co-tenanted box has signal-killed the test binary mid-suite — a
     bare `FAIL` with no `--- FAIL` block on a
     branch that passes serialized. Serialization keeps the verdict
     identical and the wall time (~7 min for a six-package selection) inside
     `testGateTimeout`).
     Package selection (`touchedPackages`): the directory of every changed
     `.go` file vs the merge-base with the base branch — base drift never
     widens the set; a package the branch DELETES drops out, as does a
     directory kept alive by a non-Go file after its last `.go` file is
     deleted (testing either would red-flag a legitimate removal — the
     directory case hard-fails `go test` with `no Go files`);
     `go.mod`/`go.sum` changes widen to the whole module (dependency
     shifts can break any package's tests while the build stays green);
     non-Go changes (docs, CI configs) select nothing.
  3. **pseudo-assertion scan** (ADR-0031 VG-3) — the branch diff vs the
     merge-base is scanned for the high-precision D3a/D3b patterns
     (`internal/verification`): a test that reads a file (`os.ReadFile`,
     `io.ReadAll`, `read_text`, …) and never compares the value, or an
     assertion with no expected-vs-got operands. A hit fails the entry into
     the same fixer round as the build/test legs, with the matched
     `file:line` lines in the payload. Near-misses (a read whose only
     witness is a length/nil check, an uncaptured read result, a one-operand
     boolean assertion) are logged as review evidence and never block. This
     is a DENYLIST, not proof: a clean scan does not mean the tests are
     meaningful.
  4. **assertion-removal scan** (ADR-0031 VG-4) — the same branch diff is
     compared for removed vs added assertion/test witness lines. A diff that
     deletes witnesses without equivalent added coverage fails the entry,
     writes a structured `kind=assertion_removal` note naming each removed
     `file:line` and its text, and re-enters `review` (not the fixer) so the
     reviewer prompt renders that note. The
     merge stays blocked until a reviewer `VERDICT: approve` or a human
     approve records a `kind=assertion_removal_clear` row for the exact
     gated SHA (a later push must earn a new clear). A human approval is
     also pinned to the head it accepted (`kind=assertion_removal_approval`)
     and carried to a rebased/merge-up gated SHA only when that tree removes
     no witness the approved head did not already remove — a stale
     `tasks.approved_by` is not a blanket clear for later commits.
     Delete+re-add refactors — including moves to another test file — do not
     block.

  Deterministic failure of any leg: entry `failed` (terminal — the
  branch must change; re-approval after a fix enqueues a fresh one), and
  the task flows back THROUGH THE STATE MACHINE: `changes_requested`
  spawns a fresh fixer (builder → independent review → merger loop, no
  human in the middle), parking `pending_approval` only on the
  `maxGateFixRounds` (=3)-th failure for the same task — the runaway
  guard for a break the fixer cannot fix. The re-open records the
  verdict it IS — a merger-authored `VERDICT: request_changes` row,
  committed in the same tx as the guarded transition together with the
  gate-output observation (MAQ-331: the fixer pass keys on exactly that
  verdict row; before it, a re-opened task was claimed by no leg and sat
  unclaimed until a human requeued it — MAQ-275, MAQ-301 ×2). The fix
  prompt's findings source falls back to that gate observation when the
  verdict's author never streamed (the gate output — failing step,
  command, test names — is the work order; it is the same text
  `merge_queue.error_msg` carries, readable by the prompt builder
  instead of only by a DB query). Both the Pipeline-topic
  question and a `merger` observation name the FAILING STEP
  (`go build ./...` or the exact `go test <pkgs>` command, paths capped
  at 8 + count) and carry ~20 output lines — the build leg's FIRST lines
  (the compiler reports the first error first) or the test leg's FAILURE DIGEST: every `--- FAIL: Test…` header together with
  the assertion lines go test prints above it, plus panic/fatal/race markers
  (`failureDigest`). 2026-12-13 (maq67): a plain tail of 20 lines landed on
  the ~500 log lines the suite printed AFTER the failing test and named no
  test at all — the queue said only "fails" — while keeping the head had
  buried failures just the same (2026-10-06 gates). The digest is what
  `merge_queue.error_msg` now carries under its header, so a red entry is
  self-explanatory from one table read. A test binary killed by a SIGNAL (OOM
  sweep, SIGKILL on a co-tenanted box) exits non-zero with a bare `FAIL` and
  NO `--- FAIL` block; that is infrastructure, not a verdict
  (`signalKilledErr`), so the entry fails and a re-approve retries rather
  than the branch being charged a gate-fix round for a run that never judged
  it. Gate subprocesses
  run under a strict env allowlist (`gateEnv`): the orchestrator's
  runtime config (`DATABASE_URL`, bot tokens, `MAQUINISTA_*`/`PIPELINE_*`
  knobs) never leaks into a gate run — a gate that behaves differently
  from a developer shell or CI gates nothing. The clone root comes from
  the configured workspace tmp root, and the gate FORCES `TMPDIR`/
  `GOTMPDIR` to that per-gate clone root instead of inheriting an ambient
  `/tmp` (MAQ-298: `go test` work dirs filled the separate 2.7G `/tmp`
  until clone materialization died with ENOSPC while the root fs was at
  23%). Before each materialization the gate best-effort reclaims
  abandoned clone roots (live `owner.pid` clones skipped) and `go-build*`
  work dirs older than an hour under the workspace root, `os.TempDir()`
  and legacy `/tmp`; the doctor files a low-disk operator card when `/tmp`
  free falls below 500 MiB and auto-resolves it on recovery. Infra trouble (toolchain missing, worktree add
  failure, >10 min build or >10 min test run) fails the entry without
  blaming the branch — re-approve retries. A tree where no module root
  exists (no `go.mod` at all) passes vacuously (non-Go repos unchanged);
  each leg's timeout budget covers all modules together, not one apiece. The worktree is removed on
  every outcome; there is deliberately NO config knob — a skippable gate
  would reintroduce the PR-#21 failure. All merge surfaces gate: the
  approve verb (Telegram, ticket comment, CLI), auto-merge, and the drain
  converge on `ProcessMergeGH`, as does the merger-agent re-run after a
  MAQ-15 conflict resolution. Added latency is one warm `go build ./...`
  (~60-90s on the box) plus the touched packages' tests (seconds for most;
  the DB-heavy integration packages run minutes — the ~3–5 min budget is
  typical, 10m per leg is insurance).
- **Conflicts — auto merge-up leg (MAQ-26)** — with `PIPELINE_MERGE_AGENT=0`
  (default), a rebase conflict no longer parks needs-human instantly: the
  gate first tries an automatic merge-up, folding `origin/<base>` into the
  BRANCH REF (never the task worktree — a fixer may be mid-episode in it).
  GitHub's update-branch API first (`GhRunner.PRUpdateBranch`, with the
  observed head SHA so a racing push 409s into a free re-release), then a
  local fallback: `origin/<branch>` materialized in a detached throwaway
  worktree (`maquinista-mergeup-*`), `--no-ff` merge of the base, published
  as a strict fast-forward push. Success is re-verified (`origin/<base>`
  must be an ancestor of `origin/<branch>` after a fetch — a claimed-but-
  unsynced API success counts as a failure, never as mergeable) and the
  normal gate → squash path resumes on the healed ref (the gates and
  `finishMergeGH` read `origin/<branch>` throughout). Each FAILED attempt
  consumes one unit of `merge_queue.mergeup_attempts` (migration 040,
  deliberately separate from the CI/merger `attempts` budget) and comments
  on the PR through `GhRunner.PRPostComment` — what was tried, the
  conflicting files, the budget state. At the cap (N=2, a constant — a
  tunable parking cap would be argued down) the conflict parks needs-human
  exactly as before: a conflict surviving two merge-ups is a semantic
  overlap, which is what the park is for (a `maquinista resolve` comment
  still spawns a merger session). Below the cap the entry is released for
  a later pass. The MAQ-15 merger-agent leg, when armed, takes precedence
  and is unchanged.
- **Already-merged PRs never enter merge-up; benign 422s (MAQ-533)** — the
  merge path reads `PRState` before any update-branch call. A MERGED PR
  skips merge-up/gates entirely and completes the guarded done flip from
  the PR's merge commit, whether the pass is the picked-up queue entry or
  the approve-head rematerialization. This closes the MAQ-496 dead end:
  GitHub answers update-branch with 422 for a merged PR even when the
  branch is an ancestor of main, and the old classifier read every 422 as
  a deterministic conflict. A 422 whose stderr says "no new commits on the
  base branch" is classified as the benign up-to-date result, not a
  conflict. The CLI `maquinista resolve <task-id>` ships the transition the
  park messages already promised: a parked task with a merged PR reaches
  done, otherwise it re-arms pending_approval→ready (same transition as the
  operator Resolve action) or reopens failed→ready.
- **Parked branches freeze; rematerialize once at approve-head (MAQ-364)**
  — the MAQ-42 dispatch-tick heal is retired: a task parked
  `pending_approval` is waiting for a human, so its branch is frozen and
  no pass touches it. The old behavior healed minute after minute with
  nobody asking (22 parked merge-up heals in 4 days). The explicit
  approve-head decision is now the only rematerialization: before
  `pending_approval → ready_to_merge`, `RematerializeParkedBranch` runs
  the SAME merge-up machinery exactly once on the branch (GitHub
  update-branch first, local ref merge fallback). A current branch is a
  no-op; a successful stale-branch heal increments the observable
  `tasks.parked_mergeup_heals` counter and the task then moves to
  `ready_to_merge`, where the gate's up-to-date fast path applies. A
  deterministic conflict or infrastructure failure leaves the task parked
  (no flip) for `resolve` / requeue. The approve-reround decision never
  touches the branch — the fresh implementor owns it.
- **Conflicts — merger-agent leg (MAQ-15)** — under `PIPELINE_MERGE_AGENT=1`, a
  rebase conflict no longer parks immediately: the processor bumps the
  entry's `attempts` (the same budget as the CI cap), parks a
  `merge_conflict` marker row (`task_context`, JSON: entry/attempt/base/
  branch/files) and releases the entry back to `pending` in ONE tx. The
  dispatch loop's merger pass spawns a fresh `pipeline-merger` agent in the
  task worktree (prompt dedup id `merger:<task>:<entry>:<attempt>`), the
  merger rebases, resolves conflicts PRESERVING both sides' semantics,
  proves the resolution (`go build ./...` + `go test` on touched packages,
  per module — a nested slice is proven from its own root)
  and ends with exactly `VERDICT: merged` or `VERDICT: needs_human`. On
  `merged` the verdict pass consumes the episode and the released entry
  re-runs the normal path unchanged (fetch → rebase → lease push → CI gate
  → squash). On `needs_human` (or a frozen merger — outbox + transcript
  silent past the freeze bounds, MAQ-31 — or a marker left unconsumed for
  2h) the task
  parks `pending_approval` and the entry goes `conflict` with the marker's
  files — the pre-MAQ-15 landing, unchanged. Below the attempts cap the
  episode arms; at the cap the conflict parks directly. Episode identity is
  `(entry_id, attempt)` — attempts reset on freshly enqueued entries, so
  re-approved tasks run the merger path exactly once per entry. Processors
  guard on task status and on in-flight episodes (live merger or unconsumed
  marker → release untouched), so no merge can complete behind a
  needs-human verdict and no worktree is touched mid-resolution. A
  task-scoped `merger_locks` row (MAQ-438) makes ownership explicit: the
  leg acquires it before spawn and refreshes `heartbeat_at` from transcript
  growth; a heartbeat older than `MAQUINISTA_MERGER_LOCK_STALE` lets a
  replacement take over (retiring and killing the old pane). The resolve
  verb sweeps lingering merger panes before its own spawn. With
  `PIPELINE_MERGE_AGENT=0` (default) conflicts take the MAQ-26 merge-up leg
  above.
- **Merge-proposal comment (MAQ-491)** — the host owns the final PR comment
  for both a conflict-merger episode (the `VERDICT: merged` row consumed by
  `mergerVerdictPass`) and a human-triggered resolve session (a live merger
  on a `pending_approval` task carrying a `resolve <comment-id>` marker,
  consumed by `mergerResolveVerdictPass`). The session's final reply is the
  proposal text; the host posts it on the task's PR through the existing
  `GhRunner` (`pipeline.PostMergeProposalComment`). The vsock completion
  handler keeps the same call for a merger `done` envelope. Guests no longer
  post it themselves — the merger soul and resolve prompt instruct them to
  end with the proposal + verdict, and a stale guest post is not required.
  The comment is session-idempotent: a per-task advisory lock makes the
  check → PR-comment scan → post → `task_context` `merge_proposal` marker
  sequence atomic across goroutines and daemons, so a replayed
  envelope/verdict or two concurrent deliveries never duplicate it. The body
  obeys the PR-comment trim caps (1000 per comment, 4000 section). A post
  failure never fails the state transition; it is logged and surfaced on the
  task's Pipeline topic.
- **Human gate** — `PIPELINE_AUTO_MERGE=0` (default) makes every processing
  pass release the entry untouched; `maquinista approve <task>` on a
  `ready_to_merge` task runs the full flow immediately, overriding the gate
  for that one merge. A `pending_approval` task takes the explicit decision
  (MAQ-364): bare `approve` / `--head` accepts the current head
  (`ready_to_merge`, one rematerialization first); `--reround` re-dispatches
  the implementor (`ready`). There is no implicit path — an approved head is
  never re-implemented. (MAQ-12 adds the id-less third surface: comment
  `maquinista approve [head|reround]` on the PR itself — see "GitHub
  comment commands" below.)
- **Telegram plumbing (EX-06)** — merge lifecycle notes (merged, conflict,
  infra failure, CI-cap) ride the stock delivery path via the synthetic
  `pipeline` notifier agent (migration `036`): `Notify` opens a tx, appends
  one `agent_outbox` row for the agent, commits — the relay's binding leg
  fans it into `channel_deliveries` for the Pipeline topic provisioned by
  the bot (`ensurePipelineTopic`). Failures are logged, never escalated.
  Every task-scoped note is rendered for the human reading the topic
  (MAQ-37): the headline names the task as every human surface does —
  `[MAQ-n] <title>` from `ticket_issue_map` (`TaskTitle`); raw task UUIDs
  and internal agent ids never appear in prose (workers render as roles —
  `RoleHuman`, "the implementor (round 4)"); durations read like prose
  (`DurHuman`, "~30m" not "30m0s"); and `NotifyTask` decorates every
  task-stamped note with the Linear issue URL plus the PR URL when the
  task has one (tasks without a PR keep linkless text — MAQ-10: no
  null/empty links). The machine block (uuid, rounds, timings) stays in
  the `task_context` observation rows each guarded transition already
  writes. MAQ-22 extends the journey to EVERY
  lifecycle transition, each emitted inside its guarded UPDATE branch so
  it fires exactly once per transition: task claimed (implementor, task
  scheduler; reviewer round N, review dispatch; fixer round N, fixer
  pass — the merger arm was already announced at conflict time), PR opened
  (`tools.SetPRUrl`'s guarded flip; a new URL re-announces, an idempotent
  re-set does not, and a task already in `ready_to_merge` keeps that
  status — the URL stamps in with a "PR linked" note instead of a review
  downgrade, so the merge enqueue pass picks it up immediately — MAQ-325).
  The flip is gated on the artifact (MAQ-350): `SetPRUrl` fetches origin/
  `<branch>` and requires `origin/main..origin/<branch>` non-empty with a
  non-empty three-dot diff; otherwise the typed `git.NothingDeliveredError`
  leaves the task untouched and a ⛔ note names the refusal. The outbox's
  `openPRForTask` runs the same gate before adopt/create, so neither door
  can buy a reviewer round on an empty branch. The same journey covers
  gate red (CI below cap) and requeue-after-heal (the stale-claim reaper).
  Cross-package arms use the exported `Notifyf` /
  `TaskTitle`; the dead-Telegram contract holds — a failed note is logged
  and never fails the transition it reports.
- **Origin-thread projector (ADR-0027 Option A, MAQ-442)** — a task born in
  a chat thread (the Coordinator topic) carries `origin_channel`,
  `origin_chat_id`, `origin_thread_id`, optional `origin_inbox_id`, and a
  durable `owner_agent_id` distinct from `claimed_by` (migration `063`). A
  non-NULL `origin_inbox_id` is unique per task (migration `065`), so a
  redelivered ask converges on the existing task instead of minting a
  second one; the coordinator's sidecar prompt carries the origin header
  only for `from_kind='user'` rows with a real origin channel — the thread
  is optional because dashboard asks have none — never for system catch-up
  or relayed A2A input.
  `RunOriginProjector` wakes on `task_events` with a 10 s fallback and reads
  `tasks` only. It projects created, claimed, review, pending_approval,
  done, and failed transitions as **explicit** `channel_deliveries` rows to
  `(origin_chat_id, origin_thread_id)` with `binding_type='origin'`; the
  row's already-routed outbox carrier keeps the relay from re-fanning it.
  `task_progress_events` is the idempotency ledger (`created` once per task,
  `<status>@<status_since>` per transition), so replays and overlapping
  projector instances never duplicate a delivery. Tasks with no origin are
  skipped silently, and delivery retries stay on the stock
  dispatcher machinery. The Pipeline topic keeps its separate EX-06 audit
  copy — the projector is additive, never a replacement.
- GitHub is behind `pipeline.GhRunner` (interface: `PRChecks`,
  `PRMergeSquash`, MAQ-16's `PRComments` + `PRPostComment`, and MAQ-26's
  `PRUpdateBranch` — the update-branch endpoint, whose 422/409 map to
  `ErrMergeUpConflict`/`ErrMergeUpRace`); production uses the gh CLI
  (`internal/gh`). The dispatch loop gets the same runner wired in
  `orchestrator start` (`DispatchConfig.Gh`) for the MAQ-16 PR surface; a
  nil runner disables it.

## Run-log state (ADR-0016 R-08)

The closure-ritual run-log is Postgres state, not a PR (ADR-0016 decision
7 — the industry pattern: CI keeps logs system-side and posts links).
Table `task_run_logs` (migration `045`, add-only): one row per task —
`task_id` UNIQUE FK, `repo_slug` (owner/repo parsed from the task
worktree's `origin` remote, so it names the repo the deliverable PR lives in;
"" when the worktree/remote is unreadable or a local path — the generated
body renders "deployment default (slug unresolved)"; the registry is not
consulted because the worktree is authoritative), `pr_url` (the deliverable
PR), `branch`, `verdict` (the review timeline, e.g. "2 review rounds:
request_changes → approve"), `body` (the generated markdown document),
`created_at`.

- **Capture rides the guarded done-transition, exactly-once (EX-06
  law).** In `internal/pipeline/runlog.go`, `completeDoneWithRunLog`
  commits the flip (`status='done', pr_state='merged' WHERE
  status='ready_to_merge'`) and the row insert atomically; the insert is
  `ON CONFLICT (task_id) DO NOTHING`, so queue retries, the manual
  mark-merged door (`tasks.MarkMerged` → `pipeline.CaptureRunLog`) and
  the pr-closer webhook cannot double-write. Field composition
  (`composeRunLog`) is best-effort reads BEFORE the tx opens — it can
  degrade fields, never fail the transition. The gh merge flow captures
  in `finishMergeGH` while the worktree still exists (step 7's cleanup
  has not run yet), so the slug is readable.
- **Foreign task: ZERO maquinista PRs.** The deliverable PR lives in the
  target repo; the maquinista side is the row + links (pr_url points at
  the foreign PR; the row lands via the manual mark-merged door). The
  improvised run-log PR of MAQ-62 (PR #68) is what this replaces.
- **Native task: row + export.** `maquinista runlog export <task-id>`
  writes `docs/run-logs/<date>-<issue>-<slug>.md` generated from the row
  (`pipeline.RunLogFileName`; the filename follows the frozen archive
  convention). The file is derived state — byte-identical to the row's
  `body` column, so row and archive cannot drift. Existing
  `docs/run-logs/` files are a frozen archive; no backfill.
- **Read paths.** `maquinista runlog list|show` (CLI, over
  `db.RunLogList` / `db.RunLogForTask`); dispatch feeds the row to the
  reviewer's context (`fetchRunLogSection` in `buildReviewPrompt` — same
  channel as the criteria / salvage / human-comment sections; a task
  re-entering review after a completed cycle ships its prior evidence as
  review input, no row ships no section). The dashboard task-detail
  render of the rows is the MAQ-58 hook point.

## GitHub comment commands (MAQ-12)

`pipeline.RunCommentCommands` (in `internal/pipeline/comments.go`, wired in
`orchestrator start` next to dispatch/sync, **gh merge mode only**) turns
the PR conversation into a control surface: an allowed GitHub login comments
`maquinista <verb> [args...]` on a PR and the verb runs with the task
resolved from the PR alone — no ids in the command (the PR maps 1:1 to the
task via `tasks.pr_url`).

- **Parser** (`ParseCommentCommand`) — first non-empty line, case-
  insensitive, tolerant of a leading `/` and whitespace. A first line that
  is EXACTLY `approve` also parses as the approve verb (MAQ-333: the park
  fan-out advertises bare `approve` and humans type it — the ticket-comment
  surface already accepts the same shape). The approve verb takes the
  MAQ-364 decision args: `approve head` accepts the current head, `approve
  reround` re-dispatches the implementor (bare `approve` = head). Anything
  longer — "approved", "approve this please" — stays prose. Anything else
  is prose — which since MAQ-30 is itself a trigger candidate (see the
  re-round leg, below), not dead traffic.
- **Dispatch table** — verb → `CommentVerbHandler` via
  `RegisterCommentVerb`; `approve` and `resolve` ship. Adding a verb is exactly one
  registration call: parser, auth, resolution, idempotency and acks are
  shared. Unknown verbs parse and record a `no_op`.
- **`resolve` verb (merger spawn)** — fills the EX-05 "merger-agent spawn
  deferred" hole on demand. On a parked PR (`pending_approval` — rebase-
  conflict or CI-cap park), commenting `maquinista resolve` spawns a merger
  session: role `merger`, `pipeline-merger` soul (migration 035 — "rebase,
  resolve conflicts, propose, never force"), in the task's worktree. The
  prompt carries the parked branch plus the exact conflict file list from
  `merge_queue.conflict_files`, and directs: rebase onto origin/main,
  resolve every conflict, address every unresolved review-comment thread,
  push `--force-with-lease`, return the merge proposal as the final reply
  with a `VERDICT: merged | VERDICT: needs_human` line — **the merger never merges**;
  the host posts the proposal and `approve` re-runs the gate. Exactly-once
  rides the shared comment claim (dedup id `resolve:<task>:<comment>`); an
  episode marker in `task_context` audits the spawn, and the resolve verdict
  pass consumes the session's outbox, posts the host proposal, retires the
  leg and releases its lock. The prompt also carries the exact in-VM PR
  conversation endpoint (`http://git.relay/<owner>/<repo>/pulls/<n>/comments`,
  MAQ-490) as a reference: guests have no `gh`, so in-VM PR comments go
  through the same scoped relay as the push (since MAQ-501 the merger role
  profile also seeds credentialed `api.github.com` for read-mostly REST);
  the host remains the only PR poster. Before retiring the
  task's old agent rows
  the verb sweeps every lingering merger pane for the task and releases its
  `merger_locks` row (MAQ-438), so a replaced leg cannot keep rebasing or
  pushing behind the new session. Gates: task must be `pending_approval`
  and carry a worktree — otherwise a clean `no_op`.
- **Target resolution (id-less)** — primary: `tasks.pr_url` ending in
  `/pull/<n>`; fallback: `merge_queue.branch` matching the PR head branch.
  No task, or the verb not applicable to its state (`approve` wants
  `ready_to_merge` — merge — or `pending_approval` — the explicit head /
  reround decision from MAQ-364; `reround` on an already accepted head is a
  clean no-op) → one clean `no_op`, no state damage. Handlers re-check
  state; the merge transitions themselves are status-guarded.
- **Auth** — commenter login ∈ `PIPELINE_GH_ALLOWED_LOGINS`; unset →
  repo-collaborator check via gh (cached 10 min per login). Non-allowed
  logins are ignored silently — but claimed, so the silence is remembered.
  Transient GitHub/DB errors claim nothing and retry next pass.
- **Exactly-once** — `gh_comment_commands` (migration `037`): PK = the
  globally unique GitHub comment id, `ON CONFLICT DO NOTHING` — the INSERT
  is the claim, so a duplicate command comment never re-runs its verb and
  can never double-merge (the merge_queue live-entry index is the second
  guard). `disposition` audits the outcome (`ok` / `no_op` /
  `unauthorized` / `error`).
- **Polling, not webhooks** (home infra, no public endpoint) — one comments
  fetch (`gh api`, `since=` cursor) per watched PR per tick; watched PRs =
  open pipeline PRs (`review`/`changes_requested`/`ready_to_merge`/
  `pending_approval`). Cadence 60 s default, 30 s floor. The cursor only
  advances on a clean pass — a failed fetch **or** a failed dispatch (a
  transient dispatch error claims nothing) re-reads its window next pass;
  claims keep that exactly-once — and starts at now−10 min after a daemon
  restart.
- **Ack** — accepted commands get a +1 reaction on the comment (best-effort)
  and a note to the Pipeline topic via the EX-06 notify path.
- GitHub specifics live behind `pipeline.CommentSource` (interface:
  `PRComments` + `IsCollaborator` + `ReactToComment` + `PRHeadBranch`);
  production is the same gh CLI wrapper (`internal/gh`).

### Comment-driven re-round (MAQ-30)

A plain (non-verb) comment from an allowed login on a watched PR is itself
a trigger: it re-opens a round on the task behind the PR (`reround.go`,
routed from `DispatchCommentCommand` when the body parses as no verb). The
target flow it closes: PR comment → round, so a parked task revives on
human feedback and a human objection gates the merge.

- **State machine** (`triggerCommentRound`) on the task behind the PR:
  - `pending_approval` / `changes_requested` → a fresh **fixer round**
    keyed to the current review episode (`fixer-<task>[-rN]`,
    `pipeline-fixer` soul, same worktree/PR), the comment quoted as the
    prompt's work order (plus the latest request_changes findings as
    context, when a verdict row exists) and as the MAQ-25 pickup reason
    (`commentPickupReason` — `fixPickupReason`'s line-walker applied to the
    comment body; fallback "addressing human PR feedback"). A
    `pending_approval` park is flipped to `changes_requested` in the same
    tx that inserts the episode's fix row — the state every fixer leg
    (watchdog arm, prompt heal, candidates) keys on. The existing loop
    closure re-enters review; the cap still applies at the next verdict.
  - `ready_to_merge` → guarded flip back to **review**; the dispatch loop's
    spawn pass then mints the fresh reviewer (posting the MAQ-25 🔁 marker
    and folding the comment into the prompt as MAQ-16 gate input). Any
    PENDING `merge_queue` entry is failed in the same tx — the drain can
    neither merge over the objection nor churn claim-and-release behind a
    task that left `ready_to_merge` — and an entry already held in
    `merging` wins (the flip is skipped; the objection was too late for
    that drain).
  - `review` → no-op (a round is in flight; the next prompt build reads the
    comment). `done`, non-pipeline tasks, unknown statuses → no-op.
- **Guards, in order** — machine output (MAQ-323 primary: bot authors —
  the pipeline posts every machine comment through the bot identity, so
  the author itself marks its output; MAQ-319 defense-in-depth: any body
  carrying a pipeline needle — the MAQ-16 `[review round N]` verdict
  marker, the MAQ-25 pickups, the merge-up failure note — both claimed
  no-op, no gh calls; before the bot cutover a verdict comment the daemon
  posted with its human token re-opened review and killed pending merge
  entries ~40 s after enqueue on PR #107), the
  shared auth (`PIPELINE_GH_ALLOWED_LOGINS` / collaborator fallback;
  non-allowed claimed `unauthorized`), id-less task resolution, then per
  leg: `worktree_path` non-empty (never bypassed — a round without a
  worktree cannot spawn), pipeline task (`metadata.ticket_issue_id`), and
  for the fixer leg the merger-episode guard (a rebase resolution in
  flight must not be corrupted) plus the episode dedup shared with
  `fixerCandidatesSQL` (live fixer pane, or a fix row for the current
  episode → the comment rides the next reviewer prompt instead — one fixer
  per review episode, never two rounds for one comment). A Telegram reply
  relayed as a PR comment (MAQ-24) is user-authored verbatim text carrying
  no needle — it keeps triggering, by design.
- **Exactly-once** — the same `gh_comment_commands` claim (PK = GitHub
  comment id), audited with verb `reround`; a verb comment is claimed
  under the verb's own row first, so `maquinista approve` never ALSO
  triggers a round. A comment never touches `review_rounds`, so it cannot
  reset or bypass `MAQUINISTA_REVIEW_ROUNDS_MAX` — at cap the task parks
  as today; each further cycle needs a fresh (claimable) comment.
- **Notify** — the flip leg posts one 💬 one-liner ("back to review … the
  objection gates the merge"); the fixer leg posts the MAQ-22 🔧
  "fixer round N started — working @<author>'s PR comment" one-liner,
  deduped by the fix row exactly like the standard fixer's.

## Role souls

EX-02 seeds five pipeline role templates (migration
`035_seed_pipeline_souls.sql`, `028` style — catalog entries only; the
dispatcher clones them per spawn):

| Template | Role | reasoning_class |
|---|---|---|
| `pipeline-worker` | spec-first task execution (tlc-spec-lean: PLAN/CHECKS/BUILD/VERIFY, validators, `maquinista-done`) | `standard` |
| `pipeline-reviewer` | independent diff review — fresh per round, zero-author | `high` |
| `pipeline-arbiter` | adjudication of contested / repeated `request_changes` | `high` |
| `pipeline-fixer` | reviewer-findings resolution in the same worktree/PR | `standard` |
| `pipeline-merger` | rebase-conflict resolution in the task worktree — keep both sides, prove build+test green, one verdict (pivoted by MAQ-15, migration 038) | `standard` |

Cross-exercise contracts frozen here (EX-03 dispatch + verdict parsing build
on these literals):

- **Verdict line** — reviewer/arbiter sessions end their output with exactly
  one line: `VERDICT: approve` / `VERDICT: request_changes` /
  `VERDICT: needs_human`. Merger sessions (MAQ-15) end with exactly
  `VERDICT: merged` / `VERDICT: needs_human` (`ParseMergeVerdict`).
- **Dispatch hints** — every pipeline template carries `extras` keys
  `default_runner` (all `pi`) and `reasoning_class`; EX-03 resolves them to
  runner + model at dispatch.

Souls stay runner-agnostic (ADR-0005 revisit triggers): re-binding a role to
a new harness is an extras edit, not a soul rewrite.

## Comment actions (MAQ-11)

The human release authority is a comment from an allowed approver on a
surface he already has open — the Telegram Pipeline topic or the ticket
issue. Both surfaces route into ONE verb arm, `pipeline.ApproveRef`
(`approve.go`): resolve the task reference (full uuid or unambiguous
prefix), no-op unless the task is `ready_to_merge` (plain approve never
forces a transition), then `RunMergeOnApprove` — the same queue flow the CLI
uses, overriding the auto-merge gate for that one merge. No new merge code
path. The verb arms a merge audit observation (`approved via … by <who>`).
The explicit `--force` operator verb (MAQ-92) additionally lifts a task in
`changes_requested` to `ready_to_merge` (guarded UPDATE, audit row, the
same `open_pr` obligation as a verdict) and then merges in gh mode — the
escape hatch when the fixer loop stalls with the work already pushed. The
same guarded transition releases the round's fix episode and retires any
live fixer (DB row dead, task prompts dropped, pane torn down after
commit), so a forced merge that fails its gate returns to
`changes_requested` with a claimable episode instead of wedging behind a
consumed fix row and an orphaned live fixer. It is available as
`maquinista approve <ref> --force` and as
`maquinista approve --force` on the PR comment surface.

- **Telegram** — `/approve <task-ref> [head|reround]` as a bot command (any
  topic, `ALLOWED_USERS` gate is the stock one in `handleUpdate`), or a
  bare `approve <task-ref> [head|reround]` typed in the Pipeline topic
  (`handlePipelineApproveText` intercepts BEFORE the routing ladder — the
  synthetic pipeline agent has no sidecar, so the ladder would strand the
  message in its inbox). The in-topic form is regex-strict (`approve <one
  ref> [head|reround]`) and gated on the thread's owner binding being the
  `pipeline` agent, so ordinary agent conversations are never hijacked.
  The Approvals-topic card carries both decisions as buttons (Accept
  current head / Another round) plus Reject. The ack is immediate; the
  transition/merge runs async and its outcome rides the standard notifier
  notes into the same topic.
- **Reply comments (MAQ-24)** — a plain reply to a pipeline notification in
  the Pipeline topic is posted verbatim as a PR comment on that task's open
  PR (`internal/bot/pipeline_reply.go` intercept, after the verb arm;
  `internal/pipeline/telegram_comment.go` for resolution/claim/post). See
  "Telegram reply → PR comment" below.
- **Ticket comments** — the daemon-native decision job (`maq-decisao-humana`,
  MAQ-432) polls at `MAQUINISTA_DECISION_POLL` (default 10s). Each pass:
  `ready_to_merge` / `pending_approval` tasks with a `ticket_issue_map` row →
  `CommentFetcher.RecentComments` (optional provider extension; Linear
  implements it, providers without comments are a logged no-op) → verb parse
  (whole body must be `approve`/`approve head`, `approve reround`, or
  `reject [reason]` / `maquinista reject ...`, punctuation-tolerant — prose
  mentioning the words never applies a decision) → approver gate
  (`MAQUINISTA_TICKETS_APPROVERS`, email or display name, case-insensitive,
  empty = fail-closed) → consume → approve/reround/reject. Linear's GraphQL is strict about variable types (MAQ-27): the
  comments query must declare `$ids: [ID!]` and `$since:
  DateTimeOrDuration` — `[UUID!]`/`DateTime!` are type errors that 400
  every poll tick, and the poller logs the error without crashing (which
  is how it spams instead of failing). An empty approver list logs an
  explicit INERT warning once per start, so fail-closed never ships
  silently. Writing to issues has its own optional extension too:
  `IssueCommenter.CommentOnIssue` (Linear implements it) — the park
  fan-out (MAQ-34, below) probes for it at runtime.
- **Exactly-once** — the comment id is consumed into `ticket_comment_log`
  (INSERT ON CONFLICT DO NOTHING + RETURNING) BEFORE the verb runs, so a
  second identical comment or a pagination overlap loses the race and never
  reaches the merge; `merge_queue`'s partial live index is the second
  guard. A failing verb still consumes its comment — the operator
  re-approves with a new comment or the CLI.
- **Notifier verbs** — the merge-proposal note names each approve path
  next to its clickable link (MAQ-37: the note is task-stamped, so a plain
  reply `approve` resolves the task — no id to type): reply `approve` in
  the Pipeline topic or comment `approve` on the ticket issue (link on the
  note). The CLI verb (`maquinista approve`) keeps working; park notes
  (round cap, needs-human escalation, CI-cap) quote all three forms with
  the short id in the CLI path. No per-event note suggests env-var
  toggles — that is config documentation, not an operator action. Notes
  about `pending_approval` tasks keep the GitHub comment verb
  deliberately inert on them.

## Park fan-out (MAQ-34)

A needs-human park no longer lives only in the Telegram group: every park
site fans its 🆘 out to the three surfaces a reviewer actually reads — **one
comment on the task's open PR**, **one comment on the mapped ticket
issue** (`ticket_issue_map` row; providers without comment support and
unmapped tasks degrade to the PR surface alone), and — since MAQ-333 —
**one Approve/Revise/Reject card in the Telegram Approvals topic** (the
card the `EventRouter` was designed to post but that was never wired; the
fan-out leg is the live arm, posted first of the three). Each surface
states the park reason and quotes the exact approval paths: comment
`approve` on the PR, `./maquinista approve <task-uuid> --by <approver>`
(repo checkout, `.env` sourced; the approver handle resolves from
`MAQUINISTA_TICKETS_APPROVERS`, preferring a non-email entry), or the
Approve button on the Telegram card in the Approvals topic.

`parkFanout.notify` (pipeline package, `parkfanout.go`) is the ONE code
path — no per-site copies. Every park arm calls it from the applied branch
of its guarded park transition (round-cap + needs-human verdicts, freeze
respawn-cap parks, merger stale/frozen/needs-human parks, gate runaway,
rebase-conflict parks, CI-attempt cap, merge-entry failure, both scheduler
no-worktree parks via a cmd-wired hook); the zero value or an unwired hook
degrades to the Telegram note alone. The card poster rides the same
configs as gh/prov (`DispatchConfig.Card`, `MergeConfig.Card`, the
scheduler hook's extra arg): the cmd layer wires the bot's
`ApprovalHandler` (bot → pipeline direction only — pipeline never imports
bot).

Exactly-once per park EPISODE rides two stacked guards:

- **call placement** — the guarded park UPDATE's single winner is the only
  caller, so a watchdog tick over an already-parked task never reaches the
  fan-out; and
- **the episode marker** — `claimParkFanout` anchors on the newest
  non-marker `task_context` row (the park's own verdict/observation row,
  written in the park tx) and claims via an INSERT of a `parkfanout` marker
  carrying that anchor. A second call for the same parked task computes the
  same anchor and posts nothing; a re-park writes a fresh verdict row, the
  anchor moves, and the new episode fans out again.

Posting is best-effort on all surfaces (the `notifyf` contract): a failed
comment or card is logged, never fails the park; a spent claim never
retries, so a transient gh outage costs that episode's PR comment but
cannot double-post. No open PR (`ErrNoOpenPR` — no `pr_url`, or
merged/closed) is the expected, silent degradation. The card leg carries
the AC-4 journal line (`approval: card posted for task …`) and the button
callbacks (`processApprovalCallback`) run the same approve/reject path as
the CLI once a card exists.

## Telegram reply → PR comment (MAQ-24)

Feedback no longer requires a browser: a non-verb reply to a pipeline
notification in the Pipeline topic lands as a PR comment on that task's
open PR, and the next review round weighs it through MAQ-16's existing
human-comment machinery (the relay posts with the AMBIENT gh identity —
`gh.NewAmbient`, MAQ-323: unlike every machine comment it must NOT use the
bot token, and it carries no `[review round N]` marker, so it counts as
human INPUT unchanged).

- **Target resolution, no prose parsing** — task-aware notifications stamp
  their task id into the outbox content (`NotifyTask`/`notifyTaskf`; every
  verdict/merge/watchdog note uses them). The bot resolves a replied-to
  Telegram message via `channel_deliveries.external_msg_id` (the message id
  the dispatcher recorded) → `agent_outbox` → `content->>'task_id'`. A miss
  (not a notification, or a legacy row without the stamp) falls through to
  the routing ladder exactly as before.
- **Exactly-once** — `telegram_pr_comments` (migration `039`): PK
  `(chat_id, message_id)`, the INSERT is the claim made BEFORE posting, so
  a retried/redelivered update of the same reply never double-posts.
  `disposition` audits the outcome (`ok` / `no_op` / `error`), and the
  comment URL is stored + quoted back into the topic as the delivery
  confirmation.
- **Open-PR guard** — `pipeline.PostPRComment` gates on `tasks.pr_url`
  being a GitHub pull URL and the PR state being OPEN (`gh pr view
  --json state`); anything else is `ErrNoOpenPR` → one graceful "no open
  PR" reply, nothing posted (AC: no-PR tasks are safe). gh specifics live
  behind `pipeline.PRCommentPoster` (`PRState` + `PRPostCommentURL`);
  production is the shared gh CLI wrapper (`internal/gh`), which captures
  the comment URL `gh pr comment` prints.
- **Verbs stay MAQ-11's** — the in-topic `approve <ref>` intercept runs
  first (handlers.go ordering), and `maquinista <verb>`-shaped replies are
  refused here: posting them would arm the MAQ-12 GitHub comment-command
  surface from chat text. approve/reject/resolve behavior is unchanged.

## Pre-PR intent layer (MAQ-320)

Between `applyVerdict` and `merge_queue` there is now an outbox layer:
when a verdict lands a task in `ready_to_merge`, the same tx inserts one
pending `open_pr` intent into `task_outbox` (the ghost-card fix —
previously the PR was owed to a separate leg that could die between the
two writes, leaving `ready_to_merge` with `pr_url NULL` and approvals
consumed against a card nobody would ever merge). `RunOutboxDrain`
claims those intents (`FOR UPDATE SKIP LOCKED`, per-task single-flight)
and opens or adopts the PR on the task's branch — adopt-first (head
branch, then the bracketed ticket key in title/body so a PR a role opened
from its own branch name is still adopted rather than duplicated,
MAQ-318), so a retried intent never double-opens. A created PR's title is
normalized and its body rendered from the repo template by the MAQ-363
hygiene builder (`## What?` / `## Why?`, key cited), then records `pr_url`
with `SetPRUrl`'s guarded, state-aware semantics (MAQ-325: a task already
in `ready_to_merge` KEEPS that status — the URL stamping in makes it
merge-enqueue-eligible immediately. MAQ-325 (PR #117) fixed the template
on main; MAQ-326 brings the drainer's inline replica to the same
semantics — finding B — closing the status divergence, so the copies are
in lockstep again).
`merge_queue` still owns everything post-PR: the merge itself, the
rebase/conflict legs, and the merge-mode gate are unchanged. Full pattern
+ extension rules: [outbox.md](outbox.md).

### No-artifact re-dispatch (MAQ-367)

An `open_pr` intent whose branch fails the MAQ-350 delivery gate (empty
branch, lost guest tree, a leg that never pushed) can never create a PR,
so retrying it only burns attempts until `failIntent` parks the task.
Since MAQ-367 that refusal is a state transition instead: the drainer
flips `ready_to_merge → ready` (`redispatchUndelivered` in
`outbox.go`), records the delivery fact in `task_context`, clears the
claim/done/PR-state, completes the intent, and lets the task scheduler
mint a fresh implementor. Three such re-dispatches on one task are the
budget; the next lands `pending_approval` so a reviewer that keeps
approving an empty tree reaches a human. This is the class fix behind a
NOPR stint (the `readyNoPRAlertPass` / doctor card stay as the loud
fallback for states the drainer cannot reach).

### Ready-to-merge ghost backfill (MAQ-326)

The intent insert lives in the transition tx, but tasks that landed under
a pre-MAQ-320 binary carry NO intent row: invisible to the drainer and
the merge enqueue pass, and until MAQ-326 only detectable after the fact
(the belt below, the doctor sweep — both reactive). The dispatch loop now
runs `readyIntentBackfillPass` (in `outbox.go`): every `ready_to_merge`
task without an `open_pr` intent row gets one minted (the
`ReadyToMergeWithoutIntent` invariant probe, finally enforced), so the
standard drain — adopt-first, attempt-capped, park-on-escape — discharges
the obligation through exactly the machinery every other approved task
uses. Runs before the belt so repair precedes the alert; the minted
intent's `created_at` becomes the belt's stint anchor, giving the healed
attempt its own fresh window.

### Daemon-native decision jobs (MAQ-432)

The human-decision crons that used to run on playa (`maq-decisao-humana` and
its vigia siblings) are now goroutines inside the orchestrator daemon, run
through `internal/nativejobs` with one `native_job_heartbeat` row each. Native
is the primary cadence; external crons are graceful fallback only (check
`nativejobs.ShouldFallback` / `maquinista native-jobs status --fallback
<name>`, or `MAQUINISTA_NATIVE_CRONS=off` to hand cadence back to them).

- **`maq-decisao-humana`** (`internal/pipeline/decision_loops.go`) — polls
  ticket comments on `ready_to_merge`/`pending_approval` tasks for the full
  human decision vocabulary (`approve`/`approve head`, `approve reround`,
  `reject [reason]`) via the existing exactly-once `ticket_comment_log`
  claim. The job is registered whenever the pool exists, independent of the
  ticket bridge; on a ticket-less deployment (or when the provider fails) the
  comment leg is skipped and the aging reminder still runs. Also runs
  `PendingApprovalAgingPass`: one ⏳ reminder per waiting episode (anchored on
  `status_since` with a `decisionreminder` task_context marker, made atomic
  by the partial unique index `uq_context_decisionreminder`) when a parked
  task waits past `MAQUINISTA_DECISION_AGING` (default 24h) with no decision —
  the in-daemon replacement for the external vigia. `MAQUINISTA_DECISION_POLL`
  (default 10s, same pass family as sync/dispatch) sets the cadence. Reject
  uses the shared `pipeline.RejectRef` guarded
  `pending_approval → rejected` transition; Telegram `/reject` +
  in-topic `reject <ref> [reason]` and GitHub PR `reject` / `maquinista
  reject` route through the same arm. (The gateway decision verbs live in
  the separate `internal/pipeline/decision.go`, MAQ-433.)
- **`maq-vigia-stalled`** (`internal/doctor`) — the doctor's state-vs-artifact
  and stalled-task sweep (MAQ-321/MAQ-429), registered as a native job instead
  of a separate external cron. The boot sweep still runs synchronously before
  the job's first tick; the sweep itself remains card/notify-only and
  idempotent per finding.

Every job runs under panic recovery and records attempt + outcome
(`last_ok_at` / `last_error` / `runs_total`). A job that ticks but keeps
failing is stale from its last success, not healthy. All transitions stay
guarded single-writer transitions, so an overlapping fallback tick is
idempotent.

### Ready-to-merge silence belt (MAQ-318)

The merge enqueue pass skips `ready_to_merge` tasks with an empty
`pr_url` — by design, and invisibly: the MAQ-293 incident left a
merged-ready task linked to nothing for 6+ hours with zero logs. The
dispatch loop now runs `readyNoPRAlertPass` (in `readyalert.go`, after
the merge-enqueue and ghost-backfill passes so both read post-repair
state): any task stuck in `ready_to_merge` with no recorded `pr_url`
past 15 minutes gets one ⏳ one-liner on the Pipeline topic per
ready_to_merge STINT.
The stint anchor is the newest `open_pr` intent's `created_at` (written
in the same tx as the flip), falling back to the newest non-marker
task_context row, then task creation; the exactly-once claim is the
parkfanout marker shape (INSERT of the anchor as a 'readynopr'
task_context row), so a new stint re-arms. Notify-only by design —
recovery is operator work (`tasks set-pr`) or a merge-leg re-arm.

## TODO

- fixer re-claim loop: **shipped (EX-04)** — see "Fixer pass" above; round
  cap + fixer watchdog included
- merge mode: **shipped (EX-05)** — see "Merge mode: gh" above; enqueue
  pass, rebase + CI gate, approve-verb override included
- merger conflict leg: **shipped (MAQ-15)** — merger-agent episodes on
  rebase conflicts; see the Conflicts bullet in "Merge mode: gh"
- Telegram plumbing: **shipped (EX-06)** — synthetic notifier agent,
  Pipeline topic, merge lifecycle notes; approve comment verbs (MAQ-11)
  extend it, see "Comment actions" above
- comment actions: **shipped (MAQ-11)** — see "Comment actions" above;
  park/rerun/retry verbs are follow-ups once approve proves the pattern
- worker spawn wiring: **shipped (EX-07)** — see "Task scheduler" above;
  task-scheduler in `orchestrator start`, ensureTaskWorker → SpawnFresh


### Visual evidence gate (MAQ-376)

> **DISABLED 2026-12-22 (ADR-0030 interim).** The blocking gate described in
> the second half of this section is removed from the pipeline: the capture
> step it depends on does not work end-to-end (no browser in the guest
> rootfs, per the ADR-0021 credential wall) and it produced the MAQ-389
> escape instead of reviewable evidence, parking UI PRs indefinitely. UI
> PRs currently merge on the quality gate alone. The `make e2e-visual*`
> targets below remain as MANUAL tooling; a reviewer leg is told NOT to run
> them or publish evidence. Re-introduction of a hardened gate rides on the
> pipeline-owned capture stage (ADR-0030, VE cards).

The UI slice (`maquinista-ui/**`) has a second gate: a PR touching it must
carry reviewable visual evidence. `make e2e-visual` captures the twelve
dashboard routes (including `/tasks/[id]`) in both Playwright projects, compares them to the committed
baselines under `maquinista-ui/tests/e2e/__screenshots__/`, and writes
`maquinista-ui/tests/e2e/.artifacts/<sha>/visual-manifest.json` (one row per
route/viewport with `ratio` + `status`, the `ui_tree` source digest the run
proves, plus optional flow videos). The `ui_tree` digest covers the
`maquinista-ui` source tree with `.artifacts/` and `__screenshots__/` excluded,
so later evidence publishes cannot invalidate the manifest that produced them.
Only the explicit `make e2e-visual-update` target writes
baselines; a normal run never updates them. The producer verifies the full
12-route × 2-project matrix after Playwright and fails on a missing fixture
rather than skipping routes to a false green. The initial baseline PNGs are
bootstrapped by an explicit update run and committed for review; until that
bootstrap exists, `e2e-visual` stays out of `make ci` so a clean checkout
without baselines cannot fail spuriously.

`make e2e-visual-report` appends/replaces the PR body's `## Evidence` section,
embeds the manifest as a base64 `<!-- visual-manifest:... -->` marker, and
commits the changed/new screenshots, diffs, flow videos and referenced
baselines it links to on the PR branch (raw URLs render inline; `--no-publish`
keeps the body inspectable without moving the branch). The report refuses an
older artifact run for HEAD so pre-commit evidence cannot be published after a
later UI change.
The reviewer prompt no longer names the marker as required input: while the
gate is disabled, UI diffs are judged on the code diff alone and reviewer
legs are instructed not to run `make e2e-visual*` or edit the PR body to
publish evidence (that instruction shipped with the gate in
`internal/pipeline/visualevidence.go` and its dispatch prompt block — both
removed 2026-12-22; `ProcessMergeGH` no longer parses the PR body for the
marker, and `parkGateFailure` no longer has a `visual` step label).

## Operator quick actions (MAQ-445)

Human-actionable origin cards (pending_approval / changes_requested / failed)
carry the same parameterless verb set on both surfaces: approve, resolve,
investigate, snooze (fixed 24h), repair card, Linear link. The origin
projector writes the Telegram inline keyboard into `agent_outbox.content`
(`buttons`); the dispatcher renders it as `reply_markup`. The dashboard task
view reads `GET /tasks/{id}` and posts `POST /tasks/{id}/actions/{verb}`
(gateway scopes `tasks:read` / `tasks:act`, audited like every dashboard
call). Both channels call `pipeline.ExecuteOperatorAction`: it re-reads the
task before acting, binds the rendered card to one episode (Telegram embeds a
short `status_since` token in callback data; the dashboard sends
`expected_status_since`), rejects a stale status/episode with
`ErrOperatorActionStale` before claiming anything, claims the
`task_operator_actions` decision key (identical bursts collapse), runs the
guarded state-machine transition, and journals the actor/task/verb/result.
`force_merge` is deliberately absent from the catalog: only the dashboard
offers it behind a confirm dialog, never the Telegram one-tap surface. It is
offered for `changes_requested` (lift + merge) and `ready_to_merge` (merge),
not for `pending_approval`, where a force only accepts the current head.

Snooze is a deferral with real consumers: `tasks.operator_snoozed_until`
hides the task view's decision verbs, filters the dashboard Operator queue,
and pauses the origin projector (the event stays owed in the ledger, so a
transition missed during the window is delivered after expiry). The status
trigger clears the timestamp on every status change, so a fresh parked
episode never inherits the previous episode's quiet window.
