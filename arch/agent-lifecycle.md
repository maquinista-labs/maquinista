# Agent Lifecycle

## Status model

An agent row (`agents.status`) moves through a defined set of states.
Not all transitions are valid; the diagram below shows allowed paths.

```
             ┌─────────┐
             │ spawning │  ← pre-registered before tmux window exists
             └────┬─────┘
                  │ tmux window up + runner ready
                  ▼
    ┌─────────────────────────┐
    │  running / idle / working│  ← live states; mailbox consumer delivers here
    └───────────┬─────────────┘
                │
        ┌───────┴────────┐
        │                │
        ▼                ▼
    ┌────────┐       ┌──────────┐
    │ stopped│       │ archived │  ← soft delete; row kept for history
    └────┬───┘       └──────────┘
         │
         │ reconcile / respawn
         ▼
    (back to spawning)
```

`dead` is a terminal state for agents that exhausted retries or were
hard-killed by the operator. Distinct from `archived` (operator intent)
vs `dead` (system gave up).

`stop_requested = TRUE` is a soft flag. The reconcile loop skips agents
with this flag set, keeping the tmux pane parked rather than respawning.

### Session registration + the doctor (ADR-0018 D5)

`agents.session_id` is registered per runner family:

- **Hook runners** (claude/openclaude): the runner hook (`hook/hook.go`)
  fires on SessionStart and upserts the column — only when `AGENT_ID` +
  `DATABASE_URL` are present in the pane's env. The three spawn paths
  above all inject that env, and the injection is **loud-fail** since
  MAQ-286: a tmux `set-environment`/`send-keys export` that errors kills
  the fresh window and fails the spawn, which DispatchOne reverts to a
  clean `ready` retry (the MAQ-286 cascade was the spawn storm that
  dropped one export and proved the mute path).
- **Hookless runners** (pi, opencode — `runner.HasSessionHook() = false`):
  no hook fires; the monitor's transcript source backfills the column
  from the session header of the transcript it discovers for the row
  (`source_pi.go`/`source_opencode.go`/`source_bridge.go`). The store
  entry only exists once the runner starts its first turn — pi creates
  its transcript lazily, on the first prompt — so a spawned pane still
  waiting for its prompt legitimately has an empty `session_id`.

For hook runners, a **live row (running/idle/working/spawning) with an
empty `session_id`** past the grace window therefore means the hook
never fired: the monitor cannot pair the row with a transcript — zero
outbox rows, zero errors, a silent black hole (P0 A2A incident
06/12/2026). For hookless runners the signature alone proves nothing;
the doctor falls back to the prompt pipeline's own account — see the
sweep rules below.

The daemon doctor (`internal/doctor`, started in `cmd_start.go` after
reconcile) sweeps at boot and every 5 min (`MAQUINISTA_DOCTOR_SWEEP`;
spawn grace `MAQUINISTA_DOCTOR_GRACE`, default 3 m — a fresh pane's hook
needs its startup seconds, and reconciled rows refresh `started_at`).
The sweep is runner-aware (MAQ-274, after the 07/12 healer storm —
thirteen identically-diagnosed cards MAQ-269…MAQ-281, one per healer
respawn, each claiming the sanctioned spawn was unsanctioned while the
real failure was prompt delivery stalled daemon-wide):

- **Hook runners**: empty session past grace files the env-injection
  operator card (the hook should have fired at startup).
- **Hookless runners**: the sweep consults the agent's `agent_inbox`
  rows for delivery evidence — a `dead` row (delivery attempts
  exhausted) files an **undelivered-prompt** card naming the
  sidecar/daemon stall (re-spawning reproduces it); a `processed` row
  with no transcript files a **runner-never-started** card (bad model /
  missing API key / crash); pending or no rows are healthy-waiting and
  are skipped — the inbox machinery owns the wait.

Each cardable row files **one operator card** (ADR-0017): a row in
`operator_cards` (dedup: `(kind, COALESCE(handle, agent_id))`, open-only
partial unique index), a Pipeline-topic announcement, and — when the
tickets env is configured — a Linear issue carrying the `operator`
label in Todo (`pipeline.LinearCardFiler`). The card names the handle,
pane/window, the expected spawn path, and the class diagnosis; it never
auto-repairs (no hand-built env injection, no state surgery). Cards
auto-resolve when the premise heals (`session_id` registers, or the row
leaves the live set) — `resolved_by` records `doctor:healed` /
`doctor:agent-gone`, and the board copy closes to Done best-effort.

