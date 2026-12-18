# PRD Priority Ranking — Web-App-First Product

- **Date:** 2026-12-18
- **Status:** Decision (owner-facing; feeds the next PRD cycle)
- **Owner:** repo owner
- **Sources:** [ADR-0009 Rev 6](../../ADRs/0009-grok-bot-coding-product-mvp-and-pricing.md#rev-6--web-app-first-pivot-the-owner-2026-12-18), [ADR-0012 trigger check](../../ADRs/0012-laze-benchmark.md#amendment--2026-12-18-revisit-trigger-check-t1-fired-t2t3-partial-t4-not-fired), ADR-0011 RT-01 (routines guardrails)
- **Companion PDF:** [`2026-12-18-prd-priority-ranking.pdf`](2026-12-18-prd-priority-ranking.pdf) (same ranking, vector diagrams)

## Decision in one line

Write PRDs in this order: **F0 invite pilot → F-5 membership → F1 onboarding → ST scheduled tasks → F-4 artifacts → F-3 loop guard.** **F-6 permissions and F-7 memory stay gated by their ADR-0012 triggers** and do not enter the PRD queue until those triggers fire. The ADR-0009 launch fases follow this queue in their own order: **F2 — Metering + billing**, then **F3 — Public launch**. ADR-0012's **F-3 A2A loop guard** is not ADR-0009's **F3 — Public launch**.

This is a **PRD sequencing decision**, not a build order. Some spikes (notably F-4's S-1a viewer falsifier) can run in parallel without a full PRD; the ranking decides where specification effort goes first.

## Why this order

| Rank | PRD | Source | Why here | Gate / dependency |
|---:|---|---|---|---|
| 1 | **F0 — Invite pilot (ADR-0009)** | ADR-0009 (Rev 6 keeps it first) | Cheapest evidence for the web-app-first pivot; measures real cost/task and demand before any membership schema. No new infra. | None. Pilot uses hand-managed accounts/allowlist. |
| 2 | **F-5 — Membership foundation (ADR-0012)** | ADR-0012 | A web-app-first multi-user product cannot onboard a second real user without `users`, ownership, and identity. Unblocks F1 and later F-6. | F0 evidence (or concurrent late-F0) |
| 3 | **F1 — Tenant seam + onboarding (ADR-0009)** | ADR-0009 | Turns "invited user with manual help" into "stranger goes repo URL → first PR without the owner touching the box." The core web-app-first promise. | F-5 |
| 4 | **ST — Scheduled tasks (ADR-0009 Rev 6)** | ADR-0009 Rev 6 | The next product differentiator after the core loop works: unattended runs on microVMs. Needs F-5/F1 identity, ownership, and quotas. | F-5 + F1 |
| 5 | **F-4 — Artifacts / presentations (ADR-0012, re-scoped)** | ADR-0012 (re-scoped) | Valuable Laze parity and a durable-URL differentiator, but not required for the Linear → PR loop. Full PRD waits; S-1a falsifier may run early. | F-5 for ownership; sequenced after ST; S-1a independent |
| 6 | **F-3 — A2A loop guard (ADR-0012)** | ADR-0012 | Cheap and useful, but not launch-blocking for the web-app-first loop. Agents only need it heavily once multi-agent channels/members are live. | Sequence after F-4; no technical gate; pull forward if A2A traffic shows loops |
| 7 | **F2 — Metering + billing (ADR-0009)** | ADR-0009 | Turns the F0 cost ledger into the chargeable MVP: subscription and/or usage-metered platform compute, never tokens. | F0 cost ledger; after F-5/F1 ownership |
| 8 | **F3 — Public launch (ADR-0009)** | ADR-0009 | Public signup and retention reporting, explicitly retained after the PRD queue. Distinct from ADR-0012's F-3 loop guard. | F2 metering; verdict guards + benchmark gate |
| — | **F-6 — Permissions / vault** | ADR-0012 (re-scoped) | Security-critical and now schema-shaped by Laze's public Vault page, but the follow-up grant-schema ADR and S-5a are prerequisites. | **Gated by T2 partial → grant-schema ADR → S-5a** |
| — | **F-7 — Memory seam** | ADR-0012 | No legal or stable API dependency yet; Siesta documentation exists but the repo still has no license. | **Gated by T3 (license + stable standalone API)** |

## Ranking diagram — dependencies and gates

```mermaid
flowchart LR
  F0["1 · F0 invite pilot (ADR-0009)"] --> F5["2 · F-5 membership (ADR-0012)"]
  F5 --> F1["3 · F1 onboarding (ADR-0009)"]
  F1 --> ST["4 · ST scheduled tasks (ADR-0009)"]
  ST --> F4["5 · F-4 artifacts (ADR-0012)"]
  F5 --> F4
  F4 --> F3["6 · F-3 loop guard (ADR-0012)"]
  F3 --> F2["7 · F2 metering (ADR-0009)"]
  F2 --> F3P["8 · F3 public launch (ADR-0009)"]
  F6["F-6 permissions / vault"]:::gated -. "T2 partial → grant ADR → S-5a" .-> F5
  F7["F-7 memory seam"]:::gated -. "T3: license + stable API" .-> F1
  classDef gated fill:#f6f6f6,stroke:#999,stroke-dasharray: 5 5,color:#555;
```

## Roadmap diagram — specification sequence

```mermaid
gantt
  title PRD sequence (indicative; each PRD gates its own implementation)
  dateFormat  YYYY-MM-DD
  axisFormat  %b %d
  section Core evidence
  F0 invite pilot PRD        :f0, 2026-12-19, 10d
  F0 pilot run + cost ledger :f0run, after f0, 21d
  section Identity + onboarding
  F-5 membership PRD         :f5, after f0, 7d
  F1 onboarding PRD          :f1, after f5, 10d
  section Product depth
  ST scheduled tasks PRD     :st, after f1, 7d
  F-4 artifacts PRD          :f4, after st, 7d
  F-3 loop guard PRD         :f3, after f4, 3d
  F2 metering PRD           :f2, after f3, 7d
  F3 public launch          :f3p, after f2, 10d
  section Trigger-gated
  F-6 permissions PRD        :f6, 2027-03-01, 7d
  F-7 memory seam PRD        :f7, 2027-03-01, 5d
```

Dates are illustrative. The hard constraint is the dependency chain, not the calendar.

## 1. F0 — Invite pilot (ADR-0009)

**Problem.** The web-app-first pivot is a positioning bet; before building membership and onboarding we need real users, real tasks, and a measured cost baseline.

**PRD scope.**
- 5–10 hand-invited developers, one repo each, BYOK model access, flash-class runner.
- Owner-managed accounts/allowlist; no self-serve signup yet.
- Web app as the pilot surface; Telegram optional for notifications.
- Manual or semi-automated cost ledger: wall-clock, VM time, storage, bandwidth per task/user.
- Capture where the single-user assumptions break (repo permissions, identity, notifications, approvals).

**DoD / falsifier.** Three external users each merge at least one PR; a per-task cost ledger exists; at least two users return for a second task. If pilot users will not tolerate the web surface or the cost per task cannot be bounded, stop before F-5/F1 and revise the thesis.

**Why not later.** Every later PRD prices or shapes itself around pilot evidence. Skipping F0 turns F2 pricing and F1 tenancy into guesses.

## 2. F-5 — Membership foundation (ADR-0012)

**Problem.** The current system has no real user identity: auth is an env allowlist, agents have no owner column, and the routing docs defer the user→agent link. A web-app-first multi-user product starts here.

**PRD scope.**
- `users` table and authenticated web identity; `agents.owner_user_id`.
- Humans and agents as `channel_members` (the membership universe from ADR-0012).
- Replace none/password dashboard auth with the real identity model.
- Tenant/user scoping for agent ownership, inbox/outbox visibility, and dashboard reads.
- Migration path that leaves the pipeline state machine untouched.

**DoD / falsifier.** A second user can sign in, own an agent, and use the web app without editing env vars or SQL; no cross-user inbox/agent leak in the dashboard. If membership cannot be added without touching pipeline state transitions, stop and write the tenancy ADR amendment before F1.

**Why before F1.** F1 onboarding is "a stranger creates an account, connects a repo, and runs a task." That sentence is impossible without F-5's user object and ownership.

## 3. F1 — Tenant seam + onboarding (ADR-0009)

**Problem.** Today a new user needs the owner to touch the box. The product promise is self-serve from repo URL to first PR.

**PRD scope.**
- Tenant/user scoping finalized; state machine unchanged.
- Web account → GitHub App install → repo picker → first task.
- Per-user BYOK vault (OpenRouter/z.ai/Claude keys or runner-CLI subscription auth), injected only into the owning user's microVM.
- microVM per session with default-deny egress; per-user audit log.
- Telegram identity link becomes an optional delivery binding, not a signup requirement.

**DoD / falsifier.** A stranger goes from repo URL to first PR without the owner touching the box. Run three unassisted onboarding sessions; if any requires owner intervention, the PRD is not done. If BYOK onboarding friction kills completion, test a guided provider-auth path before adding more surface.

**Depends on.** F-5.

## 4. ST — Scheduled tasks

**Problem.** Rev 6 makes unattended scheduled work a first-class product capability: the agent runs tasks without a live chat, on top of microVMs. Today scheduling exists as CLI substrate (`maquinista schedule` + `cron tick`), not as a product surface.

**PRD scope.**
- Per-user schedules (cron/interval) owned by a user and a repo/agent.
- Unattended execution on microVMs; no live chat session required.
- Run history, status, failure visibility, and notifications (web + Telegram delivery leg).
- Quotas and concurrency by plan; usage-metered compute where the plan allows burst.
- ADR-0011 RT-01 guardrails wholesale: 15-minute floor, per-user enabled cap (20), auto-off after 10 consecutive failures.
- Result routing: card update, PR, approval park, or notification.

**DoD / falsifier.** A scheduled task runs unattended for two weeks, survives a daemon restart, and failures are diagnosable without transcript archaeology. If schedules cannot be made restart-safe or quotas cannot be enforced, keep scheduling as an internal CLI feature and do not sell it.

**Depends on.** F-5 + F1 (ownership, credentials, isolation, notifications).

## 5. F-4 — Artifacts / presentations (ADR-0012, re-scoped)

**Problem.** Laze's public Apps page sets the parity target: agents publish data-backed apps with a draft→publish lifecycle, and the deck is the flagship presentation artifact. Our differentiator is durable URLs and a viewer that lives beside the work.

**PRD scope.**
- **Viewer-first slice (S-1a) unchanged:** agent publishes a self-contained HTML bundle → dashboard renders it in a sandboxed iframe → publish path writes the bundle + shareable URL stub.
- Data-backed app records with **draft → publish**, workspace-scoped URLs.
- Deck specifics: hash-routed slide navigation, present mode, PDF export.
- Hosting seam behind the viewer so hosting can be off while the capability remains.
- Durable URLs (Laze's artifact URLs proved ephemeral).

**DoD / falsifier.** S-1a proves agent-produced HTML can be safely sandboxed and the publish contract is stable; then one real deck and one data-backed app publish and render in the panel. If safe sandboxing or a stable contract fails, park hosting and ship only the local viewer.

**Why after ST.** Artifacts are high-value parity but not required for the Linear → card → PR loop. S-1a is cheap enough to spike earlier without a full PRD.

**Depends on.** F-5 for ownership; sequenced after ST; S-1a independent.

## 6. F-3 — A2A loop guard (ADR-0012)

**Problem.** Laze caps consecutive agent-to-agent messages per pair (12) and treats the cap as a loop. maquinista has A2A mentions but no per-pair guard; runaway pairs can burn compute and confuse humans.

**PRD scope.**
- Per agent-pair consecutive-message cap in `internal/a2a` delivery.
- Configurable cap, default 12; flag default on.
- Clear system message when a pair is paused; human can resume.
- No new tables; delivery-layer enforcement.

**DoD / falsifier.** A synthetic 12-message loop stops without dropping a normal multi-agent handoff. If the guard blocks legitimate long handoffs, make the cap per-task configurable rather than disabling it.

**Why last.** Cheap but not launch-blocking. Pull forward only if A2A traffic shows real loops or multi-agent channels go live before ST/F-4.

## 7. F2 — Metering + billing (ADR-0009)

**Problem.** The MVP is not chargeable until the F0 cost ledger becomes a pricing and metering surface. Tokens stay BYOK; the platform meters compute only.

**PRD scope.**
- Monthly subscription tiers plus usage-metered platform compute (wall-clock, VM size/time, storage, bandwidth).
- Cost attribution per user/task from the F0 ledger; quotas and concurrency by plan.
- Checkout and invoicing rails (currency decided at the F2 pricing ADR).
- No token billing anywhere in the meter.

**DoD / falsifier.** First $ collected; measured infra cost per active user within ±20% of the tier formula. If the cost ledger cannot attribute compute per user/task, stop before public launch and keep the pilot hand-billed.

**Depends on.** F0 cost ledger; F-5/F1 ownership.

## 8. F3 — Public launch (ADR-0009)

**Problem.** Public signup turns the invite-only product into the launch surface. This is ADR-0009's **F3 — Public launch**, not ADR-0012's **F-3 A2A loop guard**.

**PRD scope.**
- Public signup and pricing ladder live, with the F2 subscription/meter mix.
- Reviewer-quality guards: temporal verdict guards + benchmark gate (ADR-0007).
- Second runner tier GA; per-task OTel cost tracing.
- Weekly cohort retention reporting.

**DoD / falsifier.** Public signup is open and weekly cohort retention is reported. If retention collapses or reviewer quality is not gated, keep signups capped and do not call it a launch.

**Depends on.** F2 metering live; verdict guards + benchmark gate.

## Trigger-gated: F-6 — Permissions / vault

Do **not** start the F-6 PRD until the ADR-0012 trigger check's T2 moves from partial to a usable grant schema target and the follow-up grant-schema ADR is written.

**Re-scoped target (from the public Vault page):**
- Grant rows keyed on **agent + connection + requester**.
- **Four access levels** (not a boolean), with existing auto/always-ask/never semantics mapped onto them.
- **Placeholder-proxy-swap:** real credentials never enter the sandbox; the egress proxy swaps a placeholder at request time.
- **Identity-follows-requester:** evaluation uses the requesting human's identity, not the agent owner's.
- Enforced at routing + a2a + dashboard API; env flags remain fallback during migration.

**Gate:** T2 partial → grant-schema ADR → S-5a. If the schema is not settled, building permissions is a security liability.

## Trigger-gated: F-7 — Memory seam

Do **not** start the F-7 PRD until T3 fires: Siesta publishes a standalone API **and** a usable license. Today the standalone documentation exists but the repo still has no license.

**Post-trigger scope:** typed, agent-scoped durable memory records rendered into souls at spawn; transcript-derived; engine seam so a Siesta-class backend can slot in without callers changing. Until then, keep the seam design and `agent_memory` KV as-is.

**Gate:** T3 only. No legal basis, no vendor dependency.

## Trigger status at ranking time (2026-12-18)

| Trigger | Status | Consequence for this ranking |
|---|---|---|
| T1 — Laze public version / pricing / artifact format | **Fired** | Confirms the web-app-first competitive surface; F-4 stays ranked but is not first |
| T2 — public Vault/grant schema (+ Apps format) | **Partial** | F-6 re-scoped but still gated; F-4 re-scoped, viewer-first unchanged |
| T3 — Siesta standalone API | **Partial** (documented, no license) | F-7 remains gated |
| T4 — LangWatch open-sources Laze | **Not fired** | No full re-benchmark; keep public-surface re-read |

## Guardrails for every PRD in this queue

1. **State machine first.** Any PRD touching pipeline behavior must propose a state transition, not a manual workaround.
2. **No ambient config.** Automated steps must not inherit developer-shell env; gates stay env-independent.
3. **One falsifier per PRD.** State the assumption that can kill the feature and the cheapest test for it before writing the full spec.
4. **Web app owns the loop; Telegram mirrors it.** Notifications and quick replies are delivery legs, never a hidden second source of truth.
5. **Tokens are never billed.** Any pricing/metering language prices platform compute only (ADR-0009 Rev 3/6).
6. **Opacity is a contract.** Customers buy a plan/concurrency allowance, not VM sizes; internal sizing may change without a customer-facing migration.

## PRD checklist

Each PRD should carry: problem + user; scope/non-goals; state-machine or data-flow change; permissions/security implications; pricing/metering impact; falsifier + DoD; rollout/flag plan; telemetry needed to decide success; links to the ADR(s) above.

## References

- [ADR-0009 — product landscape, MVP, pricing; Rev 5 re-run and Rev 6 web-app-first pivot](../../ADRs/0009-grok-bot-coding-product-mvp-and-pricing.md)
- [ADR-0012 — Laze benchmark; 2026-12-18 trigger check and F-4/F-6 re-scope](../../ADRs/0012-laze-benchmark.md#amendment--2026-12-18-revisit-trigger-check-t1-fired-t2t3-partial-t4-not-fired)
- [ADR-0011 — OpenBot ×2 benchmark; RT-01 routines guardrails](../../ADRs/0011-openbot-x2-benchmark.md)
- [ADR-0019 — monorepo vertical slices](../../ADRs/0019-monorepo-vertical-slices.md), [ADR-0020 — edge delivery topology](../../ADRs/0020-edge-delivery-topology.md)
- [ADR-0005 — Linear/PR iteration pipeline](../../ADRs/0005-linear-pr-iteration-pipeline.md), [ADR-0008 — turn-end completion contract](../../ADRs/0008-turn-end-completion-contract.md)
