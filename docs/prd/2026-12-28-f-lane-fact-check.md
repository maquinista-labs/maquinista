# F-lane fact-check and re-rank proposal (MAQ-500)

- **Date:** 2026-12-28
- **Task:** [MAQ-500] Product-lane fact-check: re-verify F0/F1/F4/F5 candidates, propose re-rank
- **Decision owner:** repo owner (this document only proposes an order)
- **Evidence HEAD:** `680be98` ([MAQ-492] guest proof toolchain), with `origin/main`
  history fetched through the git relay.
- **Read this first:** the sandbox has no Linear credential and the egress
  policy refuses `api.linear.app` (CONNECT 403). There is also no DB/gateway
  connection in the guest. Therefore:
  - Linear state below is **repo-derived** from the merged commit/PR that
    closes each card. It should read `Done` on the live board; the owner
    should confirm it.
  - The "live board" cross-check is the **engine admission contract as coded
    at HEAD**, not a snapshot of production rows. The sandbox cannot read the
    board or the `promotions` / `bridge_heartbeat` tables.

## 1. What is being re-verified

The MAQ-380 PRD ranking (2026-12-18) sequenced the shortlist as:

1. F0 invite pilot (MAQ-384)
2. F-5 membership foundation (MAQ-383)
3. F1 tenant seam + onboarding (MAQ-385)
4. F-4 artifacts (MAQ-382)

That ranking predates the post-18/12 wave: M1/engine-owned admission
(MAQ-478, MAQ-482, MAQ-483), chain edges (MAQ-480), membership substrate
(MAQ-383), coordinator/origin work (MAQ-441/442), operator task actions
(MAQ-445), the guest-trust/proof wave (MAQ-470/494/495), and the 28/12
guest-toolchain work (MAQ-492). This note checks whether the four PRD lanes
still deserve the same order.

## 2. Per-card findings

### MAQ-384 — F0 invite pilot

**Current card state (repo-derived):** Done. The card was implemented by
commit `3308dbb` / PR #214, which added `docs/pilot-f0-invite.md` and tied it
to ADR-0009 and the box-side runbook.

**What already exists in the repo**

- `docs/pilot-f0-invite.md`: cohort definition (wave 1 = 5, ceiling 10), the
  F0-G1…G11 + G3b gate table, first-invite runbook, feedback loop, adoption
  baseline, limitations and pause conditions.
- `docs/pilot-onboarding.md`: the box-side operator runbook (allowlist, repo
  binding, session cap, ledger, offboarding).
- The F0 plan correctly states that it is **prep only**: no product code is
  introduced by MAQ-384.

**Spec freshness vs current HEAD**

- The **plan is still structurally current**: F0 remains a hand-managed
  cohort with no new infrastructure and no self-serve signup.
- Several gate findings from 18/12 are now stale in F0's favour:
  - A task view now exists at
    `maquinista-ui/src/app/(dash)/tasks/[id]/page.tsx` (MAQ-445), with
    status, task actions and a decision log. It does **not** show the
    reviewer verdict or run log, so F0-G5 is narrowed but not closed.
  - Membership identities (`users`, `dashboard:<username>` rows) and the
    router identity mode now exist (MAQ-383), which makes the F0-G2
    per-pilot credential path implementable without inventing a second
    credential store.
  - Dashboard quick actions and the Operator / Inbox pages (MAQ-445,
    MAQ-474, MAQ-477) improve the operator surface the pilot uses.
- Still stale/blocking:
  - The web composer still sends only text
    (`maquinista-ui/src/components/dash/composer.tsx`); the gateway still
    receives no verified operator identity on that path, so F0-G7
    (per-user attribution) remains an open instrumentation gap.
  - Web repo scoping is still Telegram-id keyed (`config.MayAccessRepo` /
    `USER_REPOS`), so F0-G3b remains an accepted risk for F0 and a real
    constraint for F1.
  - F0-G5's decision (accept PR+Linear+notification vs add a verdict view)
    is still unmade; the new task page does not decide it.
