# ADR-0018: A2A envelope lives in the soul — P0 premise-walk verdict and mailbox hygiene

- **Status:** Accepted (owner GO, 2026-12-06)
- **Date:** 2026-12-06
- **Deciders:** repo owner
- **Scope:** `soul_templates` / `agent_souls` seeds (`internal/db/migrations/016_agent_souls.sql` line) and the soul→prompt surface, `internal/relay` (content dedupe, `conversation_id` backfill), the monitor sources' fresh-bind offset behavior (`internal/monitor/source_*.go`), and a daemon-side doctor for unregistered agents (`hook/hook.go`, `cmd/maquinista/cmd_start.go`, operator cards per ADR-0017). Extends ADR-0014 (envelope v1, P0 gate); supersedes nothing.

## Context

ADR-0014 spec'd envelope v1 — `[@agent_id: text]`, one envelope per reply except
the final turn, self-mention dropped, chain dies on the first envelope-less
reply — and gated Brisar-class A2A on a P0 premise walk.

The P0 walk ran on prod 06/12/2026 (pair: `blazing-comet-drift` claude ↔
`approvals` pi; executed walk evidence at
[docs/run-logs/2026-12-06-p0-a2a-walk.md](../docs/run-logs/2026-12-06-p0-a2a-walk.md) —
merged to `main` 06/12/2026 from branch `p0-a2a-walk-runlog` @ `f432e49`):

**Mechanics PASS.** transcript → monitor/OutboxSink → `agent_outbox` → relay →
`agent_inbox` → wake/reply → `channel_deliveries`, 4/4 `sent` with the split
render by owner thread; zero manual rows; honest `<outbox-uuid>:<target>`
lineage; `kind='a2a'` conversation created by the relay itself
(`ensureA2AConversation`, `internal/relay/relay.go:269`).

**Protocol autonomy FAIL at T2.** `approvals` confirmed the seed's codename and
returned its own — with no envelope. The chain died per the rule.

Four structural findings sit under that verdict:

1. **The envelope lives nowhere.** `rg -i envelope internal/prompt
   internal/db/migrations` returns zero hits. The relay delivers only the
   inner mention text (`internal/relay/mentions.go`), so protocol rules do not
   survive routing: the first delivery of a conversation carries no persistent
   obligation, and nothing in the receiving agent's identity knows the rule.
2. **Unregistered spawn fails silently.** `hook/hook.go:97-106` upserts
   `session_id` only when `AGENT_ID` + `DATABASE_URL` are in the runner env;
   the sanctioned spawn paths all inject it (`internal/agentspawn/agentspawn.go:183`,
   `internal/agent/agent.go:220`, `internal/bot/minuano_commands.go:433`), but
   the P0 pane was launched by hand outside them → `agents.session_id` empty →
   the claude source cannot locate the transcript → zero outbox rows, no error
   surfaced anywhere.
3. **Replay classes exist at both ends.** A fresh bind of an unknown session
   key reads from byte 0 (`ReadNewEntries` in `internal/monitor/source_claude.go:136`,
   `source_openclaude.go:88`, `source_opencode.go:268`, `source_pi.go:652`,
   `source_vm.go:94`); and the P0 restart race duplicated T1 (old daemon
   emitted 17:04:25, surgical-offset restart re-emitted 17:04:57) because
   relay-side dedupe is keyed by message id/user+thread at fanout
   (`relay.go:133` `fanoutDeliveries`), not by content.
4. **`conversation_id` is NULL on monitor-written outbox rows**
   (`internal/monitor/sink_outbox.go`) because the conversation only comes into
   existence when the relay routes (`ensureA2AConversation`). Evidence queries
   degrade to `created_at` windows.

## Decision

**D1 — Envelope discipline is soul-level, never transport-level.** Every
a2a-capable agent's soul (soul template seed + per-agent instantiation) carries
a fixed envelope section: one envelope per reply except the final turn,
self-mention dropped, chain dies on a missing envelope. The relay keeps
delivering inner text only and must never prepend protocol instructions to
routed content.

**D2 — Content dedupe in the relay.** `ProcessOne` (`relay.go:63`) collapses
outbox rows with identical `(agent_id, normalized-content hash)` inside a short
window: mark the row dup (no fanout), keep the first. Covers restart races,
offset surgery, and any future double-emit path.

**D3 — Fresh bind anchors at EOF.** The first observation of an unknown session
key starts at the current file size, not byte 0. Accepted cost: a turn written
inside the bind gap needs a human seed to re-trigger. Replay pollution (8 stale
envelopes measured in P0 pre-flight) is strictly worse than a lost wake.

**D4 — Relay backfills `conversation_id`.** After routing resolves or creates
the conversation, the relay updates the outbox row so evidence joins directly.

**D5 — Doctor for unregistered agents.** Daemon boot plus a periodic sweep
flags running agents whose `session_id` is empty (hook never fired) and files
an ADR-0017 operator card. Silent unregistered spawn becomes a visible
operator action instead of a black hole.

### Alternatives rejected

- *Relay injects protocol directives on first delivery* (D1): makes the
  protocol peer-dependent and pollutes channel-visible text; the walk falsified
  per-message propagation outright.
- *Dedupe in the monitor before emit* (D2): covers one emit path, not the class.
- *Replay from 0 with inbox-level dedupe* (D3): the Telegram bell cannot be
  unrung; stale mentions would fire in a live group.
- *Sink pre-resolves the conversation at emit* (D4): the conversation does not
  exist until routing creates it.

## Consequences

- Souls become protocol carriers: editing envelope rules is a soul-template
  change re-issued to live agents, never a relay change.
- D2 needs a small TTL knob; two legitimately identical turns inside the window
  collapse — accepted with a short window plus a logged dup marker.
- D3 changes initial `monitor_state` offsets for NEW sessions only; tracked
  sessions keep their offsets.
- D5 gives operator cards a new producer and closes the P0 silent-failure class.
- The migration backfill stamps `agent_souls.updated_at = NOW()`, so the
  resume catch-up (`internal/memory/resume_catchup.go` `soulSince`) emits a
  one-time spurious "## Soul updated" section per live agent after
  `./maquinista migrate`. Accepted noise — every soul genuinely did change.

## Releases

- **R-01a** — D5 doctor (boot + sweep → operator card).
- **R-01b** — D1 envelope section in soul templates/seeds (+ prompt tests).
- **R-02** — D2 relay content dedupe.
- **R-03** — D3 EOF anchor across monitor sources.
- **R-04** — D4 `conversation_id` backfill (evidence.sql reverts to direct join).
- **R-05** — clean P1 re-walk: 6 turns, single T1, envelope held to the final
  turn — gate for ADR-0014 P1.
