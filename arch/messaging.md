# Agent Messaging

## One inbox and one outbox per agent

Every agent has a single `agent_inbox` and a single `agent_outbox`. There
is no per-channel inbox. Telegram, the dashboard, agent-to-agent
mentions, and the external-client gateway (ADR-0015, see
`arch/gateway.md` — `origin_channel='gateway'`) all write to the same
inbox table; the agent reads from one place and writes to one place.

```
Telegram message  ──┐
Dashboard message ──┼──→  agent_inbox  ──→  [sidecar]  ──→  tmux PTY
A2A mention       ──┘         │                                   │
                               │                                   ↓
                               │                        [monitor transcript]
                               │                                   │
                               │                                   ↓
                               │                            agent_outbox
                               │                            /           \
                               │                 [dashboard]           [relay]
                               │               reads directly       fans out to
                               │                                channel_deliveries
                               │                                        │
                               │                                  [dispatcher]
                               │                                        │
                               │                                 Telegram API
                               │
                    [inboxecho fanout]  ← non-Telegram rows only
                               │          (origin_channel NOT IN ('telegram','a2a'))
                               ▼
                          inbox_echoes
                               │
                    [inboxecho dispatch]
                               │
                     Telegram API  (👤 sender: text)
```

## Inbox row anatomy

```sql
agent_inbox (
    id              UUID        -- stable handle for in_reply_to FK
    agent_id        TEXT        -- target agent
    origin_channel  TEXT        -- 'telegram' | 'dashboard' | 'a2a'
    origin_user_id  TEXT        -- Telegram user id, operator string, or agent id
    origin_thread_id TEXT       -- Telegram forum topic thread id (telegram only)
    origin_chat_id  BIGINT      -- Telegram group chat id (telegram only)
    external_msg_id TEXT        -- idempotency key (origin_channel, external_msg_id) UNIQUE
    content         JSONB       -- {type:"text", text:"..."} or {control:"interrupt"}
    status          TEXT        -- pending → processing → processed | dead
)
```

The `origin_*` fields are only meaningful for the channel that wrote the
row. Dashboard rows have `origin_thread_id = NULL`. A2A rows have
`origin_channel = 'a2a'` and `origin_user_id` = the sending agent's id.

## Outbox row anatomy

```sql
agent_outbox (
    id              UUID
    agent_id        TEXT        -- producing agent
    in_reply_to     UUID        -- FK → agent_inbox.id of the triggering message
    content         JSONB       -- {type:"text", text:"...", role:"assistant"|"thinking"}
    mentions        JSONB       -- [{agent_id, text}] parsed from content
    status          TEXT        -- pending → routing → routed
)
```

`in_reply_to` is the critical routing hint. The relay uses it to find the
inbox row and extract `origin_chat_id + origin_thread_id` for Telegram
origin delivery.

## How a message moves through the system

1. **Ingest** — Telegram bot handler or dashboard API writes a row to
   `agent_inbox` with `status='pending'`. A `NOTIFY agent_inbox_new` fires.

2. **Consume** — `mailbox_consumer` (single global goroutine) wakes on the
   notification, claims the row (`FOR UPDATE SKIP LOCKED`), records the
   row id in `ActiveInboxMap[agentID]`, sends the text to the agent's tmux
   window via `SendKeysWithDelay`, then acks the row.

   The sidecar prefixes the **coordinator**'s turn with a one-line origin
   header (`[origin: channel=… chat_id=… thread_id=… inbox_id=…]`), because
   the intake contract (ADR-0027) stamps those exact values onto the task
   row and an LLM cannot recover the inbox UUID from the text. The header is
   emitted for any user-authored ask with an origin channel; `thread_id`
   (and `chat_id`) are empty for dashboard rows. Other agents keep the
   historical text-only drive; routed A2A content is never rewritten
   (ADR-0018 D1).

