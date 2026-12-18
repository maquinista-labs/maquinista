     1|# ADR-0012: Laze benchmark — keep the maquinista chassis and web UI; evolve the dashboard toward Laze's shape: web channels, agent members with durable context, a permission model, human collaboration, and agent-published artifact apps
     2|
     3|- **Status:** Proposed (pending owner approval); amended 2026-12-05 — microVM agents as first-class UI citizens (owner directive; see the amendment at the end of this file); trigger-checked 2026-12-18 — T1 (Laze pricing page) fired, F-4/F-6 re-scoped (end-of-file amendment)
     4|- **Date:** 2026-12-01
     5|- **Deciders:** repo owner
     6|- **Scope:** dashboard product surface (ADR-0002/0003 chassis retained), channel and membership model, agent context/memory seam, permissions, multi-user collaboration, artifact/interactive-presentation publishing; positions maquinista against LangWatch's Laze
     7|- **Type:** benchmark (ADR-0007/0011 lineage); the reading half lives in today's reader note — this file carries the decision
     8|
     9|## Context
    10|
    11|The owner asked (2026-12-01, Telegram, after a private talk with the Laze founder): the
    12|founder has a new product called **Laze**, similar to maquinista.
    13|Directive: **keep our web UI**, but move it closer to Laze's shape — channels, agents that
    14|keep their own context, agents that can interact with each other, per-agent permissions, and
    15|multi-human collaboration. Write an ADR about the missing features, **including interactive
    16|presentation capabilities** — the founder demonstrated "artifacts as HTML apps via Cloudflare"
    17|(share link resolved to `github.com/langwatch`, fetched 2026-12-01 via r.jina.ai).
    18|
    19|A second evidence wave landed hours later: the founder's private talk (2026-11-30,
    20|watched 2026-12-01) — presented **from a Laze artifact deck**, and the walk goes through
    21|Vault, Machines, agent onboarding, and gated agent actions. Receipts below; they deepen,
    22|not supersede, the screenshots-only spec.
    23|
    24|### What Laze actually is (receipts)
    25|
    26|Laze is **closed-source** — the org's public repositories (fetched 01/12) contain no `laze`
    27|repo, so the primary spec is the private talk itself (closed source; screenshots-only
    28|spec), cross-checked against two public receipts:
    29|
    30|- **Siesta** (`github.com/langwatch/siesta` — surfaced during the same private talk): *"an
    31|  append-only memory for AI agents inspired by OptMem, with naps to keep it compressed. The
    32|  engine behind Laze memory."* TypeScript.
    33|- The product is live and in daily use at LangWatch (the talk shows real production
    34|  sessions, "Tue 1 Dec" 2026).
    35|
    36|Features read from the screenshots-only spec (2026-12-01):
    37|
    38|- **Web-native chat UI, Slack-shaped:** dark sidebar with workspace switcher, ⌘K search,
    39|  channels list (`laze-planning`, `daily-change-report`, `analytics-launch`…), a **Projects**
    40|  section, an **"Agents and DMs"** section listing named agents with handles
    41|  (`the demo video-maker agent`, `Baby Coach`, `Copilot`, `The Judge Lab`, `a community Claude Code showcase`,
    42|  `Auto-Improving Agents for ArangeDB`), feed, threads, badges.
    43|- **Agents are first-class members:** @-mentionable by handle in channels and DMs
    44|  ("@a community Claude Code showcase … can you talk to it?"); agents reply in-channel with APP badges;
    45|  agents hold DM conversations with humans (the Baby Coach baby-care thread: feeding
    46|  schedules, vitamin reminders, a "Diário do Noah" tracking app in the right panel).
    47|- **Agent ↔ agent interaction with a loop guard:** *"the demo video-maker agent's last message to
    48|  a community Claude Code showcase in a conversation was not delivered, because they keep stopping at
    49|  12 messages in a row and Laze treats that as a loop"* — a per-pair consecutive-message cap.
    50|- **Agents converse alongside humans with collaboration context:** system lines like
    51|  *"Chating on conversation … with the Laze founder, a Laze team member"*; member avatars,
    52|  "Add members", video-call overlay in channel/DM headers.
    53|- **Interactive artifacts as hosted HTML apps:** agents build and publish web apps that get
    54|  real URLs on a Cloudflare-backed subdomain — `twin-lab--langwatch-f9rde22.lazeapps.com`
    55|  ("Verl tab now plays the full 1080p masters, not the compressed copies"), preview cards
    56|  ("Twin lab — Open this app in Laze"), and a right-hand panel that runs the app beside the
    57|  chat (the Diário do Noah app: tabs, sliders, vitamin buttons, weekly calendar).
    58|- **Permissions:** the owner reports (from the founder's demo) that agents have their own
    59|  permissions — governing what each agent may do and which members see/interact with what.
    60|
    61|### Private-talk receipts (2026-11-30, watched 2026-12-01)
    62|
    63|- **Origin — Laze is a union, not a rewrite** ("Antes do Laze" slide): Forge (personal
    64|  agent setups), rush (an open harness, GitHub), Gateway (models/keys/costs),
    65|  LangWatch (auth/SSO/design system), Siesta (`github.com/langwatch/siesta`, memory born
    66|  from `github.com/VictorTaelin/OptMem`). The talk's own
    67|  frame is the **company harness** — assembled from pieces you already own. Same shape as
    68|  this ADR's option C.
    69|- **The interactive deck is real and is the flagship artifact:** the founder presented the
    70|  whole 86-slide talk from `tlc-do-pr-as-4-horas-da-manh--langwatch-99de22.lazeapps.com`
    71|  — thumbnail sidebar, hash routing (`/#36`), Present button, Export PDF button. Fetched
    72|  01/12 the URL 404s (`app_not_found`) but on Cloudflare infrastructure with
    73|  `frame-ancestors: https://laze.so https://laze.langwatch.ai` — the hosting seam is real
    74|  and artifact URLs are **ephemeral/session-scoped**, not durable.
    75|- **Component map** (elephant diagram): Company brain (head), Harness pieces (back),
    76|  Chat surface (trunk), Vault and identity (tail), Integrations (mouth), Sandboxes
    77|  (feet), Realtime infra (legs), with integration grids (Notion/Slack/GitHub/WhatsApp…).
    78|- **Vault** (LangWatch settings, live): *"Every key and account your agents reach, never
    79|  their values"* — per-secret policy dropdown (Always ask / Auto / Never) + usage
    80|  attribution ("Used 11 days ago by Product", "Denied 8 h ago"). The concrete permissions
    81|  receipt behind F-6.
    82|- **In-chat grants + memory events:** Post-deploy Verifier asks to read the oncall
    83|  calendar → *"Allowed once by the Laze founder"* inline; vault key
    84|  `oncall-rotation-google-service-account` minted; system line *"Post-deploy Verifier
    85|  composed a memory. At 395K tokens."* — permission grants and memory writes surface as
    86|  channel messages.
    87|- **Machines page** (parity, not gap): shared cloud machine "In the cloud — always on",
    88|  8 vCPU/16 GB/150 GB disk, per-agent state (Working/Asleep) + CPU/Memory, owners,
    89|  resize, shared IP with dedicated option — maquinista already *is* the machine half.
    90|- **Bring-your-own-agent join** ("Connect your agent"): Claude Code / Codex / Claude /
    91|  ChatGPT / OpenClaw / any MCP-or-shell agent joins via a one-time token prompt (30 min)
    92|  — the agent reads `laze.so/docs/agents/connect.md` (fetched 01/12: tokens prefix
    93|  `lzl_`, installs `@lazehq/cli` from npm, runs `laze agent link --token …`), human
    94|  approves in-app. Counter-mode: "New agent on Laze — runs 24/7 on Laze credits or your
    95|  own AI subscription."
    96|- **Gated proactive actions** (the Chief card): a security-ack email draft held until
    97|  "a named maintainer merges langwatch#9050 and checks customer code blocks in prod" — the agent
    98|  schedules its own DMs and returns the card for the human to send
    99|  (Urgent/Snoozed/Security labels).
   100|- **Agents drive real money through chat:** a LinkedIn-Reddit-ADS channel runs a live
   101|  €50/day LinkedIn campaign with the funnel/budget-pace dashboard docked as a channel
   102|  side panel; the agent asks the human to approve LinkedIn's sponsor request in-chat.
   103|- **Task-board daily driver** (rush / Kanban Code): Claude Code sessions with subagents,
   104|  a task queue (32 of 78 tasks), cost/stop annotations per session — LangWatch runs
   105|  agents off a project board, not only chat.
   106|
   107|### What maquinista is today (live-code receipts, 01/12)
   108|
   109|- **Chassis:** Go binary with an embedded Next.js dashboard
   110|  (`internal/dashboard/web/src/app/(dash)/{page,inbox,jobs,agents,agents/[id],auth}`) —
   111|  the operator surface is Telegram; the dashboard is a **per-agent monitoring/inbox tool**,
   112|  not a chat surface. Route inventory in `arch/dashboard.md` (API table: agents CRUD, inbox
   113|  GET/POST, timeline, workspaces).
   114|- **Channels:** there is no channel object. Telegram topics are the channels;
   115|  `topic_agent_bindings` (`internal/db/migrations/007_topic_observations.sql:2`) binds
   116|  users→agents→threads with `binding_type` (owner/observe). Outbox fans out via
   117|  `channel_deliveries` (`009_mailbox.sql:145`) to the Telegram API.
   118|- **Agents:** souls persist identity (`soul_templates`/`agent_souls` + `agent_memory` KV
   119|  blocks, `arch/soul-and-identity.md`); one inbox + one outbox per agent fed from telegram /
   120|  dashboard / a2a (`arch/messaging.md`); session continuity via deterministic topic-spawn ids
   121|  (`t-<chatID>-<threadID>`, `arch/routing.md`).
   122|- **Agent ↔ agent:** `internal/a2a/a2a.go` (231 lines) + `internal/a2a/subagent.go`
   123|  (delegation, `MaxSpawnDepth` cap). **No per-pair conversation loop guard** — grep for
   124|  cap/limit/loop guards found only `MaxSpawnDepth` and SQL `LIMIT`s (checked 01/12).
   125|- **Multi-user:** `USER_REPOS` env per-user repo allowlist (MAQ-45) and a per-user live
   126|  session cap (MAQ-46) — both env-baked, no tables; `arch/routing.md` states verbatim:
   127|  *"agents has no `user_id` column; owner bindings are the user→agent link until a real
   128|  multi-user ownership model exists."* Dashboard auth is none/password/Telegram
   129|  (`arch/dashboard.md`), no user identity model.
   130|- **Artifacts:** none. No publish path, no viewer, no hosting seam (grep for
   131|  artifact/app-publish surfaces: zero relevant hits, 01/12).
   132|
   133|## Layer map
   134|
   135|| Concern | Laze (private-talk receipts, 2026-12-01) | maquinista (code receipts, 2026-12-01) | Gap |
   136||---|---|---|---|
   137|| Primary surface | Web app IS the chat surface (channels + DMs + feed) | Telegram is the chat surface; dashboard monitors agents | **Structural** |
   138|| Channel object | First-class channels with membership, projects, topics | Telegram topics only; no channel table | Missing |
   139|| Agent membership | Agents listed beside humans, handles, APP badges, DMs | Agents in own table; joins via bindings | Missing (member model) |
   140|| Agent context | Durable memory engine (Siesta: append-only + compression) | `agent_memory` KV + transcripts + session-id reuse | Partial — deeper seam needed |
   141|| Agent ↔ agent | Mention-driven, DM-capable, **12-in-a-row loop guard** | `internal/a2a` mentions + delegation, **no loop guard** | Guard missing |
   142|| Permissions | Per-agent permissions reported by the founder's demo; Vault adds per-secret ask policies + attribution | Env-based: `USER_REPOS`, session cap, soul boundaries | Missing (model + tables) |
   143|| Secrets/vault | Vault: per-secret Auto/Always-ask/Never + usage attribution | Env vars/secrets, no policy layer | Missing (folded into F-6) |
   144|| Agent hosting | Machines page: shared cloud pool, per-agent CPU/Mem, resize | maquinista's core competency (box/queue management) | Parity — ours |
   145|| Human collaboration | Humans + agents co-members; calls; presence | Single-operator dashboard auth; no user identity | Missing |
   146|| Interactive artifacts | Agent-published HTML apps at `<app>--<ws>.lazeapps.com`, right-panel viewer | None | Missing |
   147|| Read model | Feed/threads/badges over everything | Timeline per agent (`/api/agents/:id/timeline`) | Partial |
   148|
   149|## Three structural reads
   150|
   151|1. **Where the channel lives.** Laze made the web app the channel surface and kept platform
   152|   integrations as fans-out. maquinista made Telegram the channel surface and the dashboard a
   153|   monitor. Adopting Laze's shape means the **dashboard gains a native channel object and
   154|   chat surface** while Telegram remains a first-class delivery/origin — the dual-surface
   155|   pattern (both surfaces write the same inbox/outbox) already exists in
   156|   `arch/messaging.md`, so this is additive, not a rewrite.
   157|2. **Agents as members, not rows.** Every other Laze feature (permissions per agent, DMs,
   158|   channel co-membership, collaboration lines) hangs off one modeling move: **humans and
   159|   agents are members of the same membership universe**. maquinista's `agents has no
   160|   user_id` line is the exact seam to close. This is the deepest change and the enabler for
   161|   items F-4/F-5.
   162|3. **Memory: seam, not port.** Siesta is theirs, young, and inspired by OptMem. maquinista
   163|   already owns transcripts + `agent_memory` KV. The decision is a **structured memory seam**
   164|   (durable, agent-scoped, renderable into souls) that could later back onto Siesta-class
   165|   engines — not a port today.
   166|
   167|## Options Considered
   168|
   169|| Option | What it means | Verdict |
   170||---|---|---|
   171|| A. Status quo | Telegram-only channels; dashboard stays a monitor | Rejected — the owner's directive is to close the gap |
   172|| B. Adopt Laze | Closed source; screenshots-only spec | Rejected on availability alone |
   173|| C. **Evolve dashboard toward Laze's shape** (keep chassis) | Add channel/member model + web chat + permissions + artifacts to the embedded Next.js app | **Chosen** |
   174|| D. Embed a Slack-clone stack (Mattermost/Rocket.Chat) | Buy the chat UI, bridge agents into it | Rejected — second app surface, auth split, abandons the ADR-0003-validated embedded-binary deploy path |
   175|| E. Slack-native instead of web | Ride Slack channels/agents | Rejected — ADR-0009 mapped this lane; it rents the channel model instead of owning it |
   176|
   177|## Decision
   178|
   179|Keep the Go-binary + embedded-Next.js chassis and the Telegram operator loop. Evolve the
   180|dashboard toward Laze's shape along seven missing features, falsifier-first:
   181|
   182|- **F-1 Web channels (the chassis move).** `channels` + `channel_members` tables; channel
   183|  chat surface in the dashboard reusing the timeline components; channel messages are just
   184|  inbox/outbox rows with a channel destination (origin_channel already generalizes beyond
   185|  telegram). Telegram topics keep working unchanged.
   186|- **F-2 Agent DMs + agents directory.** Promote the per-agent timeline page into a chat-like
   187|  DM surface; sidebar directory of agents with handles/status (the "Agents and DMs" section).
   188|- **F-3 A2A loop guard** (Laze-parity, cheap): per agent-pair consecutive-message cap in
   189|  `internal/a2a` delivery — Laze's number is 12; make ours configurable, default 12.
   190|- **F-4 Interactive artifacts / presentations** (the named ask): agent publish command for a
   191|  self-contained HTML bundle → dashboard right-panel viewer (sandboxed iframe) + a hosting
   192|  seam for shareable URLs at `<app>--<workspace>.<house-domain>` via Cloudflare
   193|  (Pages/Workers). The **deck is the flagship artifact type** (live receipt from the talk):
   194|  slide navigation with hash routing, present mode, PDF export — agent-authored talks that
   195|  run in the dashboard panel and beside the chat. Laze's own artifact URLs proved
   196|  ephemeral (the talk deck 404'd `app_not_found` within a day); making ours durable is a
   197|  deliberate differentiator. Viewer-first: hosting behind the seam so the capability
   198|  exists even if hosting is off.
   199|- **F-5 Membership foundation.** `users` table + `agents.owner_user_id` (finally closing the
   200|  `routing.md` defer), humans and agents as `channel_members`. Multi-user dashboard identity
   201|  replaces none/password auth.
   202|- **F-6 Per-agent permissions.** Grant rows (agent → repo/channel/tool-scope/user-visibility)
   203|  replacing `USER_REPOS`/session-cap env as tables; enforced at routing + a2a + dashboard API.
   204|  Laze's Vault receipt sets the target shape: per-secret/per-tool ask policies
   205|  (auto / always-ask / never), usage attribution logged per agent and per key, and grants
   206|  approved in-chat ("allow once") surfacing as channel messages.
   207|- **F-7 Memory seam.** Agent-scoped durable memory beyond KV blocks: typed memory records
   208|  rendered into souls at spawn (soul-and-identity extension), transcript-derived, with an
   209|  engine seam so a Siesta-class backend can slot in later without callers changing. The
   210|  seam's rationale now has the founder's own numbers (LangWatch blog, fetched 01/12): 287,748
   211|  traced API calls, 873 compactions, context cost grows as size^2.5, compaction window
   212|  250k–450k — compaction summaries drop facts, so memory-outside-context is load-bearing
   213|  (Siesta's design: append-only log + a short summary in every prompt + naps the tools
   214|  check). Mechanics (siesta README, fetched 01/12): the compaction core is a port of
   215|  `VictorTaelin/OptMem` — append-only log of one-line memories (280 bytes, fixed width,
   216|  position is identity), a bounded wake of summaries over aligned power-of-two ranges
   217|  (`zoom` opens a tree node into its halves, `recall` searches the raw log), each pair
   218|  compressed by the working agent itself ("same as optmem: it has the context and it's on
   219|  the same account"). Siesta adds: wake re-injected into the prompt every turn via hooks,
   220|  provenance tags, naps checked by string rules (no model) that refuse a summary dropping
   221|  a quote or pinned span. The Grokbot contrast (ADR-0011): Grokbot/OpenBot's
   222|  harness-native auto-compaction squeezes the context in place — whatever the summary
   223|  drops is gone (the context-tax finding above). OptMem/Siesta compact a permanent
   224|  side-log instead: raw entries are never edited, so a dropped fact stays recoverable
   225|  (zoom/recall); siesta's 12-day audit on the Laze agents measured 14% of 467
   226|  post-compaction facts existing only in the wake, 23% late-session. Same loop shape
   227|  (memory as a first-class, agent-written step), opposite loss model.
   228|
   229|### Falsifier-first work items
   230|
   231|- **S-1a (falsifier, 1 d):** artifact spike — one agent publishes a self-contained HTML app;
   232|  dashboard renders it in a sandboxed iframe panel; publish path writes the bundle + a
   233|  shareable URL stub. **Can fail:** if agent-produced HTML can't be safely sandboxed or the
   234|  publish contract is unstable, park hosting and keep the viewer local-only.
   235|- **S-1b (0.5 d):** channels + channel_members migration; backfill zero rows; no behavior
   236|  change until F-1 UI lands.
   237|- **S-2a (0.5 d):** a2a loop guard behind a flag (default on, cap 12).
   238|- **S-3a (1–2 d):** channel chat surface + DM upgrade (F-1/F-2 UI).
   239|- **S-4a (1 d):** users/owner_user_id membership foundation (F-5).
   240|- **S-5a (1 d):** permissions tables + routing/a2a enforcement points (F-6), env flags
   241|  kept as fallback during migration.
   242|- **S-6a (1–2 d):** memory seam design + first typed records (F-7).
   243|
   244|Order: S-1a (the falsifier) → S-1b/S-2a (cheap substrate) → S-3a (the visible product move)
   245|→ S-4a → S-5a → S-6a. Each item is one talk-spec-sized slice; permissions (S-5a) deserves its
   246|own follow-up ADR for the grant schema before implementation.
   247|
   248|## Effort Estimate
   249|
   250|~7–10 days of slices total (revised from 6–9: F-4 grew deck specifics — present mode,
   251|hash-routed slide navigation, PDF export); S-3a (channels + DMs in the web UI) is the
   252|visible milestone; S-1a alone proves or kills the artifact capability the owner named.
   253|
   254|## Non-adoptions
   255|
   256|- **Laze the product:** closed-source; nothing to adopt. The private talk (screenshots-only
   257|  spec) remains the reference for parity targets.
   258|- **Siesta port:** young third-party engine, license "private for now" (repo README,
   259|  fetched 01/12; OptMem ships no LICENSE file either) — nothing legal to vendor;
   260|  maquinista's memory seam (F-7) keeps the backend swappable instead. Revisit if Siesta
   261|  ships a stable standalone API.
   262|- **Video-call integration:** a LangWatch team-ritual feature; maquinista's operator loop
   263|  (the owner + guests) has no need. Revisit if maquinista ever runs a real team.
   264|- **Task/project-board lane (rush / Kanban Code):** LangWatch's daily driver is a task
   265|  board with a queue and per-session cost annotations — a different product lane from
   266|  maquinista's chat/ops surface. Revisit only if maquinista grows real team workflows.
   267|- **BYO-agent join flow:** Laze lets outside agents (Claude Code, Codex, ChatGPT, MCP)
   268|  join via one-time `lzl_` tokens; maquinista's agents are house-built on the box.
   269|  Revisit when external agents need to join a maquinista workspace.
   270|- **Gated proactive action cards (the Chief pattern):** agent holds a draft until a named
   271|  condition resolves, then returns it for the human to send. maquinista's jobs inbox
   272|  already carries approval cards; agent-authored holds are additive later, after F-1/F-2.
   273|- **Slack-clone stack / Slack-native lane:** rejected above (Options D/E).
   274|
   275|## Revisit Triggers
   276|
   277|- Laze ships a public version, pricing page, or documents its artifact-hosting format →
   278|  re-read the spec sections F-1/F-4 against it (deck format: present mode, PDF export,
   279|  ephemeral-vs-durable URLs).
   280|- Laze documents its Vault/grant schema publicly → compare against the S-5a follow-up ADR
   281|  before implementing F-6.
   282|- Siesta publishes a standalone API → re-evaluate as the F-7 backend.
   283|- LangWatch open-sources Laze (org-watch) → full re-benchmark.
   284|
   285|## References
   286|
   287|- Private talk with the Laze founder — Laze production sessions (the owner, 2026-12-01;
   288|  closed source; screenshots-only spec): channels/agents surface, DM with artifact panel,
   289|  loop-guard notice, campaign side panel.
   290|- The founder's private talk (2026-11-30, watched 2026-12-01): origin/company-harness
   291|  frame, component map, the artifact deck (present mode + PDF export), Vault, Machines,
   292|  connect-your-agent modal, gated-action card, task-board daily driver.
   293|- `https://tlc-do-pr-as-4-horas-da-manh--langwatch-99de22.lazeapps.com` — the private talk's deck
   294|  artifact URL (fetched 01/12: 404 `app_not_found` on Cloudflare, headers carry
   295|  `frame-ancestors: https://laze.so https://laze.langwatch.ai` — ephemeral artifact URLs
   296|  behind a Cloudflare hosting seam).
   297|- `https://laze.so/docs/agents/connect.md` — agent-side join doc (fetched 01/12: one-time
   298|  `lzl_` tokens, 30-min expiry, `@lazehq/cli` via npm, `laze agent link --token …`).
   299|- `https://langwatch.ai/blog/context-tax-when-to-compact` — *"When Should a Coding Agent
   300|  Compact? 287k API Calls Measured"* (fetched 01/12: 287,748 calls, 873 compactions,
   301|  context cost ~size^2.5, compact between 250k and 450k tokens).
   302|- `https://share.google/iK6H52ZG8oF9l9pLG` → resolves to `github.com/langwatch` (fetched
   303|  01/12 via r.jina.ai).
   304|- `github.com/langwatch/siesta` — "The engine behind Laze memory" (org repositories page,
   305|  fetched 01/12).
   306|- `github.com/VictorTaelin/OptMem` — OptMem, "Permanent memory for AI
   307|  agents. A 426-token prompt, a script, plug and play" — the compaction core siesta ports
   308|  (fetched 01/12: README + `memo` script; no LICENSE file; ecosystem ports exist for
   309|  Hermes, Pi, OpenCode).
   310|- maquinista: `arch/dashboard.md`, `arch/messaging.md`, `arch/routing.md` (multi-user defer
   311|  quote; MAQ-45/46), `arch/soul-and-identity.md`, `internal/a2a/a2a.go`,
   312|  `internal/a2a/subagent.go:31`, `internal/db/migrations/{007,009,023}_*.sql`,
   313|  `internal/dashboard/web/src/app/(dash)/`.
   314|- Prior art in this lineage: ADR-0007 (kagent), ADR-0009 (product landscape/pricing),
   315|  ADR-0011 (OpenBot ×2).
   316|
   317|## Amendment — 05/12/2026: microVM agents are first-class UI citizens (owner directive)
   318|
   319|The sandbox work landed after this ADR was written (ADR-0010 **Accepted** 05/12; sandbox
   320|plan §9 P4 closed green): agents now run inside Firecracker microVMs with an instance
   321|lifecycle (running / hibernated / stopped / adopted), a fail-closed egress proxy with its
   322|own audit table (`sandbox_egress_audit`), per-agent disk overlays, and VM-side transcripts
   323|the monitor already reads (VMSource). None of it is visible in the dashboard. Directive
   324|(05/12, Telegram): **the microVM features must be usable from the UI.**
   325|
   326|This folds into the ladder as an **F-0 baseline** — smaller than F-1, independent of it:
   327|
   328|- backend badge per agent (`agents.runner_type`: `tmux` | `vm`) + instance lifecycle
   329|  states, including adoption/promotion (`stopped → running`) on daemon restart;
   330|- per-agent egress audit view (host, scheme, credential_ref, status — fail-closed 403
   331|  rows visible; that is the isolation proof operators care about);
   332|- sandbox disk summary (overlays, sizes, the existing GC surfaced — no new GC logic);
   333|- transcripts need NO work (VMSource is already uniform for the dashboard).
   334|
   335|Laze mapping: this is the "Machines" page parity — and ours is the stronger half (owned
   336|silicon, real isolation, egress receipts). Filed as
   337|[MAQ-58](https://linear.app/brisaai/issue/MAQ-58) (Todo + pipeline). The receipt surface
   338|completes ADR-0011's receipts doctrine for the execution substrate itself.
   339|

## Amendment — 18/12/2026: revisit-trigger check (quarterly landscape re-run, with ADR-0009 Rev 5)

All four Revisit Triggers re-checked 2026-12-18 against live pages:

- **T1 — Laze public version / pricing page: FIRED.** `laze.so/pricing` is live (fetched 18/12): Free for up to 2 people; Team $20/mo per member; Growing-team $90/mo for 10 (+$8/mo per additional member). Machine per member: **1 vCPU / 2 GB RAM / 20 GB disk**; "Bring your Claude or Codex plan"; Laze models billed per token from credits. Reads: (a) the machine-per-member spec is a public hardware floor comparable to the F0 COGS ledger (ADR-0009 estimates $2–3.5/user/mo on shared gVisor — Laze's 1vCPU/2GB is the same order); (b) Laze prices per-seat team SaaS; ADR-0009's B2C individual ladder ($9.90/$24.90) is a different shape, not undercut; (c) "Laze models paid per token from credits" is exactly the bundled-token model ADR-0009 Rev 3 rejected — BYOK stays the cleaner promise.
- **T2 — artifact-hosting format documented: NOT FIRED (feature went public instead).** No format spec (`laze.so/docs/artifacts`, `/docs/decks` → 404), but the feature has a public page: **Apps** (`laze.so/apps`, fetched 18/12): ask in a channel → the agent builds it, **gives it a database and fills in your data** → try it in **draft** → **publish**. Laze artifacts are data-backed apps with a draft→publish lifecycle, not static HTML bundles. **F-4 re-scope:** target shape grows from "self-contained HTML bundle" to "agent-authored app with app-scoped data + draft→publish". The S-1a falsifier and viewer-first hosting seam are unchanged and still the first slice — draft/publish and app-scoped data land after the falsifier proves the seam.
- **Vault/grant schema public: PARTIALLY FIRED (feature-documented, not schema).** `laze.so/vault` (fetched 18/12) documents: **four access levels per connection** (admin-capable) — one more than the talk's three (Always ask / Auto / Never); **placeholders, not keys** — agents hold placeholders and the Laze proxy swaps the real key on the way out ("the key never enters the computer"); **identity-follows-requester** — team agents use the asker's accounts ("access follows the person who asked"), schedules run as their creator, outside actions start as drafts; **audit rows per agent/connection** ("Sales Agent · Gmail · Ask · waiting for the owner"). Read: Laze's proxy-swap is exactly the enforcement shape maquinista already owns (fail-closed egress proxy + `sandbox_egress_audit`, ADR-0010) — what's missing is the grant/level tables and the requester-identity model. **F-6 re-scope for S-5a:** grant rows key on **(agent, connection, requester)** with four levels (auto / always-ask / never + one admin-gated level), and routing resolves credentials through the egress proxy by placeholder reference — secrets never ship into agents. The schema-level trigger stays unfired; S-5a still deserves its own ADR, now with a public receipt to compare against.
- **T3 — Siesta standalone: PARTIALLY FIRED.** README (fetched 18/12) now documents standalone use: "it works on its own with any agent that can run a command, the same way optmem does" (`siesta init`, npm-link CLI; memory at `~/.siesta`). License still **none** on the repo; no API. The F-7 engine-seam decision is unchanged — exercising the seam just got cheaper (a CLI-shape backend).
- **T4 — LangWatch open-sources Laze: NOT FIRED.** No `laze` repo in the org (26 repos checked, 18/12).

Also public since the talk (docs index, 18/12): Laze markets Slack / Microsoft Teams / Discord integrations and "Claude Code in the cloud" (keep-your-laptop-shut Claude Code) — the machines/memory layer as the product's selling point, consistent with this ADR's reading that maquinista already owns the machine half (Machines-page parity, F-0).

**Next re-check:** Q1 (2027-01) quarterly cadence, or immediately when the S-5a ADR starts.