- The engine-owned admission change does **not** invalidate F0's first-card
  path. F0 files a card directly into `Todo`; `ValidateIntakeIssue` only
  requires a machine queue label (`pipeline` or `heal`). The newer
  `ValidateBacklogIssue` gate applies to Backlog promotion, not to this
  operator-mediated first card.

**Hard blockers**

Operational, not architectural: F0-G1 live public/auth gate, F0-G2 per-pilot
credentials, F0-G3 live guard re-run, F0-G4 web-origin end-to-end dogfood,
F0-G5 verdict-surface decision, F0-G6 notification test, F0-G7 attribution,
F0-G8/G9/G10 setup and sign-off. None requires new product code except the
optional F0-B verdict view.

**Do the PRD trigger assumptions still hold post-M1?**

Yes. F0's assumptions were "no new infra", "web app first", and "cheapest
evidence before membership/onboarding investment". All three still hold. The
engine now runs the queue, but F0 deliberately stays operator-mediated.
The main change is that F0's verdict story can lean on the new task page plus
PR/Linear notifications; it no longer needs to wait for a new route before
choosing F0-A.

---

### MAQ-383 — F-5 membership foundation

**Current card state (repo-derived):** Done. Commit `d0780a7` / PR #216 added
the membership substrate.

**What already exists in the repo**

- Migration `061_membership_foundation.sql`: `users` (human/agent identity,
  Telegram id, operator link), `agents.owner_user_id` with `owner` default,
  backfill from owner bindings, and a trigger keeping the canonical edge in
  sync on owner-binding writes.
- Router/gateway identity mode: the router verifies the session username,
  forwards `X-Maquinista-Identity`, and signs it with
  `ROUTER_IDENTITY_SECRET`; the gateway verifies the HMAC before auditing it
  (`arch/router.md`, `arch/gateway.md`, `arch/dashboard.md`).
- `agents.owner_user_id` is used by the session cap path
  (`routing.ResolveAgentOwner`), closing the old "no user_id column" defer.

**Spec freshness vs current HEAD**

MAQ-383 landed the **substrate**, not the whole F-5 PRD. The PRD's remaining
scope is still absent:

- No per-user authorization/scoping of dashboard reads, inbox/outbox, tasks,
  artifacts or channels. The identity header is audited, not used as an
  authorization principal.
- No membership operations for reassigning ownership; ownership is
  deliberately sticky.
- `channel_members` exists from the S-1b channel schema, but membership is
  not enforced as the product boundary.
- Cost-ledger attribution was deliberately left on the old turn-time rules;
  that is correct for the substrate PR but still an F-5 decision.

**Hard blockers**

No security/technical blocker to the remaining F-5 work, but it needs an
explicit authorization model before it can be called done. That is a design
blocker, not a missing ability. F-6 permissions/vault remain gated by their
ADR-0012 trigger (T2 partial → grant ADR → S-5a).

**Do the PRD trigger assumptions still hold post-M1?**

The PRD's reason for F-5 being before F1 was: *"a web-app-first multi-user
product cannot onboard a second real user without `users`, ownership and
identity."* That prerequisite is now present. F1's spec explicitly keeps
multi-tenant isolation out of scope and only needs this substrate. Therefore
**F-5 no longer blocks F1** — the remaining F-5 work can follow the identity
requirements F1 actually discovers.

---

### MAQ-382 — F-4 artifacts / presentations

**Current card state (repo-derived):** Done. Commit `6f27102` / PR #213 landed
the S-1a viewer falsifier and the opt-in hosting seam.

**What already exists in the repo**

- `internal/artifact` (`artifact/v1`, publish contract, 8 MiB cap, stable
  `(agent_id, slug)` update key, durable id/url stub), CLI publish command,
  gateway viewer and `GET /hosted/{slug}` hosting seam.
- CSP-sandboxed viewer (`sandbox allow-scripts`, opaque origin, no network),
  dashboard artifact panel, unit/Playwright coverage; falsifier verdict in
  `plans/maq382-artifact-falsifier.md` is **PASS on the viewer contract**.
- Hosting is off by default (`MAQUINISTA_ARTIFACT_HOSTING`); the viewer works
  without it.

