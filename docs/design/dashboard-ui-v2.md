# Dashboard UI v2 — written plan + mockup board

- **Status:** Proposal. **No code in this card.** Design final before implementation.
- **Date:** 2026-12-16
- **Surface:** `maquinista-ui` (ADR-0019), code on `origin/main` as read for this plan.
- **Mockup board:** [`dashboard-ui-v2-mockup.html`](./dashboard-ui-v2-mockup.html) — open the file directly, no network needed.
- **Related:** ADR-0009 (product thesis / Grok-Bot-shaped product), [`docs/dashboard.md`](../dashboard.md), [`plans/done/dashboard.md`](../../plans/done/dashboard.md), ADR-0011 (run surfaces and lifecycle verbs).

## 0. The decision this document forces

The dashboard is not ugly; it is **undecided**. Seven pages each answer a different
question, and the shell pretends they are peers:

- `/agents` is a fleet monitor with KPIs, runtime details, sandbox disk and health
  (`maquinista-ui/src/app/(dash)/agents/page.tsx:50-56`).
- `/agents/[id]` is a chat transcript buried under a three-tab container
  (`maquinista-ui/src/app/(dash)/agents/[id]/page.tsx:91-95`,
  `maquinista-ui/src/components/dash/agent-detail-tabs.tsx:38-63`).
- `/inbox` is a second, global message feed (`maquinista-ui/src/app/(dash)/inbox/page.tsx:24-39`).
- `/jobs` is a scheduler console with a dense execution table
  (`maquinista-ui/src/components/dash/jobs-page-client.tsx:256-276`).
- `/operator` is a human-approval queue rendered as Linear cards
  (`maquinista-ui/src/components/dash/operator-page-client.tsx:51-82`).
- `/auth` is a chromeless password gate (`maquinista-ui/src/app/auth/page.tsx:18-40`).
- `/` is only a redirect to `/agents` (`maquinista-ui/src/app/page.tsx:6-8`).

Meanwhile the most product-shaped pieces already exist but are not the spine:
`composer.tsx` has quick-reply chips (`maquinista-ui/src/components/dash/composer.tsx:66-85`),
`conversation-view.tsx` already merges historical messages and live tool calls chronologically
(`maquinista-ui/src/components/dash/conversation-view.tsx:191-209`), and
`live-tool-call-banner.tsx` duplicates the tool-call affordance but is imported nowhere
(`maquinista-ui/src/components/dash/live-tool-call-banner.tsx:23-85`).

**This plan recommends C: a chat-first console whose transcript is the primary surface.**
Brisar's shell supplies the consistency; Muse/Grok supply the run affordances; the existing
`conversation-view` + `composer` + SSE hooks supply the implementation head start.

## 1. Current inventory (derived from code, not memory)

### 1.1 Routes (7 pages total; 5 authenticated pages under `(dash)`)

The shared authenticated shell is `maquinista-ui/src/app/(dash)/layout.tsx:16-26`: sticky
header, one scrollable `main`, bottom nav. It is itself part of the problem — every route
inherits the same desktop-shaped frame.

