# ADR-0012: Laze benchmark — keep the maquinista chassis and web UI; evolve the dashboard toward Laze's shape: web channels, agent members with durable context, a permission model, human collaboration, and agent-published artifact apps

- **Status:** Proposed (pending owner approval); amended 2026-12-05 — microVM agents as first-class UI citizens (owner directive); amended 2026-12-18 — revisit-trigger check: T1 fired, T2/T3 partial, T4 not fired; F-4/F-6 re-scoped (see the 2026-12-18 amendment at the end of this file)
- **Date:** 2026-12-01
- **Deciders:** repo owner
- **Scope:** dashboard product surface (ADR-0002/0003 chassis retained), channel and membership model, agent context/memory seam, permissions, multi-user collaboration, artifact/interactive-presentation publishing; positions maquinista against LangWatch's Laze
- **Type:** benchmark (ADR-0007/0011 lineage); the reading half lives in today's reader note — this file carries the decision

## Context

The owner asked (2026-12-01, Telegram, after a private talk with the Laze founder): the
founder has a new product called **Laze**, similar to maquinista.
Directive: **keep our web UI**, but move it closer to Laze's shape — channels, agents that
keep their own context, agents that can interact with each other, per-agent permissions, and
multi-human collaboration. Write an ADR about the missing features, **including interactive
presentation capabilities** — the founder demonstrated "artifacts as HTML apps via Cloudflare"
(share link resolved to `github.com/langwatch`, fetched 2026-12-01 via r.jina.ai).

A second evidence wave landed hours later: the founder's private talk (2026-11-30,
watched 2026-12-01) — presented **from a Laze artifact deck**, and the walk goes through
Vault, Machines, agent onboarding, and gated agent actions. Receipts below; they deepen,
not supersede, the screenshots-only spec.

### What Laze actually is (receipts)

Laze is **closed-source** — the org's public repositories (fetched 01/12) contain no `laze`
repo, so the primary spec is the private talk itself (closed source; screenshots-only
spec), cross-checked against two public receipts:

- **Siesta** (`github.com/langwatch/siesta` — surfaced during the same private talk): *"an
  append-only memory for AI agents inspired by OptMem, with naps to keep it compressed. The
  engine behind Laze memory."* TypeScript.
- The product is live and in daily use at LangWatch (the talk shows real production
  sessions, "Tue 1 Dec" 2026).

Features read from the screenshots-only spec (2026-12-01):

- **Web-native chat UI, Slack-shaped:** dark sidebar with workspace switcher, ⌘K search,
  channels list (`laze-planning`, `daily-change-report`, `analytics-launch`…), a **Projects**
  section, an **"Agents and DMs"** section listing named agents with handles
  (`the demo video-maker agent`, `Baby Coach`, `Copilot`, `The Judge Lab`, `a community Claude Code showcase`,
  `Auto-Improving Agents for ArangeDB`), feed, threads, badges.
- **Agents are first-class members:** @-mentionable by handle in channels and DMs
  ("@a community Claude Code showcase … can you talk to it?"); agents reply in-channel with APP badges;
  agents hold DM conversations with humans (the Baby Coach baby-care thread: feeding
  schedules, vitamin reminders, a "Diário do Noah" tracking app in the right panel).
- **Agent ↔ agent interaction with a loop guard:** *"the demo video-maker agent's last message to
  a community Claude Code showcase in a conversation was not delivered, because they keep stopping at
  12 messages in a row and Laze treats that as a loop"* — a per-pair consecutive-message cap.
- **Agents converse alongside humans with collaboration context:** system lines like
  *"Chating on conversation … with the Laze founder, a Laze team member"*; member avatars,
  "Add members", video-call overlay in channel/DM headers.
- **Interactive artifacts as hosted HTML apps:** agents build and publish web apps that get
  real URLs on a Cloudflare-backed subdomain — `twin-lab--langwatch-f9rde22.lazeapps.com`
  ("Verl tab now plays the full 1080p masters, not the compressed copies"), preview cards
  ("Twin lab — Open this app in Laze"), and a right-hand panel that runs the app beside the
  chat (the Diário do Noah app: tabs, sliders, vitamin buttons, weekly calendar).
