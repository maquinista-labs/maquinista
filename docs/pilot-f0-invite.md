# F0 invite pilot — web-app-first cohort, gating and feedback

- **Status:** Ready for operator review. **Prep only:** MAQ-384 adds this plan
  and its checklists; it changes no product code.
- **Date:** 2026-12-18
- **Task:** [MAQ-384] F0 invite pilot: cohort plan, gating criteria, feedback
  loop
- **Implements:** [ADR-0009](../ADRs/0009-grok-bot-coding-product-mvp-and-pricing.md)
  F0 (5–10 hand-invited users, zero new infra, DoD: 3 external users ship ≥1
  merged PR each and a cost-per-task ledger exists).
- **Surface pivot:** MAQ-380 Rev 6 — **web app first**. `maquinista-ui`
  (ADR-0019/0020, MAQ-88, UI language from MAQ-377) is the primary product
  surface; Telegram is demoted to the notification leg.
- **Companion:** [`docs/pilot-onboarding.md`](pilot-onboarding.md) remains the
  box-side guard runbook (P1–P4: per-user repo binding, session cap, ledger,
  offboarding). This note is the product-facing invite plan. Both apply.

## 0. What this plan decides

1. **Who is invited:** 5 people in wave 1, hard ceiling 10, one repo per
   person. Three active users with one merged PR each satisfy the F0 DoD;
   the rest are depth for feedback, not a target to force.
2. **What must be true before the first invite:** the gate table in §2. No
   gate is waived because "the cohort is friendly" — a missing gate is either
   ticketed with an owner or the invite moves.
3. **How the first user gets from invite to a merged PR:** the runbook in §3.
4. **Where feedback lands:** one living cohort log plus follow-up cards, with
   a weekly review. The contract is in §4.
5. **How we know adoption happened:** the baseline and queries in §5. The
   current metrics are named, the missing minimum is explicit.

Out of scope, unchanged from ADR-0009: billing, tenant seam, per-user
credentials/BYOK, marketing, pricing changes, multi-repo users, teams.

## 1. Cohort definition

### 1.1 Size and waves

| Wave | Invite | Goal | Gate to next wave |
|---|---|---|---|
| 1 | 5 | 3 users × ≥1 merged PR; first real feedback | All wave-1 gates green; no P0 incident; 1 green weekly review |
| 2 | up to 5 more (total ≤10) | breadth of repos/feedback | wave 1 DoD met or explicitly waived by owner |

Wave 1 is deliberately smaller than the F0 ceiling. Inviting ten people
before a single web-origin task has merged would multiply support load and
hide which failure belongs to which surface.

### 1.2 Who is invited

Target: individual developers (B2C only, ADR-0009 Rev 4) who already know the
operator and can commit to a two-week pilot. They agree to:

- use the **web app** as the primary surface (chat, runs, approvals);
- receive **Telegram notifications** for pipeline verdicts/merges (or accept
  web-only notifications as a known F0 limitation);
- keep **one repo** in the pilot and not ask for a second one;
- give feedback in the product thread and at a weekly 15-minute call.

Do not invite: teams/enterprises, strangers from a public waitlist, users who
need per-user git identity or secret isolation, repos with production secrets,
or users whose work cannot tolerate the shared F0 environment in §6.

### 1.3 Repo rules (one user, one repo)

- Clone the repo on the engine host and fetch its base branch.
- Register it in `MAQUINISTA_REPOS` (file form preferred) with a real
  `gate` (`go` or the explicit `none` opt-out) and a stable slug.
- The user's repo is the only repo they may target. The Telegram-origin
  repo binding and session cap from `docs/pilot-onboarding.md` still apply.
  Web-origin work is operator-mediated in F0 (the Linear `repo:<slug>` label),
  because P1 is keyed on Telegram user ids and the web composer carries no
  principal yet (F0-G3b).
- Prefer the user's own repo or a low-risk private repo they can push to and
  comment on. The box's shared `gh` identity is an accepted F0 limitation
  (§6), not a promise of per-user provenance.