| Route | Current purpose (evidence) | Proposed target (recommended C) | Gap today |
|---|---|---|---|
| `/` | Redirects to `/agents`; no home surface (`maquinista-ui/src/app/page.tsx:6-8`). | Open the console at the last active run (or a conversation-first landing with a clear agent switcher); `/agents` remains the fleet view. | The product has no home; it has a default list. A chat-first product should not treat a fleet index as the entry point. |
| `/auth` | Password form; Telegram mode is an explicit stub (`maquinista-ui/src/app/auth/page.tsx:16-37`, `login-form.tsx:21-44`). | Keep a clean chromeless gate; after sign-in land in the run/surface the user left, not always `/agents`. | Auth works but is disconnected from the place the user was going; the Telegram path is not wired. |
| `/agents` | Fleet monitor: KPI strip, live agent cards, sandbox panel, UI health (`maquinista-ui/src/app/(dash)/agents/page.tsx:17-59`; cards `agent-card.tsx:56-119`). | **Fleet** view inside the console: run cards with last state + persistent run history; infra/KPIs move to a secondary drawer or collapsed section. | Four stacked products on one scroll (KPIs, agents, sandbox, health); the phone operator must scroll past dashboards before reaching a run. |
| `/agents/[id]` | Agent detail: header, rename, actions, three tabs (`Chat`, `Workspaces`, `VM`), composer at the bottom (`maquinista-ui/src/app/(dash)/agents/[id]/page.tsx:48-97`; tabs `agent-detail-tabs.tsx:38-63`). | **Run** screen: transcript is the spine; tool calls are inline cards; artifacts/workspace/VM are panels; composer and quick actions stay in the thumb zone. | The primary interaction is hidden inside the first tab; tabs make the transcript a sibling of infrastructure, not the product. |
| `/inbox` | Global pending/in-flight/failed external signals with inline reply (`maquinista-ui/src/app/(dash)/inbox/page.tsx:12-41`; list `global-inbox-list.tsx:156-191`). | **Signals** view inside console nav: destination agent + inline reply; conversation context stays one tap away. | A second message list that duplicates the conversation timeline; no per-run grouping or decision semantics. |
| `/jobs` | Scheduled jobs + webhook handlers, toggle/run/delete, execution-history table (`maquinista-ui/src/app/(dash)/jobs/page.tsx:10-34`; client `jobs-page-client.tsx:69-137`, table `jobs-page-client.tsx:256-276`). | **Routines** view; runs appear inline on the run transcript as job cards; the standalone page keeps create/edit/history. | A dense scheduler island; execution history is a table on mobile and never appears where the run conversation lives. |
| `/operator` | Human-action queue mirroring Linear cards, polled every 30 s (`maquinista-ui/src/app/(dash)/operator/page.tsx:12-42`; client `operator-page-client.tsx:33-84`). | **Approvals** view (decision queue) with explicit approve / request-changes / ask-for-context actions; linked from the transcript when a run is parked. | It reads as an external issue list with links out; the human gate is not integrated with the run it blocks. |

### 1.2 Components (`src/components/dash/*`: 26 components + 2 tests = 28 files)

Every file is classified. `Keep` = survives the v2 design with a restyle/rescope;
`Merge` = its behavior moves into a named v2 component; `Retire` = delete or stop shipping.

