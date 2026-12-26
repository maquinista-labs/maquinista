# ADR-0033: Legible chain edges + successor-on-Done promotion — native Linear blocked-by relations gate `promoteBacklog`

| | |
|--|--|
| **Status** | Implemented (2026-12-26, MAQ-480). This design ADR merged as MAQ-479; the code half lives in `internal/pipeline/relations.go`, `promotion.go`, `bridge.go`, `linear.go` and migration `075`. |
| **Date** | 2026-12-24 |
| **Deciders** | Otavio (repo owner) |
| **Scope** | In: how a chain order is represented on the board, how `promoteBacklog` (ADR-0023) reads it, the blocked guard on automatic admission, and the migration of VG-4/VG-5 off manual `p0`. Out: any code change, the VG-4/VG-5 cards themselves, `promoteBacklog` implementation (ADR-0023's impl card), triage/priority policy (G9), the internal `task_deps` DAG. |
| **Depends on** | ADR-0023 (backlog promotion in the engine), ADR-0006 (`TicketProvider` seam), ADR-0017 (queue-class labels) |
| **Related** | ADR-0031 (VG chain origin), ADR-0026 (scheduled tasks reuse `promoteBacklog`), `arch/pipeline.md` §Intake / §Mirror |

## Context

The VG chain (MAQ-471 → MAQ-472 → MAQ-473) is currently expressed twice, both
outside the machine:

1. as prose in the card bodies ("depends on VG-3", "gated on the previous
   card"), and
2. as operator discipline — the successor is left at Linear priority `0`
   ("No priority", written as `p0`) with the understanding that a human will
   re-prioritize it when the predecessor is Done. The shorthand is **"p0 na
   mão"**: p0 is being used as a manual hold, not as its documented meaning.

Consequences: the engine cannot see the order; `promoteBacklog` (once
implemented) would treat every p2 chain member as independently eligible; and
Done → next-claim latency is bounded only by how quickly an operator notices
and edits the board. This is gap **G2** of the promotion-autonomy report. The
design half is this ADR; the code half belongs to the ADR-0023 implementation
card plus one G2 implementation card.

Two existing mechanisms are deliberately *not* reused:

- **`task_deps`** (migration 001/003) is the internal task DAG. It presupposes
  a `tasks` row, so it cannot express an edge between two Backlog cards that
  have never been claimed, and it is invisible on the board. G2 is a
  *board-edge* problem; `task_deps` remains the DAG for tasks that already
  exist.
- **Card-body parsing** looks cheap because the prose already exists, but it
  makes the machine's view of the order a function of free text. The current
  drift is the proof: prose did not hold the chain, operator discipline did.

## Options Considered

| Option | What | Effort | Verdict |
|--|--|--|--|
| A | Status quo — prose + manual `p0` | 0 | rejected: order is unreadable to the engine and Done→claim latency stays operator-bound |
| B | Parse card bodies for `Depends on:` / `Gated on:` with a hard gate (parse failure ⇒ not promotable) | S | rejected: the edge stays prose, invisible in Linear's relation UI; every wording change is a machine-visible event; and a malformed/absent marker silently becomes a permanent hold |
| C | **Chosen:** native Linear `blocks` / `blocked by` relations as the only machine edge; the engine reads the relation graph, fail-closed on any relation-read failure | M | chosen: first-class, legible in the Linear UI, provider-neutral behind the existing `TicketProvider` seam, and the hard gate attaches to a structured read instead of a regex |
| D | Hybrid — native relations canonical, body parsed as a fallback | M+ | rejected: two sources of truth reproduce the current drift; a body-only edge would either override or contradict the relation |
| E | Reuse `task_deps` as the chain store | S | rejected: needs a task row, cannot hold an unclaimed successor, and is not a board surface |

## Decision

### D1 — The edge is a native `blocked by` relation, and only that

A chain edge is the provider's native relation: **A blocks B** / **B is
blocked by A**. The engine consumes the `blocked by` direction: a card's
predecessors are its blockers.

- **Authoritative.** Only the native relation can hold a card. A body sentence
  like `Depends on: MAQ-471` is documentation; it is never parsed and never
  gates promotion. The authoring rule becomes: *if the order matters, draw the
  relation.*
- **Legible.** The edge appears in Linear's relation UI on both cards, so the
  chain is visible to the operator without reading bodies.
- **Provider-neutral.** The seam gains an optional relations capability
  (shape at implementation's discretion), roughly:

  ```go
  type IssueBlocker struct { ID, Key, State string; Done bool }
  type IssueRelations interface {
      // BlockedBy returns the blocker set for each requested issue.
      // ErrUnsupported means the provider cannot answer, not "no blockers".
      BlockedBy(ctx context.Context, issueIDs []string) (map[string][]IssueBlocker, error)
  }
  ```

  Linear implements it over its relation graph (`relations` /
  `inverseRelations`), resolving each blocker's workflow state. A provider
  without the capability returns `ErrUnsupported`; core never guesses.
- **Fail-closed.** The hard gate is on the *relation read*, not on a body
  parse: `ErrUnsupported`, a transport/auth error, an unreadable blocker
  state, or a cycle all mean **not promotable**. An empty blocker set is
  promotable only when the relation query succeeded. There is no code path
  where a failed read is interpreted as "unblocked".
- **One-time prose audit, not a runtime parser.** The migration converts
  existing body markers to relations. After that, a body marker without a
  native relation is an authoring defect; the intake/doctor audit may report
  it once, but promotion itself still reads only relations.

### D2 — Successor-on-Done is an engine rule in `promoteBacklog`

ADR-0023 already places `promoteBacklog` in the bridge tick after
`claimReady`. This ADR adds one eligibility guard and one ordering rule:

1. **Eligibility is unchanged plus unblocked.** A Backlog card is promotable
   only when it passes ADR-0023's existing gates (state, machine label,
   priority, readiness, repeat window, capacity) **and** every native blocker
   is satisfied. A card with no blockers is unblocked.
2. **Satisfied means Done.** A blocker is satisfied when the provider reports
   its issue in the canonical **Done** state, or when the issue's mapped task
   row is already `done` (local truth may be ahead of the board mirror).
   `Canceled` does **not** satisfy: it holds the successor with
   `blocker_canceled` so a human decides whether to remove the edge, revive
   the work, or cancel the successor. Any other state blocks.
3. **Same-cycle unlock.** The pass evaluates blockers against the current
   board/local state, then selects candidates. A card whose last blocker just
   became Done is therefore in the *same* pass's candidate set; there is no
   second "successor ticker". If capacity admits it, it moves Backlog → Todo
   in that pass.
4. **Claim ordering closes the latency bound.** `claimReady` runs before
   `promoteBacklog` in the tick. Worst case: Done lands just after tick N's
   claim; the successor is promoted in tick N+1 and claimed in tick N+2.
   **Target: Done → next claim ≤ 2 bridge ticks**, capacity permitting. If the
   pass is capacity-bound, the card stays eligible in Backlog with
   `hold_reason=no_capacity` and is promoted by the first tick with a slot.
5. **No silent promotion on an unreadable graph.** If the relation capability
   is missing or errors, the pass promotes **nothing** that tick and records
   `hold_reason=relations_unavailable` (once per episode on the Pipeline
   topic). This is the G2 hard gate: unreadable order is never treated as no
   order.
6. **Cycles are loud.** A cycle among blockers holds every member with
   `hold_reason=blocked_cycle` and emits one operator note; it never
   auto-promotes a cycle member.

The heartbeat counters from ADR-0023 grow by `blocked`,
`relations_unavailable`, `blocker_canceled`, `blocked_cycle`, and
`blocked_unknown` (deleted/missing blocker, unreadable state). The dashboard
liveness page renders them with the existing promotion counters.

### D3 — Migration path for VG-4 / VG-5 (MAQ-472 / MAQ-473)

The migration is an ordered operator runbook, not a code change. It happens
**after** the G2 implementation card is live; doing it earlier would leave p2
cards with no guard.

1. **Draw the edges first, while the cards are still held.**
   - MAQ-471 **blocks** MAQ-472.
   - MAQ-472 **blocks** MAQ-473.
   Use Linear's native relation UI/API. Do not rely on body text.
2. **Prove the guard reads them.** Run the promotion pass in dry-run
   (`MAQUINISTA_PROMOTE_DRY_RUN=1`). MAQ-472 must appear as `blocked` while
   MAQ-471 is not Done; MAQ-473 must appear as `blocked` while MAQ-472 is not
   Done. If the graph is unreadable, stop — do not proceed to step 3.
3. **Remove the manual hold.** Set MAQ-472 and MAQ-473 to a real priority
   (p2 unless triage says otherwise) and keep/ensure the `pipeline` label.
   Remove `p0` and any "wait for operator" instruction from the bodies.
   p0 is not a chain mechanism after this ADR (D4).
4. **Let the chain run.** With MAQ-471 Done, MAQ-472 is unlocked and promoted
   on the next pass; when MAQ-472 reaches Done, MAQ-473 is unlocked the same
   way. The only human action left is triage, not chain hand-off.
5. **Rollback.** If the G2 implementation must be rolled back to a pre-G2
   binary, restore p0 on the still-held successors **before** disabling it.
   Otherwise a pre-G2 promoter sees ordinary p2 cards and promotes them
   without the blocked guard. Relation data itself is harmless and should
   stay.

The same runbook applies to any future chain: relation → dry-run proof →
priority + label → body cleanup.

### D4 — `p0` semantics after G2

Linear priority `0` ("No priority") returns to its documented meaning:
**not triaged yet**. It is no longer a manual chain hold.

- A p0 card is still not promoted by ADR-0023's eligibility rule (which
  requires p1/p2), but that is a *triage gap*, not evidence that a chain is
  waiting.
- Chain waiting is represented by the relation and reported as `blocked`;
  there is no legitimate use of p0 as "predecessor not done".
- Triage policy for p0 (when to assign a real priority) is **G9**'s card, not
  this ADR. G2 only removes the overloaded meaning.

## Draft state-machine delta (for `arch/pipeline.md`; impl card merges)

This is the delta the implementation card should apply to the arch doc. It
names transitions in `arch/pipeline.md` terms; no behavior is implemented by
this ADR.

| Transition | Today | Delta under G2 |
|--|--|--|
| Board `Backlog → Todo` (`promoteBacklog`, ADR-0023) | state + machine label + priority + readiness + repeat window + capacity | **gain blocked guard**: every native blocker must be Done (or its mapped task `done`). Relation-read failure, canceled blocker, unknown blocker, or cycle ⇒ hold; never promote. Successor enters the same pass's candidate set. |
| Board `Todo → task ready` (`claimReady` / `claimIssue`) | queue-class label + worktree provisioning | **gain the same blocked guard** as defense in depth. A blocked Todo card stays Todo with no `tasks` row; it is not an error, it is held. |
| Board-driven re-entry (stale/non-live Todo mapping → fresh task) | provider `updatedAt` / grace window | **same guard**; re-entry never bypasses a blocked edge. |
| `failed` with `stop_reason=infra` → board `Backlog` → re-promotion | re-eligible for intake | **same guard on re-promotion**; an infra retry of a still-blocked card waits. |
| `tasks.ready → claimed` (task scheduler) | live-agent/lease guards | **unchanged**. A task row only exists after admission; `task_deps` remains the internal DAG and is not the G2 edge. |
| `ready_to_merge → done` (merge / mark-merged) | merge gates | **unchanged**. Completion is never blocked by G2; reaching Done is what *unlocks* the successor. |
| Explicit operator verbs (`requeue`, `approve --force`, board moves) | audited overrides | **unchanged**. The automatic admission path is guarded; an operator who deliberately moves a blocked card is overriding, and the transition audit records it. |

Intake section wording to merge: after `ValidateIntakeIssue`, a new
`ValidateUnblocked` (or equivalent) checks the provider's `blocked by` set;
failure/unsupported/unknown ⇒ the card is not intake this tick. Promotion
section wording to merge: the eligibility list gains "not blocked", and the
pass records the new hold reasons. The `arch/pipeline.md` TODO/ADR index
should point at this ADR until the impl card lands.

## Consequences

**Positive:** the chain becomes a first-class edge visible to both the
operator and the engine; successor promotion is deterministic and bounded at
≤2 ticks instead of operator-bound; `p0` stops carrying a second, undocumented
meaning; the hard gate is structural (unreadable graph ⇒ no promotion) rather
than a fragile prose parse.

**Negative / risks:** the engine now depends on Linear's relation API and its
state resolution; a provider without relations cannot use G2 and will hold all
promotion (fail-closed by design, but it is an availability risk on a new
tracker). Prose-only edges become invisible — mitigated by the migration audit
and the authoring rule. Cycles/canceled blockers need operator attention, by
design. The relation read adds board calls to the promotion pass; it is
subject to the same "only pay when a candidate can actually be admitted" cost
guard as ADR-0023.

**Revisit triggers:** Linear relation reads become rate-limited or unreliable
at the pass cadence ⇒ cache the graph for one tick or batch by team; a
provider needs G2 but has no native relations ⇒ design a provider-specific
adapter (body convention allowed *inside the adapter only*, still fail-closed);
operators keep using p0 as a hold ⇒ G9 priority-policy work moves up.

## Derived Cards

- **G2 implementation** (separate, gated on this ADR + the ADR-0023
  implementation card): relations capability in `TicketProvider`/Linear,
  blocked guard in `promoteBacklog` and `claimIssue`, hold counters, dry-run
  proof, and the `arch/pipeline.md` merge of the delta above. No code belongs
  to this ADR.
- **VG-4 / VG-5** (MAQ-472 / MAQ-473): the cards themselves are migrated by
  the D3 runbook; they are not re-authored here.

## References

- ADR-0023 — `promoteBacklog`, eligibility, capacity, heartbeat counters
- ADR-0006 — `TicketProvider` seam and optional capability extensions
- ADR-0017 — queue-class labels (`pipeline` / `heal` / `operator`)
- ADR-0031 — VG chain origin and derived cards
- ADR-0026 — scheduled tasks reuse `promoteBacklog`; their cards have no
  chain edges and are unaffected
- `internal/db/migrations/001_initial.sql`, `003_levante.sql` — `task_deps`,
  the *internal* DAG that G2 deliberately does not reuse
- `internal/pipeline/provider.go` — `Issue`, `ValidateIntakeIssue`, optional
  provider extensions (`IssueArchivalProbe`, `OperatorQueueSource`, …)
- `internal/pipeline/linear.go` — Linear GraphQL provider
- `arch/pipeline.md` §Intake, §Mirror, §TODO — where the state-machine delta
  is merged by the implementation card