### 1.4 Invitation mechanics

No public signup, no waitlist, no marketing. A personal message/email with:

1. the public app URL and their unique pilot credential (never a shared
   operator password);
2. the repo they are piloting and the two-week window;
3. the explicit F0 limitations from §6;
4. a 15-minute onboarding call link and the first task they should bring.

Record every invite in the cohort roster (Appendix A), including the date the
invite was sent, before the user logs in. An invite that is not in the roster
is not a cohort invite.

## 2. Pre-invite gating checklist

Status legend:

- **VERIFIED** — evidence exists in this repo or a prior run log; no live
  action needed for the first invite.
- **TICKETED** — the gate is not proven yet. It has a named owner, a copy-ready
  ticket, and an exact verification. The first invite does not happen until it
  is green.
- **ACCEPTED RISK** — an F0 limitation the operator explicitly accepts in
  writing; it is not a hidden failure.

### 2.1 Gate table

| # | Gate | Status on 2026-12-18 | Evidence / verification | Ticket to mint |
|---|---|---|---|---|
| **F0-G1** | **Public surface + auth works.** Public HTTPS loads; unauthenticated page redirects; unauthenticated API returns 401; login sets a session; logout clears it. | **TICKETED** — code and gate script exist; live URL was not reachable from the implementation sandbox (egress denied). | `maquinista-ui/deploy/gate.sh` proves the public path, auth, pages, REST, SSE and zero-DSN. Code: `maquinista-ui/src/middleware.ts`, `maquinista-router/auth.go`. | Run `UI_URL=… ROUTER_USERNAME=… ROUTER_PASSWORD=… maquinista-ui/deploy/gate.sh` from outside the tailnet; attach the green output to the cohort log. |
| **F0-G2** | **One pilot credential per user.** No pilot uses the shared operator credential; a credential can be revoked at offboarding. | **TICKETED** — the router supports a list of operators; per-pilot accounts are not provisioned in this sandbox. | `maquinista-router/config.go` (`ROUTER_OPERATORS`), router README export query; `/dashboard_user add <name> <password>` creates `operator_credentials`. | Create `pilot-<name>` credentials, export them to the router secret, restart the router, and verify each user can log in and `/api/auth/session` returns their own username. |
| **F0-G3** | **Cohort safety guards are live (Telegram-origin):** per-user repo binding (P1), session cap (P2), cost ledger (P3), runbook present (P4). Web-origin scoping is F0-G3b. | **VERIFIED mechanism; TICKETED live re-run.** The guards and rehearsal script exist; live `.env` must be re-checked on the box. | `scripts/rehearsal-gates.sh`; `docs/pilot-onboarding.md` §0; `maquinista ledger --by user`. | Run `scripts/rehearsal-gates.sh` on the engine host; paste exit 0 and the four gate rows into the cohort log. Note: repo policy is fail-open for unlisted users, so every pilot must be listed. |
| **F0-G3b** | **Repo scoping has no web principal.** P1 binds a Telegram user id to a repo; a web-origin request has no such identity. | **ACCEPTED RISK for F0; TICKETED for F1.** F0 keeps web intake operator-mediated (one user, one repo, operator files the `repo:<slug>` card). Direct web-origin task creation must not be exposed until repo policy takes a web principal. | `config.MayAccessRepo` / `USER_REPOS` are Telegram-id keyed; `handleDashAgentInboxPost` has no operator identity (F0-G7). | Record the acceptance in the cohort log; do not wire direct web task intake in F0. Revisit with the F1 tenant seam. |
| **F0-G4** | **One end-to-end web-origin task → PR happy path.** A request that starts in a pilot's web thread reaches a PR, a readable review verdict and a merge. | **TICKETED** — pipeline/foreign-repo tests and past run logs prove the state machine, but no live web-origin pilot run exists yet. | `internal/pipeline/pilot_foreign_test.go`, `docs/run-logs/`; web inbox write path in `internal/gateway/dashboard_agents.go`; UI timeline in `maquinista-ui/src/components/dash/conversation-view.tsx`. | Dogfood with an internal `pilot-operator` on a scratch repo. Record: task id, ticket key, PR URL, reviewer verdict, merge time, ledger row. The first external invite waits for this. |
| **F0-G5** | **Verdicts are readable by the pilot without asking the operator.** The user can see `approve` / `request_changes` / `needs_human`, why, and the next action. | **TICKETED — product gap.** Stable today: PR comments, pipeline Telegram notification, Linear card, `maquinista runlog show`. Not in the web app: there is no task/run-log route, and retired pipeline agents appear only as dead rows in the fleet list, with no task-scoped verdict view. | `internal/gh/runner.go` posts verdict comments; `pipeline.NotifyTask` writes task-scoped notifications; `task_run_logs` stores the verdict; gateway has no task/run-log read endpoint. | Decision needed: **F0-A (recommended, zero code):** accept PR + Linear + notification as the verdict surface, with the PR link in the notification; the web task view is an F1 card. **F0-B:** ticket a read-only task/run-log view before the first invite. Do not invite while neither option is chosen. |
| **F0-G6** | **Notification leg is reliable.** Review/merge events reach the pilot within the agreed window; failed deliveries are visible, not silent. | **TICKETED live.** Code has retries/backoff/failure state; no live cohort notification has been sent. | `internal/dispatcher/dispatcher.go` (5 attempts, 429 backoff, terminal `failed`); `channel_deliveries`; pipeline notifier bindings. | Bind each pilot to the notification topic (or record `web-only` as an accepted risk), send one test verdict notification, and query `channel_deliveries` for `failed`. |
| **F0-G7** | **Adoption is attributable per user.** We can report first login, first message, first card, first PR, first merge and cost per user. | **TICKETED — instrumentation gap.** The composer does not send an operator identity, so web-origin `agent_inbox.origin_user_id` is NULL; `cost_ledger` may fall back to a topic binding rather than the logged-in pilot. Router access logs know the username but are not joined to tasks. | `maquinista-ui/src/components/dash/composer.tsx` (no `operator` field); `handleDashAgentInboxPost` inserts `origin_user_id = $2` with a NULL operator; `cost_ledger` attribution in migration 042. | For F0: attribute by **cohort roster + one-repo-per-user** and export router access logs; paste the mapping into the cohort log. If per-user rows are required live, mint a small follow-up to forward the router-authenticated operator identity on dashboard mutations (not part of MAQ-384). |
| **F0-G8** | **Feedback has a home and an owner.** Every pilot knows where to send feedback; feedback does not evaporate in chat. | **TICKETED** — the contract is defined in §4; the feedback agent/thread and cohort log must be created before the first invite. | This plan; Appendix B; existing web agents + `agent_inbox` durability. | Create a `pilot-feedback` web agent (no repo binding), open the cohort log from Appendix B, and put the link in the invite. |
| **F0-G9** | **Runbook rehearsed once.** The operator has executed §3 with an internal user and knows the wall-clock cost. | **TICKETED** — this plan is the dry-run script; it has not been executed end-to-end. | This document. | Run §3 with `pilot-operator`; record every step that needed improvisation and fix the runbook before the first external invite. |
| **F0-G10** | **F0 limitations signed off.** The operator accepts the shared-identity/shared-data/no-tenant risks in §6 and the pause conditions. | **TICKETED** — risks are documented here; sign-off happens at gate review. | §6. | Add a one-line sign-off and date to the cohort log. |
| **F0-G11** | **Billing, tenant seam, marketing and pricing changes stay out.** | **VERIFIED** — explicitly excluded by ADR-0009 F0 and this task. | ADR-0009; MAQ-384 body. | None. Area is out of scope. |