| File | Role today (evidence) | Verdict | v2 destination / reason |
|---|---|---|---|
| `agent-actions.tsx` | Confirm-then-post interrupt/respawn/kill sheet (`agent-actions.tsx:24-105`). | **Keep** | Action rail / overflow sheet on the run screen; destructive confirmation stays. |
| `agent-card.tsx` | Fleet card: status dot, last seen, last outbox excerpt, backend badge (`agent-card.tsx:56-119`; dot logic `:18-35`). | **Merge** | Into `run-card` (fleet list + transcript context header); keep dot logic as shared primitive. |
| `agent-detail-tabs.tsx` | Three-tab shell; respects `?tab` and `?conversation` (`agent-detail-tabs.tsx:25-63`). | **Merge** | Into `run-shell`: transcript spine + artifact/workspace/VM panels; tabs become anchors or a sheet. |
| `agents-list-client.tsx` | SSR hydration + SSE live list (`agents-list-client.tsx:12-42`). | **Keep** | Fleet list controller; reuse in the console's Fleet view. |
| `backend-badge.tsx` | `vm`/`tmux` substrate chip + VM state palette (`backend-badge.tsx:44-80`). | **Keep** | Shared run metadata; used by fleet and run header. |
| `bottom-nav.tsx` | Four fixed touch tabs, badge on Inbox (`bottom-nav.tsx:22-76`). | **Merge** | Into the v2 nav model (Conversations / Fleet / Signals / Approvals, with overflow); do not keep the 4-tab names as a contract. |
| `composer.tsx` | Sticky textarea + quick-reply chips; posts to agent inbox (`composer.tsx:12-124`). | **Keep** | The run spine's primary action; add attachment/voice slots behind the same component. |
| `conversation-view.tsx` | Chronological messages + live SSE tool calls, auto-scroll (`conversation-view.tsx:112-350`). | **Keep** | The primary surface under option C; split rendering into message row + tool-call card, keep the merge logic. |
| `create-template.tsx` | Soul-template creation sheet, nested in spawn (`create-template.tsx:23-237`). | **Keep** | Spawn flow; can move behind a secondary step if spawn is simplified. |
| `global-inbox-list.tsx` | Global signal list with inline reply (`global-inbox-list.tsx:16-191`). | **Keep** | Signals view; restyle card-first, add destination/running context. |
| `header.tsx` | Sticky title + theme toggle (`header.tsx:7-17`). | **Keep** | Shell header; in C it carries run identity/back affordance. |
| `inbox-list.tsx` | Per-agent infinite inbox rows with "Load more" (`inbox-list.tsx:10-84`). | **Retire** | Orphaned today (no importer found); the conversation timeline already covers agent messages. |
| `job-form-modal.tsx` | Create-scheduled-job sheet (`job-form-modal.tsx:37-254`). | **Keep** | Routines creation; can be reached from a run or from the Routines view. |
| `jobs-page-client.tsx` | Jobs/webhooks list + actions + execution table (`jobs-page-client.tsx:15-282`). | **Merge** | Job cards into the run transcript; scheduling/history stays in the Routines view. |
| `kpi-strip.tsx` | Six KPI tiles + cost donut (`kpi-strip.tsx:14-151`). | **Keep** | Fleet overview; collapse on the run screen. |
| `live-tool-call-banner.tsx` | Floating live tool-call list (`live-tool-call-banner.tsx:23-85`). | **Merge** | Into `conversation-view` tool-call card; it duplicates the same status rendering and is orphaned today. |
| `login-form.tsx` | Username/password form (`login-form.tsx:8-93`). | **Keep** | Auth gate. |
| `operator-page-client.tsx` | Polled operator decision cards (`operator-page-client.tsx:28-145`). | **Keep** | Approvals view; add actions and transcript linkage in v2. |
| `outbox-list.tsx` | Per-agent infinite outbox rows (`outbox-list.tsx:7-72`). | **Retire** | Orphaned today (no importer found); conversation timeline is the readable outbox. |
| `rename-agent.tsx` | Handle rename sheet with validation (`rename-agent.tsx:25-152`). | **Keep** | Run header overflow. |
| `sandbox-card.tsx` | Fleet overlay budget + egress audit + GC (`sandbox-card.tsx:40-232`). | **Keep** | Fleet infra drawer; secondary, not a first-scroll block. |
| `spawn-agent.tsx` | Create agent sheet with handle availability (`spawn-agent.tsx:39-321`). | **Keep** | Fleet "New run/agent" action; simplify copy in v2. |
| `system-health-card.tsx` | UI pod uptime/version/pid (`system-health-card.tsx:27-51`). | **Keep** | Fleet/dev-only footer or diagnostics drawer. |
| `theme-toggle.tsx` | System → light → dark cycle (`theme-toggle.tsx:22-51`). | **Keep** | Shell header; the only theme control in scope. |
| `vm-panel.tsx` | VM instance, egress allowlist, audit (`vm-panel.tsx:67-237`). | **Keep** | Run artifact/infra panel, not a peer tab. |
| `workspaces-card.tsx` | Workspace switch/archive/create (`workspaces-card.tsx:40-267`). | **Keep** | Run artifact/workspace panel. |
| `agent-card.test.tsx` | Unit coverage for status-dot logic (`agent-card.test.tsx:26-63`). | **Keep** | Keep with shared dot primitive; rename only if the primitive moves. |
| `operator-page-client.test.tsx` | Unit coverage for age + operator cards (`operator-page-client.test.tsx:33-83`). | **Keep** | Keep through the Approvals reframe. |

## 2. Comparison matrix — current surface vs Brisar vs Muse/Grok

Verdicts are per **pattern**, not per page. `Keep` = the current behavior is already right;
`Adopt` = take the reference pattern into v2; `Reject` = do not carry it forward.

