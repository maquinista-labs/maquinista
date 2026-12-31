# Sidecar (per-agent supervisor)

## Goal

Replace the current shared mailbox consumer + monitor poll loop with one
`SidecarRunner` goroutine per live agent. Each sidecar owns:

1. **Inbox drive loop** — listens on `NOTIFY agent_inbox_new`, claims rows
   for its agent, pipes text into the PTY via `PtyDriver`.
2. **Transcript tail** — streams transcript events via `TranscriptTailer`,
   appends `agent_outbox` rows.

Because both concerns live in the same goroutine, `in_reply_to` is
causally correct: the sidecar records the inbox row id before driving,
and every outbox row produced during that turn carries it.

## Current state (transitional)

The sidecar package (`internal/sidecar/sidecar.go`) is complete and
tested. It is **not yet wired** into the main daemon. The current runtime
uses:

- `runMailboxConsumer` — single global goroutine, handles inbox for all
  agents via `FOR UPDATE SKIP LOCKED`.
- `monitor.OutboxWriter` + `ActiveInboxMap` — best-effort `in_reply_to`
  stamping (timing is approximate because monitor polls asynchronously).

This is the gap `per-agent-sidecar.md` closes.

## SidecarRunner interfaces

```go
type PtyDriver interface {
    Drive(ctx context.Context, text string) error
}

type TranscriptTailer interface {
    Tail(ctx context.Context, ch chan<- TranscriptEvent) error
}
```

The production `PtyDriver` dispatches per agent at drive time (MAQ-288):
the sidecar manager re-reads the agents row's canonical `instance_ref`
("<backend>:<id>", MAQ-521) and picks the path from its backend
discriminator, not from the fleet-global backend. A legacy bare handle
keeps the `sandbox.IsTmuxHandle` shape fallback ("@" + decimal index,
tmux `#{window_id}` format ⇒ tmux send-keys; any other bare shape ⇒ VM
PTY attach). This keeps mixed fleets — agentspawn mints tmux-native panes
directly even when `MAQUINISTA_SANDBOX_BACKEND=firecracker` — drivable:
the global backend only decides where NEW panes are minted (spawn-time
concern); the drive path follows the handle the agent actually carries.
The tmux branch
attaches through a dedicated tmux provider seam on the Manager
(`sandboxtmux.Provider`), never the fleet provider — a firecracker
Attach rejects `@N` ids (`vmIDRe` forbids `@`), so riding the fleet
provider would resurrect the bad-instance-id failure. The tmux path keeps
the vanished-window contract (missing window marks the agent stopped,
guarded on status <> 'dead'); the VM path surfaces send errors as inbox
failures with retry.
The production `TranscriptTailer` wraps the monitor's transcript source
for the agent's window.

## First-token stall watch (MAQ-324)

The LLM boundary had no timeout: a leg whose prompt was driven into a live
pane can hang forever BEFORE the model emits its first token (spinner up,
transcript frozen, zero outbox rows, no turn end), and the only recovery was
the freeze watchdog minutes later — whose reviewer respawn burned a review
round (MAQ-318: parked needs-human with zero work done). The watch closes
the gap at the drive path itself, inside `SidecarRunner.processOneInbox`:

1. the transcript watermark (`agents.last_transcript_at`, the MAQ-9 channel
   the freeze arms already trust) is captured BEFORE the drive;
2. after the inbox row is acked, the watch polls the watermark for up to
   `MAQUINISTA_FIRST_TOKEN_TIMEOUT` (default 2m) — only for TASK-SCOPED
   agents (human chat panes keep watchdog-only behavior; blocking the
   sidecar's inbox loop serializes retries against the next claim, which is
   safe because a leg without a first token cannot usefully process another
   prompt);
3. an expired window is a stall. The repair is cheap and IN PLACE: ESC
   cancels the hung request (pi and the claude/opencode TUI family answer
   the interrupt byte), then the SAME prompt re-enters the SAME pane — same
   agent id, same round, nothing the state machine sees. Up to
   `MAQUINISTA_FIRST_TOKEN_RETRIES` (default 2) repairs, then give-up.

Drivers opt into the cancel via the optional `Interrupter` capability (`
Interrupt(ctx)` — the production `ptyDriver` sends the ESC byte through the
same sandbox `Instance` seam as Drive). A driver without it (or a runner
outside the interruptible set) gets observation-only stalls: a re-drive
without the cancel would queue behind the hung request, so the watch reports
and stands down instead of pretending to retry.