### 2.2 Review performed on 2026-12-18

The checklist was reviewed against the repository's deployed-surface artifacts
and the live-path gate script. The implementation sandbox has no route to the
public URL (`curl` failed at the environment's CONNECT proxy with HTTP 403), so
no live check is claimed that was not actually run. That is why the live gate
rows above are **TICKETED** rather than falsely marked green.

| Check attempted | Result |
|---|---|
| Inspect UI auth/middleware and router auth | Confirmed: password mode redirects pages to `/auth`, APIs return 401, router verifies operator credentials and mints a signed session cookie. |
| Inspect public-path gate | Confirmed: `maquinista-ui/deploy/gate.sh` covers auth, pages, REST, SSE and the zero-DSN invariant; it needs one live run with real credentials. |
| Inspect notification path | Confirmed: pipeline `NotifyTask` → `agent_outbox` → `channel_deliveries` → dispatcher with retries; failed rows are queryable. |
| Inspect verdict read surfaces | Confirmed: PR comments, task-scoped Telegram notifications, Linear card state, `maquinista runlog`. Confirmed absent: a web task/run-log route. |
| Inspect adoption attribution | Confirmed gap: the web composer sends only text; gateway inserts a NULL operator; router logs know the operator but are not linked to tasks. |
| Inspect web repo scoping | Confirmed gap: P1 is Telegram-id keyed (`USER_REPOS`), so a web-origin request has no principal. F0 keeps web intake operator-mediated; direct web task intake is deferred (F0-G3b). |
| Reach the public app | Blocked by sandbox egress policy (CONNECT 403). Run in §2.1 **F0-G1** from the operator host. |

## 3. First-invite runbook

This is the per-user path: **invite → onboard → first card → PR → verdict →
feedback**. The operator owns every step; nothing here requires direct SQL or
hand-built queue rows.

### 3.1 Pre-flight (T−2 days, once per wave)

1. Run the full gate table in §2 and attach the evidence to the cohort log.
   Mint the ticketed gates and close them before proceeding.
2. Run `scripts/rehearsal-gates.sh` on the engine host; all four rows green.
3. Take the adoption baseline (§5) **before** the first invite. An empty
   baseline is still a baseline.
4. Create the wave-1 roster (Appendix A) and the cohort log (Appendix B).
5. Create the `pilot-feedback` web agent and a notification topic for each
   pilot (or mark the pilot `web-only`).
6. For each pilot repo: clone/fetch on the engine host, add the
   `MAQUINISTA_REPOS` entry, and verify the slug with a no-op claim in
   staging/dogfood. Do not invite until the repo resolves.
7. Create one `pilot-<name>` operator credential per user and add it to the
   router's operator secret. Verify each account at `/auth`, then remove them
   from the shared operator account's workflow (the owner keeps the operator
   credential for support).