| Pattern | Current surface | Brisar mobile shell reference | Muse / Grok bot reference | Verdict | One-line reason |
|---|---|---|---|---|---|
| **Dark-first visual base** | Light is default `:root`; dark values exist in `.dark` (`globals.css:51-118`). | Dark-first house language. | Both are dark-first product surfaces. | **Adopt** | The house already reads dark; today's light-first token sheet contradicts it and makes the dashboard look like a generic admin. |
| **Card-first composition** | Cards exist in lists (agent card, operator card, job card) but page chrome is mostly raw sections (`agents/page.tsx:32-58`). | Card-first everywhere. | Run/tool/artifact surfaces are cards. | **Adopt** | One card grammar lets fleet rows, tool calls and decisions share rhythm instead of 26 bespoke layouts. |
| **One scroll surface per screen** | `(dash)/layout.tsx:19-24` gives one `main`, but `/agents` stacks KPI + list + sandbox + health (`agents/page.tsx:50-56`). | One scroll surface per screen. | Transcript is the scroll surface. | **Adopt** | Four blocks on one scroll is why a phone operator scrolls past dashboards to reach a run. |
| **Bottom navigation** | Four fixed tabs, 52 px min height, safe-area padding (`bottom-nav.tsx:22-76`). | Bottom navigation is the primary shell. | Mobile bot surfaces keep the conversation one thumb away. | **Adopt** | The mechanic is already there; only the tab set and active model need to become product decisions. |
| **Thumb-zone primary actions** | Composer is sticky bottom (`composer.tsx:60-123`); actions are a top sheet (`agent-detail-tabs.tsx:38-63`, `agent-actions.tsx:58-105`). | Primary actions in the thumb zone. | Approve/continue/stop are immediate chat actions. | **Adopt** | The most likely next asks (reply, approve, stop, run now) must be reachable without reaching the top of the page. |
| **Plain-language labels** | Mostly plain (`Interrupt`, `Respawn`, `No agents yet`) but infra jargon leaks: `GC overlays`, `egress audit`, `budgeted/allocated` (`sandbox-card.tsx:109-158`). | Plain-language labels. | Bot surfaces speak in outcomes, not internals. | **Adopt** | Keep the operator vocabulary at run/decision level; move substrate jargon behind a diagnostics disclosure. |
| **No dense tables on mobile** | Execution history renders a table (`jobs-page-client.tsx:256-276`); KPI tiles are dense (`kpi-strip.tsx:62-77`). | No dense tables on mobile. | History is a list of runs, not columns. | **Adopt** | Replace the execution table with run chips/rows; tables stay only in a desktop detail disclosure. |
| **Streaming transcript as the spine** | Transcript exists but is one tab (`agent-detail-tabs.tsx:38-56`), after header/actions. | One surface per screen supports a transcript spine. | Transcript is the screen. | **Adopt** | This is the core interaction decision; without it the dashboard remains six islands. |
| **Inline tool-call cards with live status** | Already implemented as timeline entries with running/done/error (`conversation-view.tsx:267-321`) plus an orphan banner (`live-tool-call-banner.tsx:23-85`). | Card grammar fits. | Inline tool calls replace a separate jobs page. | **Adopt** | Keep the existing merge logic but make it the only tool-call rendering; delete the duplicate banner path. |
| **Artifact / preview panel beside conversation** | Workspaces and VM are sibling tabs (`agent-detail-tabs.tsx:57-62`); no artifact preview. | Card-first panels fit a phone sheet. | Artifact panel beside the conversation. | **Adopt** | Desktop readers need diff/file/transcript context without losing the conversation; phone gets the same panel as a sheet. |
| **Quick-action chips for next likely ask** | Composer defaults to `ship it`, `try again`, `stop` (`composer.tsx:14`, `:66-85`); not contextual. | Thumb-zone rows. | Contextual next-action chips. | **Adopt** | Make chips depend on run state (parked → approve/request changes; running → stop/status) instead of three universal words. |
| **Persistent run history per agent** | Agent card shows only last outbox excerpt (`agent-card.tsx:105-112`); job history is separate (`jobs-page-client.tsx:245-279`). | One scroll surface can hold a run list. | Persistent per-agent run history. | **Adopt** | A run must be reopenable after it leaves the live transcript; history belongs to the agent, not to the scheduler table. |
| **Voice input where it is a phone** | No microphone affordance anywhere in `composer.tsx` (`:86-122`). | Thumb-zone primitives. | Voice input on phone. | **Reject** | Real phone affordance, but it adds media/permission work and is outside this card's shell + bot-affordance scope; record as a later follow-up. |
| **Live SSE invalidation** | One EventSource; invalidates agents/inbox/conversation/jobs/KPIs (`sse.ts:46-180`). | Not a Brisar-specific pattern. | Bot surfaces feel live. | **Keep** | This is working infrastructure and the reason inline status can be trusted; no rewrite needed. |
| **Status dot semantics** | Green/amber/red/gray from `last_seen`, `stop_requested`, `tmux_window` (`agent-card.tsx:18-35`). | Card status affordance. | Run state is legible at a glance. | **Keep** | Cheap, tested and already explains liveness; reuse in run cards. |
| **Sheets for create/confirm** | All forms and destructive confirmations use bottom sheets (`agent-actions.tsx:68-105`, `spawn-agent.tsx:198-320`). | Touch-first house pattern. | Bot actions are modal-ish. | **Keep** | It is the right mobile primitive; keep it, restyle tokens. |
| **Theme toggle in the header** | Three-state cycle button (`theme-toggle.tsx:22-51`). | Dark-first but still respects system. | Not relevant. | **Keep** | Existing light/dark toggle is explicitly in scope; no new theming system. |
| **Dense fleet KPIs as a first-scroll block** | KPI strip renders before the agent list (`agents/page.tsx:52`; `kpi-strip.tsx:62-77`). | One scroll surface, card-first. | Bot surfaces do not open on cost dashboards. | **Reject** | Cost matters, but not before "what am I talking to?" — keep the data in a Fleet drawer or collapsed header. |
| **Inbox as a separate peer feed** | `/inbox` is a top-level nav peer (`bottom-nav.tsx:24`) with its own global list (`global-inbox-list.tsx:156-191`). | Four-tab shell supports it today. | Signals live next to the run, not as a second inbox. | **Reject** | A second message list duplicates the transcript; signals should be a view with destination-aware reply, reachable from the run. |
| **Jobs as a peer dashboard island** | `/jobs` is a top-level nav peer (`bottom-nav.tsx:25`) and scheduled cards only exist there (`jobs-page-client.tsx:69-138`). | Bottom nav can hold a routines destination. | Job runs appear inside the conversation. | **Reject** | Scheduling can keep a view, but the run itself must appear inline; the separate page cannot be the only place a job exists. |
| **Operator as an external issue list** | Cards link to Linear and show age/last event, no in-app decision verb (`operator-page-client.tsx:87-145`). | Card-first decisions. | Approvals happen in the bot conversation. | **Adopt** | Keep the queue but make it act and link to the transcript; a link-out list is not a product decision surface. |

