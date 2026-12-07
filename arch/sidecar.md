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
the sidecar manager re-reads the agents row's instance handle
(`tmux_window` column — carries the substrate id for both backends) and
chooses by shape, not by the fleet-global backend. `sandbox.IsTmuxHandle`
("@" + decimal index, tmux `#{window_id}` format) ⇒ tmux send-keys path;
any other shape under a firecracker provider ⇒ VM PTY attach. This keeps
mixed fleets — agentspawn mints tmux-native panes directly even when
`MAQUINISTA_SANDBOX_BACKEND=firecracker` — drivable: the global backend
only decides where NEW panes are minted (spawn-time concern); the drive
path follows the handle the agent actually carries. The tmux branch
attaches through a dedicated tmux provider seam on the Manager
(`sandboxtmux.Provider`), never the fleet provider — a firecracker
Attach rejects `@N` ids (`vmIDRe` forbids `@`), so riding the fleet
provider would resurrect the bad-instance-id failure. The tmux path keeps
the vanished-window contract (missing window marks the agent stopped,
guarded on status <> 'dead'); the VM path surfaces send errors as inbox
failures with retry.
The production `TranscriptTailer` wraps the monitor's transcript source
for the agent's window.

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

## Migration path

Per `plans/active/per-agent-sidecar.md`:

1. Wire sidecar at reconcile time: when `respawnAgent` creates a tmux
   window, also start a `SidecarRunner` goroutine for that agent.
2. Keep `runMailboxConsumer` alive in parallel during the transition to
   handle agents whose sidecars haven't started yet.
3. Once all agents have sidecars, retire `runMailboxConsumer` and the
   `ActiveInboxMap` shim.
4. Retire the monitor's `OutboxWriter` path (task 1.9).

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