3. **Respond** — Claude runs inside tmux, produces transcript output. The
   monitor's transcript tailer sees the assistant turn, calls
   `OutboxWriter`, which appends a row to `agent_outbox`. It reads
   `ActiveInboxMap[agentID]` to stamp `in_reply_to`. A `NOTIFY
   agent_outbox_new` fires.

   Independently of assistant text, the tailer also records raw transcript
   growth (any offset advance) as `agents.last_transcript_at` (throttled,
   MAQ-9) — liveness for the pipeline watchdog, which must not read a
   mid-command agent's outbox silence as stalled. And when a batch ends on
   an assistant text message — the transcript tail closing the turn — it
   records the sticky `agents.last_turn_end_at` (ADR-0008): the completion
   signal the pipeline's one-shot nudge legs and the freeze-cause
   classifier consume (see pipeline.md §Watchdog, turn-end completion
   contract). MAQ-447: a raw transcript tail in a terminal error run never
   stamps this signal — error entries carry empty content and are dropped
   by the parser, so the batch could otherwise trail older text while the
   runner actually stopped on an error (a false clean close → nudge to a
   dead session + silent-success respawn).

   The same growth tick also inspects the transcript tail for a TURN END
   (assistant message with no pending tool call) on live pipeline agents
   (ADR-0008 F1, MAQ-43): shadow mode — one structured journal line per
   detection plus a boot-cumulative incidence count, no outbox row, no DB
   write, no pipeline action. F2 turns the signal into the completion
   nudge + cause-aware freeze ledger.

4. **Relay** — `maquinista relay` daemon wakes, claims the outbox row,
   runs `fanoutDeliveries`:
   - **Origin leg** — if `in_reply_to` points to a `telegram` inbox row,
     insert one `channel_deliveries` row using `origin_chat_id +
     origin_thread_id`.
   - **Binding leg** — for each `topic_agent_bindings` row with
     `binding_type IN ('owner','observer')`, insert one
     `channel_deliveries` row. This leg fires regardless of `in_reply_to`.
   - Also parses `[@handle: ...]` mentions and enqueues them as new
     `agent_inbox` rows for the target agents.

5. **Dispatch** — `maquinista dispatch` daemon wakes, claims each
   `channel_deliveries` row, calls `TelegramClient.SendMessage(chatID,
   threadID, text)`.

6. **Dashboard** — reads `agent_outbox` directly via
   `GET /api/agents/:id/outbox`. Does not go through
   `channel_deliveries`. Status filter: none — all rows regardless of
   relay status are visible.

## Channel delivery vs direct read

| Consumer | Path | Needs relay+dispatcher? |
|----------|------|------------------------|
| Telegram | `channel_deliveries` → dispatcher → Bot API | Yes |
| Dashboard | `agent_outbox` direct SQL query | No |
| A2A | relay parses mentions → new `agent_inbox` rows | Yes (relay only) |

This means the dashboard shows agent responses immediately once the outbox
row exists, even if the relay and dispatcher are not running.

## A2A send and task delegation (MAQ-449)

Besides the relay's outbox mention fanout, agents (notably the coordinator)
can dispatch immediately through two typed surfaces:

- `a2a.SendToAgent(from, to, text, externalMsgID)` inserts one `agent_inbox`
  row with `from_kind='agent'`, `origin_channel='a2a'` on a `kind='a2a'`
  conversation. The external message id is the idempotency key; a replay
  returns the original row only when that row targets the same agent. Because
  the key is unique per origin channel, reusing a caller-supplied id for a
  different target is refused (`ErrExternalMsgIDConflict`) instead of
  replaying another agent's delivery. The same `a2a.GuardDelivery` pair cap
  applies.
- `a2a.DelegateTask` (CLI: `maquinista delegate --to <handle> --task <id>`)
  requires the sender's `allow_delegation=true`, accepts only a fresh,
  unclaimed `ready` task, makes the target the task's durable
  `owner_agent_id` (refusing a different existing owner), sends the task id in
  the A2A text, records a `delegation` `task_context` row, and stores the
  actual delivery key in `tasks.metadata->>'delegation_msg_id'` so downstream
  readers can resolve a caller-supplied `--external-msg-id`. The owner stamp
  lands only after the inbox delivery exists: a failed send leaves no owner to
  roll back, and a task pre-stamped with `--owner-agent` has that stamp
  released when no prior delivery exists. The task row's `FOR UPDATE` lock
  makes concurrent claims converge on one winner (`ErrTaskOwned` for the
  loser). Terminal tasks and tasks whose PR is already merged/closed are
  refused (`ErrTaskTerminal`) rather than reopened through delegation, and an
  in-flight/claimed task is refused (`ErrTaskNotReady`). Both endpoints are
  canonicalized, so a handle keys the gate, conversation, loop guard, and
  audit row exactly like the id-keyed relay rows. The coordinator discovers
  candidates with `maquinista agents --json`.