## 3. Three options

All three are judged against the same references and the two users: the **phone operator**
(checking/advancing a run in seconds) and the **desktop reader** (reading transcript, diff,
artifact, history). Effort is relative, not a calendar promise.

### Option A — Restyle in place

Apply the Brisar dark/card token layer and restyle every existing page. Keep all seven routes
and the four-tab bottom nav exactly where they are. Replace the job execution table with
cards and lighten the KPI block, but do not change the routing or interaction model.

- **Cost:** Lowest. Mostly CSS/token work plus component polish; no data-flow or route migration.
- **One-way doors:** The **design-token vocabulary** (names and dark-first scale) becomes the
  de facto house layer because every component will import it. No routing or nav door is crossed.
- **Stays reversible:** Which page is the landing page, card composition, copy, where KPIs sit,
  whether inbox/operator stay peer tabs.
- **Serves:** Desktop reader reasonably; phone operator only cosmetically. The six islands and
  the transcript-as-a-tab problem survive.
- **Verdict:** Cheapest, but it fails the core brief: it restyles without naming the interaction
  model.

### Option B — Shell rewrite, mobile-first nav, one primary surface per audience

Rewrite the `(dash)` shell around Brisar's mobile language: dark-first token layer, card-first
list, bottom nav with 3–4 destinations, desktop a wider rail. Keep routes but re-rank them:
phone lands on Fleet, desktop lands on a run; `/agents/[id]` keeps tabs but the transcript
becomes the default tab and actions move to the thumb zone.

- **Cost:** Medium. New shell, token layer, nav model, responsive rails; all existing queries
  and endpoints survive. Some route components are rewritten; data flow is not.
- **One-way doors:** **Design-token layer**, **nav model** (which destinations exist and how a
  phone differs from desktop), and **routing scheme** (route ≈ audience surface). These are
  expensive to reopen once links, tests and muscle memory point at them.
- **Stays reversible:** Surface internals, tab names, card composition, KPI placement, whether
  a panel is a tab or a sheet, desktop pane widths.