### 3.2 Invite and onboard (T0, 15 minutes)

1. Send the personal invite (§1.4). Include the public URL, the unique
   credential, the repo, the two-week window, the limitations, and the
   feedback agent link.
2. On the call, have the user sign in and open `/agents`; verify the session
   shows their name and not another user's.
3. Show the three surfaces they will use: their run (`/agents/[id]`), the
   approval/signal views (`/operator`, `/inbox`), and the notification
   channel.
4. Agree the weekly call slot and the feedback expectation.
5. Record `invited_at`, `login_at` and `notification_binding` in the roster.

### 3.3 First card

F0 is deliberately operator-mediated: the web app is the conversation and run
surface, while Linear remains the machine queue. A pilot does not need a
Linear seat.

1. The user writes one small, concrete request in their web agent thread,
   with the repo, the desired behavior and one acceptance check.
2. The operator files one Linear card:
   - title `[MAQ-<n>] [PILOT-<user>] <small task>` once the card key exists
     (never open a PR whose title lacks the `[MAQ-n]` identifier);
   - labels: exactly one machine queue label (`pipeline`), one
     `repo:<slug>`, priority set;
   - body: user, repo, acceptance check, risk notes, link to the web thread.
3. The pipeline claims the card. The user watches the implementor's transcript
   and tool calls in the web app; the operator does not paste progress into
   chat.
