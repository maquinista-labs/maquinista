# ADR-0012: Laze benchmark — keep the maquinista chassis and web UI; evolve the dashboard toward Laze's shape: web channels, agent members with durable context, a permission model, human collaboration, and agent-published artifact apps

- **Status:** Proposto (pending Otavio's ok)
- **Date:** 2026-12-01
- **Deciders:** Otavio
- **Scope:** dashboard product surface (ADR-0002/0003 chassis retained), channel and membership model, agent context/memory seam, permissions, multi-user collaboration, artifact/interactive-presentation publishing; positions maquinista against LangWatch's Laze
- **Type:** benchmark (ADR-0007/0011 lineage); the reading half lives in today's reader note — this file carries the decision

## Context

Otavio asked (01/12, Telegram, after a LangWatch pairing session with Rogério Chaves —
six screenshots shared): Rogério has a new product called **Laze**, similar to maquinista.
Directive: **keep our web UI**, but move it closer to Laze's shape — channels, agents that
keep their own context, agents that can interact with each other, per-agent permissions, and
multi-human collaboration. Write an ADR about the missing features, **including interactive
presentation capabilities** — Rogério demonstrated "artifacts as HTML apps via Cloudflare"
(share link resolved to `github.com/langwatch`, fetched 2026-12-01 via r.jina.ai).

### What Laze actually is (receipts)

Laze is **closed-source** — the org's public repositories (fetched 01/12) contain no `laze`
repo, so the six screenshots are the primary spec, cross-checked against two public receipts:

- **Siesta** (`github.com/langwatch/siesta` — also in the screenshot browser tabs): *"an
  append-only memory for AI agents inspired by OptMem, with naps to keep it compressed. The
  engine behind Laze memory."* TypeScript.
- The product is live and in daily use at LangWatch (all screenshots are real production
  sessions, "Tue 1 Dec" 2026).

Features read off the screenshots (dated 01/12):

- **Web-native chat UI, Slack-shaped:** dark sidebar with workspace switcher, ⌘K search,
  channels list (`laze-planning`, `daily-change-report`, `analytics-launch`…), a **Projects**
  section, an **"Agents and DMs"** section listing named agents with handles
  (`Rogério Video Maker`, `Baby Coach`, `Copilot`, `The Judge Lab`, `Andrei's Claude Code`,
  `Auto-Improving Agents for ArangeDB`), feed, threads, badges.
- **Agents are first-class members:** @-mentionable by handle in channels and DMs
  ("@Andrei's Claude Code … can you talk to it?"); agents reply in-channel with APP badges;
  agents hold DM conversations with humans (the Baby Coach baby-care thread: feeding
  schedules, vitamin reminders, a "Diário do Noah" tracking app in the right panel).
- **Agent ↔ agent interaction with a loop guard:** *"Rogério Video Maker's last message to
  Andrei's Claude Code in a conversation was not delivered, because they keep stopping at
  12 messages in a row and Laze treats that as a loop"* — a per-pair consecutive-message cap.
- **Agents converse alongside humans with collaboration context:** system lines like
  *"Chating on conversation … with Rogério Chaves, Adéric Luccas"*; member avatars,
  "Add members", video-call overlay in channel/DM headers.
- **Interactive artifacts as hosted HTML apps:** agents build and publish web apps that get
  real URLs on a Cloudflare-backed subdomain — `twin-lab--langwatch-f9rde22.lazeapps.com`
  ("Verl tab now plays the full 1080p masters, not the compressed copies"), preview cards
  ("Twin lab — Open this app in Laze"), and a right-hand panel that runs the app beside the
  chat (the Diário do Noah app: tabs, sliders, vitamin buttons, weekly calendar).
- **Permissions:** Otavio reports (from Rogério's demo) that agents have their own
  permissions — governing what each agent may do and which members see/interact with what.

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

| Concern | Laze (screenshot receipts, 01/12) | maquinista (code receipts, 01/12) | Gap |
|---|---|---|---|
| Primary surface | Web app IS the chat surface (channels + DMs + feed) | Telegram is the chat surface; dashboard monitors agents | **Structural** |
| Channel object | First-class channels with membership, projects, topics | Telegram topics only; no channel table | Missing |
| Agent membership | Agents listed beside humans, handles, APP badges, DMs | Agents in own table; joins via bindings | Missing (member model) |
| Agent context | Durable memory engine (Siesta: append-only + compression) | `agent_memory` KV + transcripts + session-id reuse | Partial — deeper seam needed |
| Agent ↔ agent | Mention-driven, DM-capable, **12-in-a-row loop guard** | `internal/a2a` mentions + delegation, **no loop guard** | Guard missing |
| Permissions | Per-agent permissions reported by Rogério's demo | Env-based: `USER_REPOS`, session cap, soul boundaries | Missing (model + tables) |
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
| A. Status quo | Telegram-only channels; dashboard stays a monitor | Rejected — Otavio's directive is to close the gap |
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
- **F-4 Interactive artifacts / presentations** (the named ask): agent publish command for a
  self-contained HTML bundle → dashboard right-panel viewer (sandboxed iframe) + a hosting
  seam for shareable URLs at `<app>--<workspace>.<house-domain>` via Cloudflare
  (Pages/Workers). Viewer-first: hosting behind the seam so the capability exists even if
  hosting is off.
- **F-5 Membership foundation.** `users` table + `agents.owner_user_id` (finally closing the
  `routing.md` defer), humans and agents as `channel_members`. Multi-user dashboard identity
  replaces none/password auth.
- **F-6 Per-agent permissions.** Grant rows (agent → repo/channel/tool-scope/user-visibility)
  replacing `USER_REPOS`/session-cap env as tables; enforced at routing + a2a + dashboard API.
- **F-7 Memory seam.** Agent-scoped durable memory beyond KV blocks: typed memory records
  rendered into souls at spawn (soul-and-identity extension), transcript-derived, with an
  engine seam so a Siesta-class backend can slot in later without callers changing.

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
- **S-5a (1 d):** permissions tables + routing/a2a enforcement points (F-6), env flags
  kept as fallback during migration.
- **S-6a (1–2 d):** memory seam design + first typed records (F-7).

Order: S-1a (the falsifier) → S-1b/S-2a (cheap substrate) → S-3a (the visible product move)
→ S-4a → S-5a → S-6a. Each item is one TLC-spec-sized slice; permissions (S-5a) deserves its
own follow-up ADR for the grant schema before implementation.

## Effort Estimate

~6–9 days of slices total; S-3a (channels + DMs in the web UI) is the visible milestone;
S-1a alone proves or kills the artifact capability Otavio named.

## Non-adoptions

- **Laze the product:** closed-source; nothing to adopt. Screenshots remain the reference
  spec for parity targets.
- **Siesta port:** young third-party engine; maquinista's memory seam (F-7) keeps the
  backend swappable instead. Revisit if Siesta ships a stable standalone API.
- **Video-call integration:** a LangWatch team-ritual feature; maquinista's operator loop
  (Otavio + guests) has no need. Revisit if maquinista ever runs a real team.
- **Slack-clone stack / Slack-native lane:** rejected above (Options D/E).

## Revisit Triggers

- Laze ships a public version, pricing page, or documents its artifact-hosting format →
  re-read the spec sections F-1/F-4 against it.
- Siesta publishes a standalone API → re-evaluate as the F-7 backend.
- LangWatch open-sources Laze (org-watch) → full re-benchmark.

## References

- Six screenshots of Laze production sessions (Otavio, 01/12, cached under
  `~/.hermes/cache/images/img_*.jpg`) — sidebar/channels/agents, Baby Coach DM + Diário do
  Noah app panel, Twin lab `lazeapps.com` preview card + 12-message loop notice,
  `#daily-change-report` channel, models-launch channel thread, GitHub/siesta browsing.
- `https://share.google/iK6H52ZG8oF9l9pLG` → resolves to `github.com/langwatch` (fetched
  01/12 via r.jina.ai).
- `github.com/langwatch/siesta` — "The engine behind Laze memory" (org repositories page,
  fetched 01/12).
- maquinista: `arch/dashboard.md`, `arch/messaging.md`, `arch/routing.md` (multi-user defer
  quote; MAQ-45/46), `arch/soul-and-identity.md`, `internal/a2a/a2a.go`,
  `internal/a2a/subagent.go:31`, `internal/db/migrations/{007,009,023}_*.sql`,
  `internal/dashboard/web/src/app/(dash)/`.
- Prior art in this lineage: ADR-0007 (kagent), ADR-0009 (product landscape/pricing),
  ADR-0011 (OpenBot ×2).