- **Serves:** Phone operator first (fast fleet → run); desktop reader second (wider run view
  with panels). It makes the shell coherent but still keeps jobs/operator as separate islands.
- **Verdict:** Safe structural improvement, but it stops short of deciding that the transcript
  is the product.

### Option C — Chat-first console: the transcript is the dashboard

Make the run transcript the primary surface and navigation unit. `/` opens the last active run
(or a conversation picker), `/agents/[id]` is the Run screen with transcript as spine, inline
tool-call cards and a side/sheet artifact panel. Fleet, Signals (inbox), Routines (jobs) and
Approvals (operator) become views inside the console rather than peer islands; job runs and
approval requests appear inline where they belong. Brisar's dark-first/card/bottom-nav shell
wraps the whole thing.

- **Cost:** Highest. Token layer + shell rewrite + route re-ranking + moving job/operator
  affordances into the run surface + preserving desktop density. Existing APIs and SSE are
  reused; the work is surface composition and navigation.
- **One-way doors:** The **interaction model** (transcript/home is the run, not the fleet),
  the **routing scheme** (`/agents/[id]` becomes the canonical run URL; `/` must resolve to a
  run), the **nav model** (Conversations / Fleet / Signals / Approvals, not four equal feeds),
  and the **design-token layer**.
- **Stays reversible:** Whether jobs are only inline or also have a full Routines view; whether
  approvals are a view or only inline chips; artifact panel width/placement; KPI placement;
  voice input; desktop split geometry.
- **Serves:** Phone operator best (chat + thumb actions are the product); desktop reader well
  (transcript spine plus artifact/preview panel and persistent run history).
- **Verdict:** This is the only option that actually makes the decision the current code avoids.

**Recommendation:** **Option C** — it wins because it makes the transcript the product surface,
which is the one missing decision, and turns the already-built `conversation-view`, `composer`
and SSE run state from decoration into the dashboard's spine.

> If the owner wants a lower-risk first slice, C can be staged behind B's shell/token work:
> ship the Brisar shell + token layer first, then re-rank routes to C. That staging does not
> change the one-way doors, only the order in which they are crossed.

## 4. Mockup board

Open [`dashboard-ui-v2-mockup.html`](./dashboard-ui-v2-mockup.html) in any browser. It is a
single self-contained HTML file with inline CSS/JS, no fonts or images fetched. It shows
**three primary screens × three labeled variants**:

1. **Run (agent detail)** — where the transcript, tool calls, composer and artifacts live.
2. **Fleet (agents)** — where runs are discovered and reopened.
3. **Decisions (operator + signals)** — where a human is asked to act.

Variant A is visually "cards on today's islands"; B is "new mobile shell, tabs re-ranked";
C is "transcript spine console". The point is to pick a direction by eye before any component
or token is written.

## 5. What stays out of this card

No tokens, no components, no CSS, no route changes, no implementation tickets. Those follow
only after the six answers below select a direction. Accessibility audit, i18n, theming beyond
the existing light/dark toggle, and the router/ui move to brisakube remain out of scope.

## 6. Decisions needed from Otavio

Answer these before an implementation card exists. Each question names the option it blocks.

1. **Is the transcript the primary surface (C), or is the fleet the primary surface (B)?**
   Blocks: choosing between options B and C; the interaction model and `/` landing.
2. **On a phone, should the nav be Conversations / Fleet / Signals / Approvals (C), or keep
   today's Agents / Inbox / Jobs / Operator labels (A/B)?**
   Blocks: the nav model and bottom-nav rewrite.
3. **Does `Jobs` remain a full standalone Routines view, or become inline run cards only?**
   Blocks: option C's route re-ranking and the `jobs-page-client` merge.
4. **Does `Operator` become an in-app Approvals view with decision verbs, or stay a read-only
   queue that links to Linear?**
   Blocks: option B/C operator scope; today's links-only surface is shown at
   `operator-page-client.tsx:94-129`.
5. **Do desktop and phone share one route, or does the desktop reader get a separate pane
   layout on the same run URL?**
   Blocks: the routing one-way door and the desktop shell in B/C.
6. **Do we adopt Brisar's token names as the dashboard layer, or define a dashboard-specific
   token set mapped to Brisar values?**
   Blocks: any implementation (A/B/C) and the design-token one-way door.