4. The implementor opens the PR. The user sees the PR link in the run/notification.
5. The independent reviewer returns exactly one verdict. The user reads it on
   the chosen verdict surface (F0-G5 decision). `request_changes` goes back
   through the existing fixer loop; the user may add feedback on the PR.
6. On `approve`, the operator (F0 approver) uses the normal approve verb/merge
   queue. Do not hand-merge or SQL-patch a stuck task; use the transitions in
   `AGENTS.md`.
7. Capture in the cohort log: task id, ticket key, PR URL, verdict, merge time,
   ledger snapshot.
8. Send the first feedback prompt within 24 hours of merge (§4).

### 3.4 Per-user completion

A user's onboarding is complete when all of these are true and recorded:

- [ ] signed in with their own credential;
- [ ] first web message reached their agent;
- [ ] first card claimed and ran;
- [ ] PR opened (link recorded);
- [ ] verdict read by the user;
- [ ] PR merged (or a documented reason it did not);
- [ ] first feedback entry captured.

## 4. Feedback loop

### 4.1 What counts as feedback

Anything that would change the product or the pilot: confusion at login, a run
that stalled, a verdict that was not understandable, a notification that never
arrived, missing context in the web UI, a request for a feature that is out of
scope, or a strong positive signal worth repeating.

### 4.2 Where it lands

Two durable places, no third:

1. **`pilot-feedback` web agent thread** — the user's in-product feedback
   conversation. `agent_inbox`/`agent_outbox` keep it durable even if the user
   closes the browser.
2. **The cohort log** — `docs/run-logs/YYYY-MM-DD-f0-cohort.md`, created from
   Appendix B. Every feedback item gets one row with severity, quote, linked
   task/PR and disposition. This file is the qualitative F0 deliverable and
   the input to F1 priority.

Follow-up work does not live only in chat: file a normal card (appropriate
queue label) and add the orthogonal `pilot-feedback` metadata label. Link the
card in both the feedback row and the run log.

### 4.3 Cadence

| When | What | Output |
|---|---|---|
| Daily (operator, 15 min) | Scan the feedback agent, failed notifications and any parked card | Triage rows; P0/P1 cards filed |
| Within 1 business day | Acknowledge every feedback item to the user | User knows it was received |
| Weekly (same slot, 30 min) | Review funnel, what broke, feedback themes, gate regressions | New run-log section; cards; wave go/no-go |
| End of wave | Synthesize F0 what-broke list and cost snapshot | F1 input; DoD evidence |

Weekly review agenda (fixed):

1. **Numbers** — invited/logged-in/active, cards, PRs, merges, time-to-first-PR,
   cost per merged PR, notification failure count.
2. **What broke** — every deviation, however small. Use
   `symptom → assumption hit → workaround → F1 question`.
3. **Feedback themes** — top three, with quotes and linked cards.
4. **Gates** — any regression on F0-G1…G11 + G3b; if red, pause invites.
5. **Decision** — continue wave 2, hold, or stop.

### 4.4 Feedback questions (keep it short)

Ask in the feedback agent or on the weekly call:

1. What did you try to do that you could not do from the web app?
2. Was the verdict/next action clear without asking us?
3. Would you use this again next week? Why / why not?

Do not turn the pilot into a survey. The run log and behavior are the primary
signal; these questions explain the numbers.

## 5. Instrumented adoption baseline

### 5.1 What exists today

| Metric/source | Where it lives | Use |
|---|---|---|
| Agent activity | `agent_inbox`, `agent_outbox`, `agents` | Messages, runs, liveness |
| Cost | `agent_turn_costs` + `cost_ledger`; `maquinista ledger --by user\|task\|session` | Tokens, wall-clock, captured/current cents |
| Task/PR funnel | `tasks` (`pr_url`, `pr_state`, `review_rounds`), `merge_queue`, `ticket_issue_map` | Claim → PR → merge, review rounds |
| Process evidence | `task_run_logs` (verdict, PR URL, body) | Verdict text and per-task history |
| Notification health | `channel_deliveries` (`sent`/`failed`, attempts, last_error) | Delivery reliability |
| UI actions | `gateway_audit`, router access logs | Who used the web app and what they did |
| Feedback | `pilot-feedback` inbox/outbox + cohort log | Qualitative themes, severity, disposition |