The sweep is **tmux-backed only (MAQ-284)**: its premise — env reaches the
pane, so the runner can register a session — does not hold under the
firecracker backend, where `DATABASE_URL` is withheld by design (P4) and
transcripts reach the host via the VM mirror, not a hook. Firecracker
deployments skip the sweep entirely (`Config.SandboxBackend`, the same
no-op contract as `SweepStaleWindowBindings`): an empty `session_id`
there is the mirror pipeline being down — re-spawning reproduces it, and
carding it feeds the heal loop, which mints a healer whose fresh pane
cards again (the 07/12 storm, MAQ-268…287).

## Spawn paths

There are three ways an agent comes into existence:

**Tier-3 implicit spawn** (`cmd/maquinista/spawn_topic_agent.go`)
- Triggered by the first Telegram message to an unbound topic.
- Agent id is deterministic: `t-<chatID>-<threadID>`.
- Pre-registers a row with `status='spawning'` before creating the tmux
  window — this is the duplicate-spawn guard (rapid second message sees
  the marker and reuses the id instead of racing).
- Creates soul from default template, seeds memory blocks.
- Writes `topic_agent_bindings` owner row via routing ladder.

**Dashboard spawn** (`internal/dashboard/web/src/lib/actions.ts:spawnAgentFromDashboard`)
- Operator fills a form in the UI.
- DB-only: inserts `agents` row with `status='stopped'` and
  `tmux_window=''`, plus an `agent_souls` row cloned from the chosen
  template.
- No tmux window, no runner, no Telegram topic at creation time.
- Reconcile loop (`runDashboardAgentReconcile`) provisions the tmux pane
  within ~5 s.
- `RunTopicProvisioner` creates the Telegram forum topic within ~15 s.

**Operator spawn** (`maquinista agent spawn` / orchestrator)
- Direct CLI or orchestrator-driven. Inserts row and launches tmux window
  in one step via `agent.SpawnWithLayout`.

## Reconcile loop

`reconcileAgentPanes` runs at startup and every 5 s via
`runDashboardAgentReconcile`. It finds agents in live/stopped states
whose `tmux_window` is absent or stale and calls `respawnAgent` for each.

`respawnAgent` resolves workspace layout → ensures tmux session →
resolves runner command → `tmux.NewWindow` → waits for runner ready →
updates `agents.tmux_window`.

Before the first respawn of a boot, `agent.SweepStaleWindowBindings`
(MAQ-38) clears every `tmux_window` binding that no longer resolves to a
pane named for the row's own id — tmux window ids (@N) restart with the
tmux server, so post-crash rows would otherwise claim the ids fresh
panes draw and poison the monitor's window→agent attribution (outbox
rows under stale ids, watchdog freshness feeding dead rows). Live-row
collisions are notified once on the Pipeline topic at boot.

Resume semantics: if `agents.session_id` is set (written by the
SessionStart hook), the runner is launched with `--resume <session_id>`
so Claude's conversation history survives restarts.

## Completion contract (pipeline agents, ADR-0008)

A pipeline agent (implementor / reviewer / fixer) ends its round through
exactly one accepted completion verb — `maquinista-done <task-id>
"<summary>"` for implementor and fixer rounds, the final `VERDICT:` line
for reviewers. The contract lives in the souls (migration 035), the CLI
prompt builder, and the review/fix prompt bodies.

What happens when a turn ends without the verb (the monitor observes turn
ends via `agents.last_turn_end_at`):

1. **Nudge (recovery transition).** The owning leg sends exactly ONE
   nudge per round — "your turn ended; finish" — via a guarded-UPDATE
   consume (`agents.turn_end_nudged`) plus the inbox dedup key
   `nudge:<task>:<agent>`. The nudge never completes on the agent's
   behalf.
2. **Silent-success retire.** If silence follows the turn end past the
   freeze bounds, the watchdog retires the round as `silent_success`
   (`task_context.cause`) — WITHOUT burning respawn budget; the
   implementor phase goes straight to `review` when the artifacts allow
   (open PR, branch current, ticket-mapped), else requeues to `ready`.
3. **True-freeze backstop.** No turn end observed (crash, hang mid-turn)
   keeps MAQ-31's semantics: budget burns, past the cap the task parks
   needs-human.

See pipeline.md §Watchdog (turn-end completion contract) for the full
state machine.

## Workspace scopes

See [workspaces.md](workspaces.md).

## TODO

- [ ] Document `task_id IS NOT NULL` agents (orchestrator-owned subtask agents)
- [ ] Document `stop_requested` → graceful shutdown sequence
- [ ] Document `dead` transition conditions
- [ ] Session resume flow end-to-end (hook → session_id → --resume)