Owner-addressed `ready` tasks are reserved for this hand-off: the task
scheduler's claim pass skips them (and journals the skip), so the specialist
that received the A2A message is not raced by an autonomous implementor. An
explicit requeue/reopen clears the live owner; the liveness belt then keys the
reserved row on its recorded delegation delivery rather than excluding it, so
a hand-off that never lands still becomes loud. The belt reads the key from
`metadata->>'delegation_msg_id'`, falling back to the derived
`delegate:<task>:<owner>` for delegations recorded before that stamp existed.

Task progress is not an A2A message loop: the origin projector writes the
lifecycle transitions back to the task's origin thread (see
[pipeline.md](pipeline.md)).

## A2A loop guard (ADR-0012 F-3 / S-2a)

A2A deliveries from one agent to another (relay mention fanout with
`origin_channel='a2a'`, sync `AskAgent` with `origin_channel='a2a:sync'`)
pass through `a2a.GuardDelivery` inside the same transaction as the inbox
insert. It keeps a per-pair consecutive-message count derived from the pair's
`agent_inbox` a2a history (no new table): a send or sync reply by the other
party resets the run. The `N`th consecutive message from the same sender
(`MAQUINISTA_A2A_LOOP_MAX`, default **12**) is blocked and replaced by a
visible system event — an `agent_inbox` row with `from_kind='system'`,
`from_id='a2a-loop-guard'`, `status='processed'`, the pair's
`conversation_id`, and content `{type:"system", event:"a2a_loop_guard",
reason:"consecutive_pair_cap", from, to, consecutive, max, text}` — so the
conversation timeline and agent timeline show the trip instead of silently
dropping the message, plus a daemon log line. The feature flag
`MAQUINISTA_A2A_LOOP_GUARD` defaults on and is read per delivery alongside the
cap (no binary redeploy/rebuild to toggle; `off`/`0`/`false` disables). The
guard does not touch `MaxSpawnDepth`/`SpawnSubagent` delegation semantics.

## Inbox echo pipeline (dashboard → Telegram mirror)

When a user sends a message from the dashboard (or any future non-Telegram
channel), that inbox row needs to appear in the corresponding Telegram topic
alongside the agent's reply. This is handled by a parallel pipeline that
mirrors `agent_inbox` rows to Telegram — the **inbox echo pipeline**.

### How it works