- **Permissions:** the owner reports (from the founder's demo) that agents have their own
  permissions — governing what each agent may do and which members see/interact with what.

### Private-talk receipts (2026-11-30, watched 2026-12-01)

- **Origin — Laze is a union, not a rewrite** ("Antes do Laze" slide): Forge (personal
  agent setups), rush (an open harness, GitHub), Gateway (models/keys/costs),
  LangWatch (auth/SSO/design system), Siesta (`github.com/langwatch/siesta`, memory born
  from `github.com/VictorTaelin/OptMem`). The talk's own
  frame is the **company harness** — assembled from pieces you already own. Same shape as
  this ADR's option C.
- **The interactive deck is real and is the flagship artifact:** the founder presented the
  whole 86-slide talk from `tlc-do-pr-as-4-horas-da-manh--langwatch-99de22.lazeapps.com`
  — thumbnail sidebar, hash routing (`/#36`), Present button, Export PDF button. Fetched
  01/12 the URL 404s (`app_not_found`) but on Cloudflare infrastructure with
  `frame-ancestors: https://laze.so https://laze.langwatch.ai` — the hosting seam is real
  and artifact URLs are **ephemeral/session-scoped**, not durable.
- **Component map** (elephant diagram): Company brain (head), Harness pieces (back),
  Chat surface (trunk), Vault and identity (tail), Integrations (mouth), Sandboxes
  (feet), Realtime infra (legs), with integration grids (Notion/Slack/GitHub/WhatsApp…).
- **Vault** (LangWatch settings, live): *"Every key and account your agents reach, never
  their values"* — per-secret policy dropdown (Always ask / Auto / Never) + usage
  attribution ("Used 11 days ago by Product", "Denied 8 h ago"). The concrete permissions
  receipt behind F-6.
- **In-chat grants + memory events:** Post-deploy Verifier asks to read the oncall
  calendar → *"Allowed once by the Laze founder"* inline; vault key
  `oncall-rotation-google-service-account` minted; system line *"Post-deploy Verifier
  composed a memory. At 395K tokens."* — permission grants and memory writes surface as
  channel messages.
- **Machines page** (parity, not gap): shared cloud machine "In the cloud — always on",
  8 vCPU/16 GB/150 GB disk, per-agent state (Working/Asleep) + CPU/Memory, owners,
  resize, shared IP with dedicated option — maquinista already *is* the machine half.
- **Bring-your-own-agent join** ("Connect your agent"): Claude Code / Codex / Claude /
  ChatGPT / OpenClaw / any MCP-or-shell agent joins via a one-time token prompt (30 min)
  — the agent reads `laze.so/docs/agents/connect.md` (fetched 01/12: tokens prefix
  `lzl_`, installs `@lazehq/cli` from npm, runs `laze agent link --token …`), human
  approves in-app. Counter-mode: "New agent on Laze — runs 24/7 on Laze credits or your
  own AI subscription."
- **Gated proactive actions** (the Chief card): a security-ack email draft held until
  "a named maintainer merges langwatch#9050 and checks customer code blocks in prod" — the agent
  schedules its own DMs and returns the card for the human to send
  (Urgent/Snoozed/Security labels).
- **Agents drive real money through chat:** a LinkedIn-Reddit-ADS channel runs a live
  €50/day LinkedIn campaign with the funnel/budget-pace dashboard docked as a channel
  side panel; the agent asks the human to approve LinkedIn's sponsor request in-chat.
- **Task-board daily driver** (rush / Kanban Code): Claude Code sessions with subagents,
  a task queue (32 of 78 tasks), cost/stop annotations per session — LangWatch runs
  agents off a project board, not only chat.

### What maquinista is today (live-code receipts, 01/12)

- **Chassis:** Go binary with an embedded Next.js dashboard
  (`internal/dashboard/web/src/app/(dash)/{page,inbox,jobs,agents,agents/[id],auth}`) —
  the operator surface is Telegram; the dashboard is a **per-agent monitoring/inbox tool**,
  not a chat surface. Route inventory in `arch/dashboard.md` (API table: agents CRUD, inbox
  GET/POST, timeline, workspaces).
- **Channels:** there is no channel object. Telegram topics are the channels;
  `topic_agent_bindings` (`internal/db/migrations/007_topic_observations.sql:2`) binds
  users→agents→threads with `binding_type` (owner/observe). Outbox fans out via
  `channel_deliveries` (`009_mailbox.sql:145`) to the Telegram API.
- **Agents:** souls persist identity (`soul_templates`/`agent_souls` + `agent_memory` KV
  blocks, `arch/soul-and-identity.md`); one inbox + one outbox per agent fed from telegram /
  dashboard / a2a (`arch/messaging.md`); session continuity via deterministic topic-spawn ids
  (`t-<chatID>-<threadID>`, `arch/routing.md`).
- **Agent ↔ agent:** `internal/a2a/a2a.go` (231 lines) + `internal/a2a/subagent.go`
  (delegation, `MaxSpawnDepth` cap). **No per-pair conversation loop guard** — grep for
  cap/limit/loop guards found only `MaxSpawnDepth` and SQL `LIMIT`s (checked 01/12).
- **Multi-user:** `USER_REPOS` env per-user repo allowlist (MAQ-45) and a per-user live
  session cap (MAQ-46) — both env-baked, no tables; `arch/routing.md` states verbatim:
  *"agents has no `user_id` column; owner bindings are the user→agent link until a real
  multi-user ownership model exists."* Dashboard auth is none/password/Telegram
  (`arch/dashboard.md`), no user identity model.
- **Artifacts:** none. No publish path, no viewer, no hosting seam (grep for
  artifact/app-publish surfaces: zero relevant hits, 01/12).

## Layer map

| Concern | Laze (private-talk receipts, 2026-12-01) | maquinista (code receipts, 2026-12-01) | Gap |
|---|---|---|---|
| Primary surface | Web app IS the chat surface (channels + DMs + feed) | Telegram is the chat surface; dashboard monitors agents | **Structural** |
| Channel object | First-class channels with membership, projects, topics | Telegram topics only; no channel table | Missing |
| Agent membership | Agents listed beside humans, handles, APP badges, DMs | Agents in own table; joins via bindings | Missing (member model) |
| Agent context | Durable memory engine (Siesta: append-only + compression) | `agent_memory` KV + transcripts + session-id reuse | Partial — deeper seam needed |
| Agent ↔ agent | Mention-driven, DM-capable, **12-in-a-row loop guard** | `internal/a2a` mentions + delegation, **no loop guard** | Guard missing |
| Permissions | Per-agent permissions reported by the founder's demo; Vault adds per-secret ask policies + attribution | Env-based: `USER_REPOS`, session cap, soul boundaries | Missing (model + tables) |
| Secrets/vault | Vault: per-secret Auto/Always-ask/Never + usage attribution | Env vars/secrets, no policy layer | Missing (folded into F-6) |
| Agent hosting | Machines page: shared cloud pool, per-agent CPU/Mem, resize | maquinista's core competency (box/queue management) | Parity — ours |
| Human collaboration | Humans + agents co-members; calls; presence | Single-operator dashboard auth; no user identity | Missing |
| Interactive artifacts | Agent-published HTML apps at `<app>--<ws>.lazeapps.com`, right-panel viewer | None | Missing |
| Read model | Feed/threads/badges over everything | Timeline per agent (`/api/agents/:id/timeline`) | Partial |

## Three structural reads

1. **Where the channel lives.** Laze made the web app the channel surface and kept platform
   integrations as fans-out. maquinista made Telegram the channel surface and the dashboard a
   monitor. Adopting Laze's shape means the **dashboard gains a native channel object and
   chat surface** while Telegram remains a first-class delivery/origin — the dual-surface
   pattern (both surfaces write the same inbox/outbox) already exists in
   `arch/messaging.md`, so this is additive, not a rewrite.
2. **Agents as members, not rows.** Every other Laze feature (permissions per agent, DMs,
   channel co-membership, collaboration lines) hangs off one modeling move: **humans and
   agents are members of the same membership universe**. maquinista's `agents has no
   user_id` line is the exact seam to close. This is the deepest change and the enabler for
   items F-4/F-5.
3. **Memory: seam, not port.** Siesta is theirs, young, and inspired by OptMem. maquinista
   already owns transcripts + `agent_memory` KV. The decision is a **structured memory seam**
   (durable, agent-scoped, renderable into souls) that could later back onto Siesta-class
   engines — not a port today.

## Options Considered

| Option | What it means | Verdict |
|---|---|---|
| A. Status quo | Telegram-only channels; dashboard stays a monitor | Rejected — the owner's directive is to close the gap |
| B. Adopt Laze | Closed source; screenshots-only spec | Rejected on availability alone |
| C. **Evolve dashboard toward Laze's shape** (keep chassis) | Add channel/member model + web chat + permissions + artifacts to the embedded Next.js app | **Chosen** |
| D. Embed a Slack-clone stack (Mattermost/Rocket.Chat) | Buy the chat UI, bridge agents into it | Rejected — second app surface, auth split, abandons the ADR-0003-validated embedded-binary deploy path |
| E. Slack-native instead of web | Ride Slack channels/agents | Rejected — ADR-0009 mapped this lane; it rents the channel model instead of owning it |

## Decision

Keep the Go-binary + embedded-Next.js chassis and the Telegram operator loop. Evolve the
dashboard toward Laze's shape along seven missing features, falsifier-first:

- **F-1 Web channels (the chassis move).** `channels` + `channel_members` tables; channel
  chat surface in the dashboard reusing the timeline components; channel messages are just
  inbox/outbox rows with a channel destination (origin_channel already generalizes beyond
  telegram). Telegram topics keep working unchanged.
- **F-2 Agent DMs + agents directory.** Promote the per-agent timeline page into a chat-like
  DM surface; sidebar directory of agents with handles/status (the "Agents and DMs" section).
- **F-3 A2A loop guard** (Laze-parity, cheap): per agent-pair consecutive-message cap in
  `internal/a2a` delivery — Laze's number is 12; make ours configurable, default 12.
- **F-4 Interactive artifacts / presentations** (the named ask; **re-scoped 2026-12-18** —
  see trigger-check amendment): agent publish command for a self-contained HTML bundle →
  dashboard right-panel viewer (sandboxed iframe) + a hosting seam for shareable URLs at
  `<app>--<workspace>.<house-domain>` via Cloudflare (Pages/Workers). The **deck is the
  flagship artifact type** (live receipt from the talk): slide navigation with hash routing,
  present mode, PDF export — agent-authored talks that run in the dashboard panel and
  beside the chat. Laze's own artifact URLs proved ephemeral (the talk deck 404'd
  `app_not_found` within a day); making ours durable is a deliberate differentiator.
  Viewer-first: hosting behind the seam so the capability exists even if hosting is off.
  **Re-scope:** Laze's public Apps page adds data-backed apps with a draft→publish
  lifecycle; the viewer-first slice (S-1a) stays unchanged, while the publish contract
  gains an app record + draft/publish state.
- **F-5 Membership foundation.** `users` table + `agents.owner_user_id` (finally closing the
  `routing.md` defer), humans and agents as `channel_members`. Multi-user dashboard identity
  replaces none/password auth.
- **F-6 Per-agent permissions.** Grant rows (agent → repo/channel/tool-scope/user-visibility)
  replacing `USER_REPOS`/session-cap env as tables; enforced at routing + a2a + dashboard API.
  Laze's Vault receipt sets the target shape: per-secret/per-tool ask policies
  (auto / always-ask / never), usage attribution logged per agent and per key, and grants
  approved in-chat ("allow once") surfacing as channel messages. **Re-scoped 2026-12-18 for
  S-5a:** Laze's public Vault page adds four access levels, placeholder-proxy credential
  swap, and identity-follows-requester; grant rows key on **agent + connection + requester**,
  and the egress proxy resolves placeholder credentials per request (see amendment).
- **F-7 Memory seam.** Agent-scoped durable memory beyond KV blocks: typed memory records
  rendered into souls at spawn (soul-and-identity extension), transcript-derived, with an
  engine seam so a Siesta-class backend can slot in later without callers changing. The
  seam's rationale now has the founder's own numbers (LangWatch blog, fetched 01/12): 287,748
  traced API calls, 873 compactions, context cost grows as size^2.5, compaction window
  250k–450k — compaction summaries drop facts, so memory-outside-context is load-bearing
  (Siesta's design: append-only log + a short summary in every prompt + naps the tools
  check). Mechanics (siesta README, fetched 01/12): the compaction core is a port of
  `VictorTaelin/OptMem` — append-only log of one-line memories (280 bytes, fixed width,
  position is identity), a bounded wake of summaries over aligned power-of-two ranges
  (`zoom` opens a tree node into its halves, `recall` searches the raw log), each pair
  compressed by the working agent itself ("same as optmem: it has the context and it's on
  the same account"). Siesta adds: wake re-injected into the prompt every turn via hooks,
  provenance tags, naps checked by string rules (no model) that refuse a summary dropping
  a quote or pinned span. The Grokbot contrast (ADR-0011): Grokbot/OpenBot's
  harness-native auto-compaction squeezes the context in place — whatever the summary
  drops is gone (the context-tax finding above). OptMem/Siesta compact a permanent
  side-log instead: raw entries are never edited, so a dropped fact stays recoverable
  (zoom/recall); siesta's 12-day audit on the Laze agents measured 14% of 467
  post-compaction facts existing only in the wake, 23% late-session. Same loop shape
  (memory as a first-class, agent-written step), opposite loss model.

### Falsifier-first work items

- **S-1a (falsifier, 1 d):** artifact spike — one agent publishes a self-contained HTML app;
  dashboard renders it in a sandboxed iframe panel; publish path writes the bundle + a
  shareable URL stub. **Can fail:** if agent-produced HTML can't be safely sandboxed or the
  publish contract is unstable, park hosting and keep the viewer local-only.
- **S-1b (0.5 d):** channels + channel_members migration; backfill zero rows; no behavior
  change until F-1 UI lands.
- **S-2a (0.5 d):** a2a loop guard behind a flag (default on, cap 12).
- **S-3a (1–2 d):** channel chat surface + DM upgrade (F-1/F-2 UI).
- **S-4a (1 d):** users/owner_user_id membership foundation (F-5).
- **S-5a (1 d; re-scoped 2026-12-18):** permissions tables + routing/a2a enforcement
  points (F-6), env flags kept as fallback during migration. Schema follows the re-scope:
  grant rows keyed on **agent + connection + requester**, four access levels, placeholder
  credential resolution at the egress proxy, requester identity carried through evaluation.
- **S-6a (1–2 d):** memory seam design + first typed records (F-7).

Order: S-1a (the falsifier) → S-1b/S-2a (cheap substrate) → S-3a (the visible product move)
→ S-4a → S-5a → S-6a. Each item is one talk-spec-sized slice; permissions (S-5a) deserves its
own follow-up ADR for the grant schema before implementation.

## Effort Estimate

~7–10 days of slices total (revised from 6–9: F-4 grew deck specifics — present mode,
hash-routed slide navigation, PDF export); S-3a (channels + DMs in the web UI) is the
visible milestone; S-1a alone proves or kills the artifact capability the owner named.

## Non-adoptions

- **Laze the product:** closed-source; nothing to adopt. The private talk (screenshots-only
  spec) remains the reference for parity targets.
- **Siesta port:** young third-party engine, license "private for now" (repo README,
  fetched 01/12; OptMem ships no LICENSE file either) — nothing legal to vendor;
  maquinista's memory seam (F-7) keeps the backend swappable instead. Revisit if Siesta
  ships a stable standalone API.
- **Video-call integration:** a LangWatch team-ritual feature; maquinista's operator loop
  (the owner + guests) has no need. Revisit if maquinista ever runs a real team.
- **Task/project-board lane (rush / Kanban Code):** LangWatch's daily driver is a task
  board with a queue and per-session cost annotations — a different product lane from
  maquinista's chat/ops surface. Revisit only if maquinista grows real team workflows.
- **BYO-agent join flow:** Laze lets outside agents (Claude Code, Codex, ChatGPT, MCP)
  join via one-time `lzl_` tokens; maquinista's agents are house-built on the box.
  Revisit when external agents need to join a maquinista workspace.
- **Gated proactive action cards (the Chief pattern):** agent holds a draft until a named
  condition resolves, then returns it for the human to send. maquinista's jobs inbox
  already carries approval cards; agent-authored holds are additive later, after F-1/F-2.
- **Slack-clone stack / Slack-native lane:** rejected above (Options D/E).

## Revisit Triggers

- Laze ships a public version, pricing page, or documents its artifact-hosting format →
  re-read the spec sections F-1/F-4 against it (deck format: present mode, PDF export,
  ephemeral-vs-durable URLs).
- Laze documents its Vault/grant schema publicly → compare against the S-5a follow-up ADR
  before implementing F-6.
- Siesta publishes a standalone API → re-evaluate as the F-7 backend.
- LangWatch open-sources Laze (org-watch) → full re-benchmark.

## References

- Private talk with the Laze founder — Laze production sessions (the owner, 2026-12-01;
  closed source; screenshots-only spec): channels/agents surface, DM with artifact panel,
  loop-guard notice, campaign side panel.
- The founder's private talk (2026-11-30, watched 2026-12-01): origin/company-harness
  frame, component map, the artifact deck (present mode + PDF export), Vault, Machines,
  connect-your-agent modal, gated-action card, task-board daily driver.
- `https://tlc-do-pr-as-4-horas-da-manh--langwatch-99de22.lazeapps.com` — the private talk's deck
  artifact URL (fetched 01/12: 404 `app_not_found` on Cloudflare, headers carry
  `frame-ancestors: https://laze.so https://laze.langwatch.ai` — ephemeral artifact URLs
  behind a Cloudflare hosting seam).
- `https://laze.so/docs/agents/connect.md` — agent-side join doc (fetched 01/12: one-time
  `lzl_` tokens, 30-min expiry, `@lazehq/cli` via npm, `laze agent link --token …`).
- `https://langwatch.ai/blog/context-tax-when-to-compact` — *"When Should a Coding Agent
  Compact? 287k API Calls Measured"* (fetched 01/12: 287,748 calls, 873 compactions,
  context cost ~size^2.5, compact between 250k and 450k tokens).
