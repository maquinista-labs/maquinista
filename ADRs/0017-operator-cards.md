# ADR-0017: Operator cards — human-action tickets get a type, a channel, and a view

- **Status:** Accepted — decided with the owner 06/12/2026 (found the same day; see Context for the incident that forced it).
- **Date:** 2026-12-06
- **Deciders:** repo owner
- **Scope:** `internal/pipeline` (bridge tick: new operator-watcher leg), the Linear
  label surface for team MAQ, Telegram topic provisioning, the dashboard
  (Go side + Next.js view), docs (`arch/pipeline.md`, maquinista-ops ticket
  authoring). Extends ADR-0005 (ticket pipeline) and ADR-0014 rev5
  (validate-first); leans on ADR-0016 R-00/R-01 (labels ride the Linear
  intake query). Supersedes nothing.
- **Companion:** implementation chain **OC-1 / OC-2 / OC-3** filed under this
  ADR (umbrella [MAQ-72](https://linear.app/brisaai/issue/MAQ-72)).

## Context

Validate-first (ADR-0014 rev5) made **gate cards** a recurring species on the
board: every phase gate is walked by a human, not built by the bridge. The
pencil convention that grew around them — file the card **without** the
`pipeline` label and write "OPERATOR CARD, bridge must NOT claim this" in the
body — is real but entirely **tacit**. Nothing in the system enforces it,
surfaces it, or even remembers it.

On 06/12 the convention failed silently for the first time in an observable
way:

- [MAQ-60](https://linear.app/brisaai/issue/MAQ-60) (P0 premise gate, the
  operator card gating MAQ-61) sat in **Todo** all morning with zero system
  interaction.
- That is correct behavior with a terrible failure mode: intake filters
  `state = Todo AND label = "pipeline"` (`internal/pipeline/linear.go:113-127`,
  locked by `linear_test.go:88`, documented at `provider.go:77`), so a card
  without the label is **invisible to the machine by construction**.
- No channel announced it, no type distinguished it, no dashboard view showed
  it. It was discovered **by hand** during a session board audit — the exact
  "silent card" class the pipeline was built to eliminate.

The failure mode is structural, not a one-off: every future validate-first
gate (ADR-0014 P1..P5, ADR-0016 phases) files another operator card. Cards
that need human action need to be **first-class**, not a prose convention.

## Decision

Cards that need human action get three things: **a type**, **a channel**, and
**a view**.

### 1. Type — the `operator` label (Linear, team MAQ)

- `operator` is a first-class ticket marker, **mutually exclusive** with
  `pipeline`: a card is either machine-claimable or human-actioned, never both.
- Convention becomes law: a gate/operator card **MUST** carry `operator`
  (never "unlabeled + body disclaimer"). Documented in `arch/pipeline.md` and
  maquinista-ops ticket authoring; the anomaly guard (§4) enforces it.
- Intake semantics are **untouched** — the bridge still claims
  `Todo + pipeline` only. `operator` never makes a card claimable.
- Retro-fit: existing operator cards get the label on adoption (first one:
  MAQ-60).

### 2. Channel — the "Operator queue" topic (maquinista Telegram group)

- A dedicated **forum topic** in the maquinista group, provisioned by the
  watcher (topic-provisioner path) if missing.
- A new **operator-watcher leg** rides the existing bridge tick
  (`internal/pipeline`, alongside intake) and posts, as the pipeline notify
  agent (`notify.go` `NotifyAgentID`), into that topic:
  - **queue-entry**: card flips into an active state (`Todo`) or gets
    `operator` while active → announce ID, title, link, the one-line ask;
  - **aging re-ping**: card queued > 48 h without state change → re-ping;
  - **closure**: card → Done/Cancel → one closure line (the topic reads as a
    ledger of human debts).

### 3. View — "Operator" page in the dashboard

- A dedicated dashboard view answering one question: **what do I owe the
  machine?** Active operator cards sorted by age — ID, title, Linear link,
  age, last event.
- Reads the **local mirror** (Postgres), never the Linear API from the
  dashboard — same doctrine as every other dashboard read. Label stamps land
  via the intake/provider label lineage (ADR-0016 R-00 spike: labels ride the
  intake query; R-01: provider Labels) and the watcher sync.
- Empty state is explicit and proud: **"no human action pending"**.

### 4. Anomaly guard — unlabeled cards must never be silent again

The watcher also flags the root failure mode: `state = Todo` with **neither**
`pipeline` **nor** `operator` (older than a grace window) → posted to the
Operator queue as an anomaly ("unclaimed, untyped card — file it as pipeline
or operator"). This turns MAQ-60's silent morning into an impossible state.

## Rows → tasks

| # | Row | Budget | Depends on |
|---|-----|--------|------------|
| OC-1 | `operator` label: semantics + docs (`arch/pipeline.md`, maquinista-ops) + retro-tag MAQ-60 | S (~½ d) | ADR-0016 R-01 (provider Labels) |
| OC-2 | Operator-watcher leg + "Operator queue" Telegram topic + anomaly guard | M (~2 d) | OC-1 |
| OC-3 | Dashboard "Operator" view (Go endpoint + Next.js page, mirror read) | M (~2 d) | OC-1 |

## Consequences

- The validate-first discipline becomes operationally safe: filing a gate
  card no longer depends on a human remembering to look at the board.
- `operator` joins `pipeline` as the only two *queue-class* labels on team
  MAQ; `profile:*`/`plan-gate` remain orthogonal.
- Budget: ~4–5 d across OC-1..OC-3. First live validation of the whole chain
  is free: the retro-tagged MAQ-60 is already sitting in Todo when OC-2
  lands — the watcher's very first queue-entry announcement.
- Non-goals: no change to intake claim semantics; operator cards are never
  bridge-claimable; Linear stays the source of truth (dashboard view is a
  read-only mirror).

## Alternatives rejected

- **Linear native issue type** — per-team types are clumsy over the API and
  labels are already the intake mechanism; a second queue-class label rides
  existing plumbing (R-00/R-01) for free.
- **DM the operator directly** per card — noisy, no shared queue, no ledger;
  the group topic is visible to every operator of the box.
- **Dashboard-only** — a view is pull; the gap WAS silence, so push
  (Telegram) is the load-bearing half, the view is the glanceable half.
  Both ship, neither substitutes the other.

## Amendment — the heal queue (MAQ-221, 2026-12-07)

Otavio's rule after MAQ-219: doctor findings are picked up and fixed by
maquinista agents themselves — "I will not do it manually". Doctor filings
migrated from the human-actioned `operator` queue to a machine-claimable
`heal` queue: same filing shape (Todo placement + label + Done closure on
heal), plus a board priority (High), and the bridge intake claims `heal`
cards like `pipeline` tickets — as healer-role tasks at priority 7,
routed to the dedicated pipeline-healer soul (migration 048).
`operator` remains the queue class for legacy human-actioned cards
(MAQ-219 stays open until the deterministic heal lands); label
mutual-exclusion and the R-00/R-01 plumbing are unchanged. The
deterministic tier — doctor attempts sanctioned respawn before filing,
with an attempts counter on operator_cards — is a follow-up.

## Amendment — doctor tier-1: the deterministic heal seam (MAQ-273, 2026-12-07)

The follow-up above landed, in registry form (the card is now the
ESCALATION path). The daemon doctor consults a deterministic heal registry
(`internal/heal`) before filing: a KNOWN finding is fixed in place and
logged as evidence in the daemon log — no card, no agent spawn. Card
filing is a scarce resource (the 07/12 `USAGE_LIMIT_EXCEEDED` free-plan
quota made retries burn every sweep while slots were exhausted), so only
unknown or persistently recurring findings reach the queue.

- **Registry contract:** typed findings (`heal.Finding`, routed by kind)
  map to at most one fix per kind. Fixes are idempotent and guarded by the
  same r1-suicide contract as the healer soul (migration 048): a fix never
  restarts/redeploys the orchestrator hosting it and never touches
  anything outside the finding's own rows. The guard is structural — the
  package carries no process surface at all (test-enforced). First
  registry entry: `requeue_dead_inbox` (the storm class — dead prompt rows
  requeued to `pending`, the stock delivery machinery retries them).
- **Attempt counter:** `heal_attempts` (migration 050) counts applied
  auto-heals per (finding kind, dedup key) with a JSON history; after
  `MAQUINISTA_DOCTOR_MAX_AUTO_HEALS` (default 3) attempts with the finding
  still detected, exactly ONE heal card files with the history embedded in
  `operator_cards.metadata` (`{auto_heal: ...}`) and mirrored into the
  card body — the spawned healer starts from history instead of blind
  retry 0. A finding with no registry entry skips tier-1 and files
  immediately; the counter resets when the finding stops being detected.
- Intake claim semantics, label mutual-exclusion, and the R-00/R-01
  plumbing remain unchanged; the heal card is still the tier-2 contract
  this ADR's heal-queue amendment defines.