### 5.2 Baseline snapshot commands (run at T0)

```sh
# Cost and wall-clock, by user / task / session (the F0 DoD ledger).
./maquinista ledger --by user --since 720h
./maquinista ledger --by task --since 720h
./maquinista ledger --by session --since 720h

# Notification reliability since the wave started.
psql "$DATABASE_URL" -c "
SELECT status, count(*) FROM channel_deliveries
WHERE created_at >= DATE '2026-12-01' GROUP BY status ORDER BY status;"

# Task/PR outcomes. One repo per user makes repo_slug a usable user key in F0.
psql "$DATABASE_URL" -c "
SELECT r.repo_slug,
       count(*)                                                  AS tasks,
       count(*) FILTER (WHERE t.pr_url <> '')                    AS prs_opened,
       count(*) FILTER (WHERE t.pr_state = 'merged')             AS prs_merged,
       min(t.created_at)                                         AS first_task,
       min(t.done_at) FILTER (WHERE t.pr_state = 'merged')       AS first_merge
FROM tasks t
LEFT JOIN task_run_logs r ON r.task_id = t.id
WHERE t.created_at >= DATE '2026-12-01'
GROUP BY r.repo_slug
ORDER BY first_task;"
```

Replace `DATE '2026-12-01'` with the actual date/wave marker. These are read-only
queries; do not create views or patch rows for a pilot report.

### 5.3 Adoption funnel and weekly rollup

Keep this table in the cohort log and update it weekly:

| User | Invited | Logged in | First message | First card | First PR | First merge | Active days | Cost (ledger) | Feedback items |
|---|---|---|---|---|---|---|---|---|---|
| | | | | | | | | | |

Derived metrics:

- **Activation:** invited → logged-in → first message → first card → first PR.
- **Outcome:** first merge, tasks per user, merged PRs per user.
- **Speed:** hours from card claimed to PR; hours from PR to merge.
- **Cost:** ledger cents per task and per merged PR; wall-clock per session.
- **Reliability:** failed notifications / total deliveries; stalled or parked
  tasks per user.
- **Retention:** active days per week; returning users.

### 5.4 The missing minimum

F0 can run on the existing metrics plus the roster, but these gaps must be
named and owned:

1. **Web-origin attribution (F0-G7).** Without an operator identity on
   dashboard inbox rows, `cost_ledger.user_id` is not trustworthy for
   web-origin sessions, and "first login/first message per user" needs router
   logs. F0 workaround: one repo per user + roster mapping + router access-log
   exports. Follow-up card if per-user live attribution is required.
2. **Web-native verdict/task view (F0-G5).** If the owner chooses F0-B, this is
   the blocking card. If F0-A is chosen, accept PR/Linear/notification and
   record the choice in the cohort log.
3. **Notification failure visibility (F0-G6).** The data exists in
   `channel_deliveries`; F0 uses the weekly query. An alert is an F1
   operational improvement, not a pilot blocker.
4. **Roster + cohort log (this plan).** The qualitative baseline is manual by
   design: five users do not justify new tables. Without the roster there is no
   adoption baseline, only raw activity.

## 6. Accepted F0 limitations, risks and pause conditions

These are inherited from the F0 design and the existing Telegram-era runbook;
they are accepted for known people, not hidden:

- **Shared GitHub identity.** Every PR is authored by the box's `gh` login.
  Attribution is manual in PR comments/run logs.
- **Shared dashboard/operator world.** Authenticated pilots can see agents,
  runs and operator surfaces beyond their own repo. There is no tenant
  isolation in F0.
- **No hard execution isolation.** F0 runs on the existing box; gVisor/microVM
  isolation is F1. The trust boundary is the invite list.
- **One repo, one user; no per-user credentials/BYOK; no billing.** Do not
  promise these to pilots.