- `https://share.google/iK6H52ZG8oF9l9pLG` → resolves to `github.com/langwatch` (fetched
  01/12 via r.jina.ai).
- `github.com/langwatch/siesta` — "The engine behind Laze memory" (org repositories page,
  fetched 01/12).
- `github.com/VictorTaelin/OptMem` — OptMem, "Permanent memory for AI
  agents. A 426-token prompt, a script, plug and play" — the compaction core siesta ports
  (fetched 01/12: README + `memo` script; no LICENSE file; ecosystem ports exist for
  Hermes, Pi, OpenCode).
- maquinista: `arch/dashboard.md`, `arch/messaging.md`, `arch/routing.md` (multi-user defer
  quote; MAQ-45/46), `arch/soul-and-identity.md`, `internal/a2a/a2a.go`,
  `internal/a2a/subagent.go:31`, `internal/db/migrations/{007,009,023}_*.sql`,
  `internal/dashboard/web/src/app/(dash)/`.
- Prior art in this lineage: ADR-0007 (kagent), ADR-0009 (product landscape/pricing),
  ADR-0011 (OpenBot ×2).

## Amendment — 05/12/2026: microVM agents are first-class UI citizens (owner directive)

The sandbox work landed after this ADR was written (ADR-0010 **Accepted** 05/12; sandbox
plan §9 P4 closed green): agents now run inside Firecracker microVMs with an instance
lifecycle (running / hibernated / stopped / adopted), a fail-closed egress proxy with its
own audit table (`sandbox_egress_audit`), per-agent disk overlays, and VM-side transcripts
the monitor already reads (VMSource). None of it is visible in the dashboard. Directive
(05/12, Telegram): **the microVM features must be usable from the UI.**