**Spec freshness vs current HEAD**

The shipped piece is the **S-1a slice**, not the full F-4 PRD. Still absent:
data-backed app records with a draft→publish lifecycle, workspace-scoped
URLs, a durable hosting decision, deck features (hash routing, present mode,
PDF export), and ownership/scoping for artifacts. F-4 remains a
"viewer-first, full PRD later" lane.

**Hard blockers**

- Ownership/tenant scoping for artifacts is undefined until F-5/F1 settle
  their authorization model.
- Hosting is an explicit deployment decision, not a code blocker.
- No full F-4 PRD exists yet.

**Do the PRD trigger assumptions still hold post-M1?**

Yes. At ranking time T1 had fired (Laze public surface) and T2 was partial
(public Apps/Vault surface), which is why F-4 was re-scoped rather than
promoted. No post-18/12 commit changes those triggers. F-4 is still not
required for the Linear → card → PR loop, and S-1a remains independent of the
rest of the queue.

---

### MAQ-385 — F1 onboarding

**Current card state (repo-derived):** Done. Commit `b22ba53` / PR #215 landed
the Rev 6 spec and the ONB-01…ONB-08 implementation-card ledger.

**What already exists in the repo**

- `.specs/features/f1-onboarding/spec.md`: single active Linear connection,
  OAuth/state/PKCE, server-side credential storage, board bootstrap, repo
  allowlist, agent binding, first-card write through the existing
  `TicketProvider`, durable onboarding events, web vs notification surfaces,
  failure modes.
- `.specs/features/f1-onboarding/tasks.md`: ONB-01…ONB-08 with dependencies,
  scope and acceptance/proof expectations.
- This is **spec only**. There is no `internal/onboarding` package, no
  `ticket_connections` migration, no `TicketConnector`/`TicketIssueWriter`,
  and no OAuth route at HEAD.

**Spec freshness vs current HEAD**

The spec is still directionally sound but predates several current facts:

- It says the repo has no user accounts/identity; MAQ-383 now supplies
  `users`, `agents.owner_user_id`, and router identity mode. F1 remains
  single-deployment and should say it *uses* that substrate without claiming
  multi-tenancy.
- It describes the provider as constructed from a static env key; that is
  still true, so ONB-02/ONB-06 remain valid.
- It says the first-card path is unstated; the engine now documents intake
  (`Todo` + queue label) and Backlog admission separately. ONB-08 must state
  that F1's first card enters `Todo` through the writer and is not dependent
  on `MAQUINISTA_PROMOTE`.
- It predates native chain edges (MAQ-480). F1 does not need chain relations
  for a first card, but the board-readiness/walkthrough should not assume
  prose ordering.
- It predates the task view (MAQ-445) and needs to choose it explicitly as
  the progress/verdict surface instead of saying no web task route exists.

**Hard blockers**

- No Linear OAuth app/client credentials or redirect registration in the
  deployment.
- No credential-at-rest key / encryption decision implemented in the
  deployment.
- ONB-01…ONB-08 are not filed/worked (the spec is the only artifact).
- Full user authorization remains out of scope, which is acceptable for F1's
  single-deployment contract but must be explicit in the onboarding UI.

**Do the PRD trigger assumptions still hold post-M1?**

The important one has **changed**: F1's dependency on F-5's user/owner
substrate is now satisfied. The remaining F-5 PRD work is not a prerequisite
for F1 as specified. The linear-connection and board-readiness assumptions
are unchanged; engine-owned admission makes the first-card handoff more
predictable, not less.

## 3. Live-board / engine-admission cross-check (28/12)

At HEAD, the engine can admit:

| Shelf | Shape | Admitted today? |
|---|---|---|
| Todo intake | `Todo` + `pipeline` or `heal` label | Yes; missing priority is self-healed at the default. `ValidateIntakeIssue` does not require the full spec. |
| Backlog intake | `Backlog` + `pipeline`, p1/p2, Problem/Acceptance criteria/Out of scope, ≥500 chars | Only when `MAQUINISTA_PROMOTE=on` (M0 code default is **off**), the claimable intake is empty, capacity/burst/repeat-window allow it, and no leg-path hold is active. |
| Backlog idle-fill | Same as above at p3 | Only after the empty-intake window (`MAQUINISTA_PROMOTE_IDLE_FILL`, default 30m). |
| Chain successors | Backlog card with native `blocked by` relations | The last blocker must be `Done` (or its mapped task `done`); `Canceled` does not satisfy; unreadable/cyclic graphs fail closed. Successors enter the same pass after the blocker reaches Done. |
| Deliberate shelf | p4 | Never auto-admitted. |
| Untriaged | p0 | Never auto-admitted; p0 is "not triaged", not a chain hold. |
| Unlabeled | no queue-class label | Never admitted. |

Practical consequence for this re-rank: **a lane is not "admitted" merely
because it is written down.** Any F-lane card that moves back to Backlog must
carry a machine label, a real p1/p2/p3 priority, and the three-section ready
spec. p1/p2 cards can be admitted as soon as capacity and the flag allow;
p3 only under idle-fill; p4/p0 never. The repo cannot prove whether the
production `MAQUINISTA_PROMOTE` flag and the M1 shadow window are live, so
the owner should confirm that before relying on automatic promotion. This
task is running, which proves admission works for at least one path, but it
does not prove the production flag state.

## 4. Re-rank proposal (for the owner, not applied)

**Recommended order: F0 → F1 → F-5 → F-4.**

1. **F0 invite pilot (MAQ-384) — keep first.** Still the cheapest evidence
   and still no new product code; most of its gates are operational checks
   that can be cleared in one operator pass, and the new task view/identity
   work narrows two of the old gate findings. It is the only lane that
   validates the cost/demand thesis before more product surface is built.
2. **F1 onboarding (MAQ-385) — move up from third.** Its stated F-5
   prerequisite is now satisfied by the membership substrate, and its spec
   is ready to turn into ONB-01…ONB-08; it is the core web-app-first promise
   and now has no upstream lane blocking it.
3. **F-5 membership (MAQ-383) — move down from second.** The substrate is
   already landed; the remaining work is authorization/scoping whose exact
   shape should follow F1's real identity requirements rather than block
   F1. Do not treat the merged S-4a substrate as the whole F-5 PRD.
4. **F-4 artifacts (MAQ-382) — keep last.** S-1a already shipped and passed
   its falsifier; the remaining deck/data-backed-app/durable-hosting work is
   not on the Linear → PR critical path and should wait for F1/F-5 ownership
   semantics.

### Card comment (ready to paste when the owner wants it)

> FACECHECK MAQ-500 — re-rank proposal (owner decision, not applied)
>
> Evidence: HEAD `680be98`; each card below is merged/Done by its implementing
> PR. Linear/board not readable from the sandbox, so live state is
> repo-derived.
>
> Recommended order: **F0 → F1 → F5 → F4**
>
> 1. F0 Invite Pilot (MAQ-384) — keep #1: cheapest evidence, no new infra;
>    gate findings are operational and two were narrowed by the new task view
>    and identity substrate.
> 2. F1 Onboarding (MAQ-385) — move to #2: its F5 user/owner prerequisite
>    landed in MAQ-383, spec is ready, and it is the core promise.
> 3. F5 Membership (MAQ-383) — move to #3: substrate is Done, remaining
>    authorization/scoping should follow F1's real requirements rather than
>    block it.
> 4. F4 Artifacts (MAQ-382) — keep last: S-1a viewer/falsifier already
>    shipped; remaining work is off the Linear→PR critical path.
>
> Engine admission today: Todo needs only a machine label; Backlog p1/p2
> needs `MAQUINISTA_PROMOTE=on` + Problem/Acceptance/Out-of-scope ≥500 chars
> + capacity; p3 only idle-fill; p4/p0 never. Owner to confirm production
> flag/M1 state.

## 5. Out of scope / one-writer statement

This document changes no card, priority, label, relation, or engine
admission/promotion config. It proposes an order for the owner to accept or
reject. No other card was edited. No F-lane was implemented.