1. **Fanout** (`inboxecho.Run`) — subscribes to `NOTIFY agent_inbox_new`.
   Claims inbox rows where `origin_channel NOT IN ('telegram', 'a2a')`,
   `channel_id IS NULL`, and `echo_processed = FALSE`. For each, inserts one
   `inbox_echoes` row per owner binding (one per subscribed Telegram topic).
   Marks the inbox row `echo_processed = TRUE`. Channel-stamped posts are
   web-only: the dashboard reads them directly, so they are never mirrored to
   Telegram (matching the relay's outbound rule for channel-stamped replies).

2. **Dispatch** (`inboxecho.RunDispatch`) — subscribes to `NOTIFY
   inbox_echo_new`. Claims pending `inbox_echoes` rows, formats the content
   as `👤 <sender>: <text>`, and sends via `TelegramClient.SendMessage`.

### inbox_echoes schema

```sql
inbox_echoes (
    id              UUID
    inbox_id        UUID        -- FK → agent_inbox.id
    channel         TEXT        -- 'telegram' | future: 'slack' | 'discord'
    user_id         TEXT        -- Telegram user id
    thread_id       TEXT        -- Telegram forum topic thread id
    chat_id         BIGINT      -- Telegram group chat id
    status          TEXT        -- pending → sending → sent | failed
    attempts        INT
    external_msg_id BIGINT      -- Telegram message id on success
)
-- UNIQUE (inbox_id, channel, COALESCE(thread_id, ''))
```

### Extending to Slack / Discord

Adding a new channel requires no structural changes:

1. Add a new SELECT leg in `inboxecho/fanout.go:ProcessOne` that inserts
   rows with `channel='slack'` (or `'discord'`) referencing the agent's
   Slack/Discord bindings (new binding table or a new `binding_type`).
2. Add a new dispatcher that claims `WHERE channel='slack'` rows and calls
   the Slack/Discord API.
3. Wire both goroutines into `runOrchestratorSupervised` in `cmd_start.go`.

The `inbox_echoes` table and fanout loop are channel-agnostic by design.

## Web channels and DMs (ADR-0012 F-1 / F-2 / S-3a)

The web chat surface ships over the channel object from migration `059_channels.sql`.
`channels` is the durable room, `channel_members` is its membership universe, and
messages stay in the mailbox tables.

```sql
channels (
    id          UUID        -- stable destination handle
    slug        TEXT        -- human URL key, UNIQUE
    name        TEXT
    kind        TEXT        -- 'channel' | 'dm' (web DMs use the agent timeline today)
    description TEXT
    created_by  TEXT        -- namespaced actor id (no users FK until F-5)
    archived_at TIMESTAMPTZ
    created_at, updated_at
)

channel_members (
    channel_id  UUID        -- FK → channels, cascade
    member_kind TEXT        -- 'user' | 'agent' (the F-1/F-5 membership universe)
    member_id   TEXT        -- agent id today; user id once F-5 lands
    role        TEXT        -- 'owner' | 'member' (not an F-6 permission grant)
    joined_at, last_read_at
    PRIMARY KEY (channel_id, member_kind, member_id)
)
```

Messages stay in `agent_inbox` / `agent_outbox`: both gained a nullable `channel_id`
destination stamp. A channel message is therefore still one inbox/outbox row with a
channel destination, not a second timeline table. Backfill is intentionally zero rows —
Telegram bindings are not rewritten into channels.

S-3a wires the stamp through the existing paths:

- a dashboard channel send writes one `agent_inbox` row per live agent member with
  `origin_channel='dashboard'`, `from_id='operator'`, and `channel_id` set;
- `mailbox.AppendOutbox` inherits `channel_id` from the `in_reply_to` inbox row when
  the outbox writer does not supply one, so agent replies stay on the channel;
- relay mention fanout carries the outbox's `channel_id` onto the A2A inbox rows it
  enqueues, keeping a channel-origin @mention in the same room;
- the channel timeline reads both tables filtered by `channel_id`, taking the latest
  N rows per direction.

Telegram and per-agent dashboard DMs keep `channel_id` NULL. Relay/dispatcher do not
deliver web-channel messages — the web UI reads them from the mailbox tables — and
their Telegram fanout still keys on `origin_channel='telegram'` / topic bindings.
Channels therefore add no routing-ladder tier and no Telegram change.

## Telegram topic bindings

`topic_agent_bindings` maps agents to Telegram forum topics. The relay
uses the binding leg to deliver responses even when there is no triggering
inbox row (e.g. a cron-triggered agent with no inbound message).

```sql
topic_agent_bindings (
    agent_id    TEXT
    binding_type TEXT   -- 'owner' | 'observer'
    user_id     TEXT    -- Telegram user id (required for relay fanout)
    thread_id   TEXT    -- Telegram forum topic message_thread_id
    chat_id     BIGINT  -- Telegram group chat id
)
-- UNIQUE (user_id, thread_id) WHERE binding_type = 'owner'
```

Bindings are the Telegram **topic → agent** map. The canonical
**agent → owner** edge is `agents.owner_user_id` (MAQ-383); owner-binding
inserts/updates sync it through the `membership_agent_owner` trigger, so
routing/session-cap/cost code must not re-derive ownership from bindings.

Dashboard-spawned agents have no binding at creation time. The
`RunTopicProvisioner` background goroutine (15 s interval):
- **Creates** topics for agents without an owner binding.
- **Creates** the Pipeline topic for the synthetic `pipeline` notifier agent
  (`ensurePipelineTopic`, EX-06) — kept out of `provisionMissingTopics`,
  which selects `role='user'` only, since the notifier's role has different
  reconcile semantics.
- **Closes** topics and removes bindings for agents that are archived,
  dead, or deleted so the relay stops delivering to them and the Telegram
  group stays clean.

### Pipeline notifications (EX-06)

Pipeline lifecycle notes (review verdicts, watchdog parks, merge outcomes,
CI-cap questions) are `agent_outbox` rows written by the `pipeline` agent
(migration `036` seed, role `notifier`): `pipeline.Notify` appends one row,
the stock binding leg fans it to `channel_deliveries`, the dispatcher sends
it to the Pipeline topic. No new delivery code — the notifier is just an
agent with a binding. Emissions sit inside guarded task transitions, so a
re-read pass never re-notifies (exactly-once per verdict/merge outcome).
Notification failures are logged and swallowed: a dead Telegram path never
fails a pipeline pass.

Task-aware notes (`pipeline.NotifyTask`) additionally stamp `task_id` into
the outbox content — inert for rendering (the dispatcher reads `text`
only), but it is what makes a notification **reply-commentable** (MAQ-24):
replied-to Telegram message id → `channel_deliveries` → outbox → task_id,
and the reply lands as a PR comment (see `arch/pipeline.md`, "Telegram
reply → PR comment"). Task-scoping is also the rendering seam (MAQ-37):
`NotifyTask` decorates every task-scoped note with the Linear issue URL
and the PR URL when one exists, and notes are written for the human —
`[MAQ-n] <title>` headlines, worker roles instead of internal agent ids,
plain-language status sentences (`arch/pipeline.md`, "Telegram plumbing").
Every card opens with its emoji **and** a readable action name — e.g.
`🆘 Fixer silent — retired and re-armed — [MAQ-n] …` or
`🔄 Re-armed — [MAQ-n] …` — so the icon is a visual cue, not the only
signal (MAQ-428). The action follows the **disposition of the arm that
retired the worker**, not just its role: a respawn-cap park reads
`🆘 Reviewer silent — retired; parked needs-human — [MAQ-n] …`, and an
exhausted first-token-stall budget reads `retired; stopped as an
infrastructure failure`. No card may claim a re-arm when the task was
actually parked or stopped. Ticket/PR link lines keep their explicit
`Ticket:` / `PR:` labels.

## in_reply_to is a routing hint, not required

The relay's binding leg does not need `in_reply_to`. An agent with an
owner binding will always deliver to its Telegram topic regardless. The
origin leg (stamped via `ActiveInboxMap`) is an optimization that routes
responses back to the specific Telegram topic that sent the triggering
message — useful when the same agent is reachable from multiple topics.

## Key files

| File | Role |
|------|------|
| `internal/mailbox/mailbox.go` | Typed wrappers for all inbox/outbox DB ops |
| `internal/mailbox/active_inbox.go` | `ActiveInboxMap` — tracks active inbox row per agent for `in_reply_to` stamping |
| `cmd/maquinista/mailbox_consumer.go` | Claims inbox rows, drives to tmux, updates ActiveInboxMap |
| `internal/monitor/outbox.go` | `NewDBOutboxWriter` — appends outbox rows from transcript events |
| `internal/relay/relay.go` | Fans out outbox rows to `channel_deliveries` |
| `internal/dispatcher/dispatcher.go` | Sends `channel_deliveries` rows via Telegram Bot API |
| `internal/inboxecho/fanout.go` | Fans out non-Telegram inbox rows to `inbox_echoes` |
| `internal/inboxecho/dispatch.go` | Sends `inbox_echoes` rows to Telegram as `👤 sender: text` |
| `internal/bot/topic_provisioner.go` | Creates Telegram topics + bindings for dashboard agents |
| `internal/bot/handlers_inbox.go` | Telegram → `agent_inbox` ingestion |
| `maquinista-ui/src/app/api/agents/[id]/inbox/route.ts` | Dashboard → `agent_inbox` ingestion |
| `maquinista-ui/src/app/api/agents/[id]/outbox/route.ts` | Dashboard reads `agent_outbox` directly |
| `internal/db/migrations/009_mailbox.sql` | Schema for all mailbox tables |