This folds into the ladder as an **F-0 baseline** — smaller than F-1, independent of it:

- backend badge per agent (`agents.runner_type`: `tmux` | `vm`) + instance lifecycle
  states, including adoption/promotion (`stopped → running`) on daemon restart;
- per-agent egress audit view (host, scheme, credential_ref, status — fail-closed 403
  rows visible; that is the isolation proof operators care about);
- sandbox disk summary (overlays, sizes, the existing GC surfaced — no new GC logic);
- transcripts need NO work (VMSource is already uniform for the dashboard).

Laze mapping: this is the "Machines" page parity — and ours is the stronger half (owned
silicon, real isolation, egress receipts). Filed as
[MAQ-58](https://linear.app/brisaai/issue/MAQ-58) (Todo + pipeline). The receipt surface
completes ADR-0011's receipts doctrine for the execution substrate itself.

## Amendment — 2026-12-18: revisit-trigger check (T1 fired; T2/T3 partial; T4 not fired)

Quarterly trigger check executed 2026-12-18 with per-claim URL verification, in the same
re-run window as ADR-0009 Rev 5. The public Laze surface now exists; the decision to evolve
the chassis stands, but two feature slices are re-scoped against what is actually public.

| Trigger (original wording) | Status 2026-12-18 | Verified evidence | Action |
|---|---|---|---|
| **T1** — Laze ships a public version, pricing page, or documents its artifact-hosting format | **FIRED** | Public pricing: **Free ≤2 people / Team $20 per member / $90 for 10**, **1 vCPU / 2GB / 20GB machine per member**, **BYO Claude/Codex** — laze.so/pricing (fetched 2026-12-18) | Re-read F-1/F-4 against the public surface; pricing confirms Laze is a hosted multi-user product with agent machines, not a self-host tool |
| **T2** — Laze documents its Vault/grant schema publicly (and the artifact-hosting format) | **PARTIAL** | **Apps page public:** data-backed apps, **draft→publish** lifecycle. **Vault page public:** **four access levels**, **placeholder-proxy-swap**, **identity-follows-requester** — laze.so pages (fetched 2026-12-18) | **F-4 re-scoped** (viewer-first slice unchanged); **F-6 re-scoped for S-5a** (grant schema below) |
| **T3** — Siesta publishes a standalone API | **PARTIAL** | Siesta standalone is documented, but the repo still carries **no license** (fetched 2026-12-18) | Keep F-7 as a seam; do not vendor or depend on Siesta yet |
| **T4** — LangWatch open-sources Laze | **NOT FIRED** | No public Laze source repo in the org (fetched 2026-12-18) | No full re-benchmark; keep the public-surface re-read |

### F-4 re-scope (artifacts / presentations)

- The **viewer-first slice (S-1a) is unchanged**: agent publishes a bundle → dashboard renders
  it in a sandboxed iframe → publish path writes the bundle + shareable-URL stub; if the
  bundle cannot be safely sandboxed, hosting is parked and only the local viewer ships.
- The public Apps page adds a second publish shape to design for: a **data-backed app** with
  an app record and **draft → publish** lifecycle, workspace-scoped URL. The deck remains the
  flagship artifact type; durable URLs remain the deliberate differentiator vs Laze's
  ephemeral artifact URLs.
- S-1a is still the first falsifier. Do not build the app-record lifecycle before S-1a proves
  safe rendering + a stable publish contract.

### F-6 re-scope for S-5a (permissions / vault)

Laze's public Vault page turns the earlier private-talk receipt into a concrete schema target:

- **Grant rows key on `agent + connection + requester`**, not only agent → repo/tool. A grant
  answers "may this agent use this connection on behalf of this requester?"
- **Four access levels** are the public Vault model; the S-5a schema must represent all four
  (with the existing auto/always-ask/never semantics mapped onto them), not a boolean.
- **Placeholder-proxy-swap:** credentials never enter the agent sandbox. The egress proxy
  holds the real secret and swaps a placeholder at request time; grant evaluation happens at
  the proxy, consistent with the existing fail-closed egress seam.
- **Identity-follows-requester:** the grant check evaluates the **requesting human's**
  identity, not the agent owner's. This is the difference between "the agent has a key" and
  "this person may use the agent's connection right now".
- S-5a keeps `USER_REPOS`/session-cap env as fallback during migration; the grant tables become
  the enforcement source at routing + a2a + dashboard API. The follow-up ADR for the grant
  schema (already required by this ADR) incorporates these fields before implementation.

### T3/T4 notes

- **Siesta:** standalone documentation exists, but without a license there is nothing to
  vendor; F-7 remains a backend-swappable memory seam. Revisit only if a license and stable
  standalone API land.
- **Laze source:** not open; the private-talk screenshots-only spec remains the reference.
  The public pages now cover pricing, apps, and vault; no further trigger fired.

### Sources (fetched 2026-12-18)

- `laze.so/pricing` — Free ≤2 people; Team $20/member; $90 for 10; 1 vCPU/2GB/20GB machine
  per member; BYO Claude/Codex.
- `laze.so` Apps page — data-backed apps; draft→publish.
- `laze.so` Vault page — four access levels; placeholder-proxy-swap; identity-follows-requester.
- `github.com/langwatch/siesta` — standalone documentation; no LICENSE file.
- `github.com/langwatch` org repositories — no public Laze repo.

This check feeds ADR-0009 Rev 5/6 (the Laze/LangWatch lane of the quarterly landscape re-run)
and the PRD ranking in [`docs/prd/2026-12-18-prd-priority-ranking.md`](../docs/prd/2026-12-18-prd-priority-ranking.md).

## S-1a receipt — 18/12/2026: artifact falsifier PASS (viewer-first, hosting opt-in)

MAQ-382 implemented the falsifier slice:

- **Publish contract `artifact/v1`** — `maquinista artifact publish <file>` defaults
  the agent to `$AGENT_ID`, verifies the agent row exists, caps the bundle at 8 MiB,
  stores it inline (`artifacts`, migration 060) and writes `url_stub`/`hosted_slug`.
  `(agent_id, slug)` is the stable update key; the artifact UUID survives agent row
  deletion (durable URL differentiator).
- **Viewer** — the dashboard agent detail gains an Artifacts panel: list on the left,
  bundle in a sandboxed right-side iframe (`sandbox="allow-scripts"`, no
  `allow-same-origin`). The gateway serves `GET /artifacts/{id}/html` with
  `Content-Security-Policy: sandbox allow-scripts; default-src 'none'; connect-src 'none'; …`
  — an opaque origin plus no network destinations, verified in Go and UI tests.
- **Hosting seam** — `GET /hosted/{hosted_slug}` exists only when
  `MAQUINISTA_ARTIFACT_HOSTING` is explicitly enabled; disabled is 404 while the viewer
  still works. `MAQUINISTA_ARTIFACT_PUBLIC_BASE` sets the share URL prefix and publish
  mirrors the bundle + `.url` stub for a Cloudflare adapter.

**Verdict:** (a) agent HTML is safely sandboxable for the viewer surface (display and
inline scripts only; no host-origin reads); (b) the publish contract is stable enough
for this lane. Hosting therefore stays available but off by default. Details and
evidence: `plans/maq382-artifact-falsifier.md` and `arch/artifacts.md`.