Every stall writes a `task_context` observation row with cause
`first_token_stall` (the same value the pipeline watchdog uses for
never-streamed freeze retires — one label for the whole class). A give-up
adds the loud surfaces: one Pipeline note and one ADR-0017 operator card
(`first_token_stall`, deduped per agent while open). The card resolves when
the leg recovers (a later watch window sees growth), when any guarded
retire kills the agent (a dead leg cannot produce its first token), or when
the doctor's kind-agnostic agent-bound janitor sees the row leave the live
set (MAQ-477; `internal/doctor/cardjanitor.go`). The janitor covers every
agent-bound card kind, so no producer-specific stale card can inflate the
dashboard Needs-human pill.
Downstream semantics — the freeze respawn budget does NOT count stall rows
(MAQ-343: infrastructure retries requeue instead of parking), and a
stalled reviewer's respawn re-issues the round without burning one — live in
arch/pipeline.md (First-token stall class, MAQ-324/MAQ-343).

### Handle-shape invariant (MAQ-271 → MAQ-288)

The routing above was specified twice in parallel (MAQ-271 and MAQ-288
landed the same dispatch — one as a `vmDriver` fallback, one as the
per-drive `IsTmuxHandle` dispatch that survives here). The invariant both
carried: the handle spaces are disjoint — tmux window ids are `@` +
decimal index, firecracker instance ids are agent ids guarded by
`vmIDRe`, which forbids `@` — so shape is a total discriminator. A drive
that misroutes burns inbox attempts on `Attach: bad instance id` and
leaves the pane silently un-prompted, the spawn failure the doctor's
`doctor_unregistered_session` card surfaces; the dispatch above is what
keeps that card from firing on mixed fleets.

### Prompt-submit verification (MAQ-342)

A VM leg can show the prompt text in the guest pi input box while the
submit Enter never takes: the first CR can race the TUI's paste/input setup,
and the MAQ-338 retry re-sent the key through `SendKeysWithDelay("", 0)` —
which on the firecracker backend frames an EMPTY bracketed paste before the
CR, reproducing the very framing that lost the first submit. The drive path
now has two layers:

1. **Clean submit retry.** The optional `sandbox.Submitter` capability sends
the backend's native bare Enter (tmux `Enter`, guest PTY raw `\r`, no paste
markers). `ensureSubmitted` uses it after the pane-still-parked check; a
backend without the capability keeps the historical empty-text fallback.
Each retry is followed by the normal settle, so the first attempt that lands
clears the box.
2. **Loud parked event + growth measurement.** After the last Enter still
leaves the prompt parked, the driver returns the typed `SubmitParkedError`;
the sidecar writes a `task_context` observation with cause `prompt_parked`
(plus one Pipeline note on the first inbox attempt) and fails the row into
its normal retry/`dead` lifecycle — not a silent wait for the freeze
watchdog. On a successful drive the sidecar also logs the submit
confirmation: the transcript watermark (`agents.last_transcript_at`) must
advance within `MAQUINISTA_SUBMIT_CONFIRM_TIMEOUT` (default 20s) of the
drive's submit phase, otherwise the journal carries a loud `submit
UNCONFIRMED` line and the first-token watch continues the recovery.

## Migration path

Per `plans/active/per-agent-sidecar.md`:

1. Wire sidecar at reconcile time: when `respawnAgent` creates a tmux
   window, also start a `SidecarRunner` goroutine for that agent.
2. Keep `runMailboxConsumer` alive in parallel during the transition to
   handle agents whose sidecars haven't started yet.
3. Once all agents have sidecars, retire `runMailboxConsumer` and the
   `ActiveInboxMap` shim.
4. Retire the monitor's `OutboxWriter` path (task 1.9).

## Listener lifecycle and connection budget (MAQ-372)

Each sidecar owns one dedicated raw Postgres connection for
`LISTEN agent_inbox_new`, opened through `db.NotifyLoop` — never a pool slot.
The connection lives exactly as long as the sidecar's context:

- `Manager.Sync` reconciles both halves of the live set every daemon tick: it
  spawns sidecars for agents that came online **and retires (cancels) the
  sidecars of agents that left it** (`status` no longer live, empty window, or
  `stop_requested`). The cancelled listener closes immediately, so retired
  agents no longer accumulate backends until daemon shutdown.
- A terminated backend (Postgres restart, `pg_terminate_backend`) is not a
  fatal sidecar exit: `db.NotifyLoop` reconnects with bounded backoff and
  drains the inbox after each reconnect. A lost notification is therefore
  healed by the poll/claim path, not by silently disabling the sidecar.

The same loop backs every singleton listener (relay, dispatcher, inbox echo,
task scheduler, outbox drainer), so pool `MaxConns` sizes only short-lived
query concurrency; the connection budget including listeners is documented in
[database.md](database.md#connection-pooling-and-listen-connections).

## Crash recovery

A crashed sidecar leaves inbox rows in `status='processing'`. Lease
expiry (`lease_expires < NOW()`) makes them eligible for reclaim on the
next sidecar restart or mailbox consumer tick. No manual intervention
required.

## TODO

- [ ] Wire sidecar in respawnAgent / runDashboardAgentReconcile
- [ ] PtyDriver implementation wrapping tmux
- [ ] TranscriptTailer implementation per runner type
- [ ] Retire runMailboxConsumer once all agents have sidecars
- [ ] Retire monitor OutboxWriter path (task 1.9)