- **Telegram is notification-only.** The web app is the primary surface; a
  pilot without Telegram has no reliable async notification in F0. Mark that
  as an accepted per-user limitation or do not invite them.
- **Operator-mediated intake.** The web app does not create pipeline cards;
  the operator files the first card. Self-serve intake is F1.
- **Web-origin repo scoping is procedural.** The P1 repo binding is keyed on
  Telegram ids; a web-origin request has no principal. F0 relies on one repo
  per user plus the operator-chosen `repo:<slug>` label. Do not expose direct
  web task intake until the web principal is part of repo policy (F1).

**Pause the wave (no new invites, existing users stay informed) if any of the
following happens:**

- an auth bypass, cross-user data exposure, or cross-repo mutation;
- a notification failure rate above 5% in a day, or a user missing a
  verdict/merge notification;
- any secret exposure or unexpected privileged access;
- more than one unexplained task stuck in `pending_approval`/`failed`;
- the public surface or login is down for more than 2 hours;
- a pilot asks for billing, tenant isolation or per-user secrets — log it as
  F1 feedback, do not improvise it.

Resume only after the gate regressions are green again and the weekly review
records the cause.

## Appendix A — cohort roster template

Copy into the cohort log; one row per invited user.

```markdown
| Pilot | Contact | Repo slug | Operator cred | Notification | Invited | Logged in | Wave | Status |
|---|---|---|---|---|---|---|---|---|
| pilot-<name> | <email/@handle> | <slug> | pilot-<name> | telegram:<topic> / web-only | | | 1 | invited/onboarded/active/offboarded |
```

## Appendix B — cohort log template

Create `docs/run-logs/YYYY-MM-DD-f0-cohort.md`:

```markdown
# Run log — F0 invite pilot cohort (web-app-first)

- **Date:** YYYY-MM-DD
- **Task:** MAQ-384 (plan), cohort execution card(s): MAQ-…
- **Plan:** docs/pilot-f0-invite.md
- **Gate status:** F0-G1…G11 + G3b (paste table / link)
- **Verdict surface decision:** F0-A (PR+Linear+notification) / F0-B (web task view)

## T0 baseline (before first invite)
- `maquinista ledger --by user`:
- `maquinista ledger --by task`:
- notification counts:
- task/PR funnel query:

## Cohort roster
| Pilot | Repo | Credential | Notification | Invited | Logged in | Status |
|---|---|---|---|---|---|---|

## Weekly review 1 — YYYY-MM-DD
### Numbers
| User | Active days | Cards | PRs | Merges | Cost (ledger) | Feedback |
|---|---|---|---|---|---|---|
### What broke
`symptom → assumption hit → workaround → F1 question`
### Feedback themes
| # | User | Severity | Quote | Linked task/PR | Disposition/card |
|---|---|---|---|---|---|
### Decisions
- Wave 2: go / hold / stop
- Gates regressed:
- Cards filed:

## DoD evidence
| User | Repo | PR | merged at | cost (ledger) |
|---|---|---|---|---|
```

## Appendix C — ticket text to mint

If the owner accepts this plan, mint the open gates as normal cards before the
first invite (one card can cover G1–G3 as the "gate re-run" card):

- **F0-G1/G2:** "F0 invite gate: public auth + per-pilot credentials" —
  run `deploy/gate.sh`, provision `pilot-<name>` operators, attach evidence.
- **F0-G3:** "F0 invite gate: re-run cohort safety guards on the box" —
  `scripts/rehearsal-gates.sh` exit 0, ledger query, `.env` review.
- **F0-G4/G5/G6:** "F0 invite gate: web-origin e2e + verdict surface" —
  dogfood task, chosen verdict surface, notification test.
- **F0-G7:** "F0 adoption attribution: operator identity on dashboard inbox
  (follow-up)" — only if the roster/repo workaround is not enough.
- **F0-G8/G9/G10:** "F0 invite gate: feedback home + runbook rehearsal +
  risk sign-off" — create the feedback agent, dry-run §3, sign §6.
