# Agent Lifecycle

## Status model

An agent row (`agents.status`) moves through a defined set of states.
Not all transitions are valid; the diagram below shows allowed paths.

```
             ┌──────────────┐
             │ provisioning │  ← explicit reconcile-owned boot (dashboard / add / daemon restart)
             │  / spawning  │  ← spawning = topic spawn pre-registered before the pane exists
             └──────┬───────┘
                    │ instance up + runner ready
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
         │ explicit resume only (`maquinista agent spawn`)
         ▼
    provisioning → boot
```

`dead` is a terminal state for agents that exhausted retries, tripped the
reconcile respawn breaker, or were hard-killed by the operator. Distinct
from `archived` (operator intent) vs `dead` (system gave up).

`stopped` is user intent (MAQ-463): the reconcile tick NEVER respawns a
stopped row. Rows reconcile should boot use `provisioning` (dashboard
spawn, `agent add`, the explicit daemon-restart park in `agent.KillAll`).
An explicit resume (`maquinista agent spawn <id>`) clears the breaker and
flips the row to `provisioning`.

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

Two storm guards run BEFORE the runner premise (MAQ-269): healer-role
rows are never carded — the healer is the response path, and each
stalled healer row is a NEW dedup key, so carding a stalled healer
mints card after card (the tier-1 budget bounds fixes per finding, not
the healer→card→healer chain; a stuck healer is the watchdog's +
reaper's problem — on 07/12 the reaper re-dispatched one heal task five
times while the doctor kept carding it); and a row that HAS produced
`agent_outbox` rows is never carded — the card's premise is a SILENT
black hole, and a talking row's monitor pairing is merely lagging
(re-spawning it would kill a working pane).

Each cardable row files **one operator card** (ADR-0017): a row in
`operator_cards` (dedup: `(kind, COALESCE(handle, agent_id))`, open-only
partial unique index), a Pipeline-topic announcement, and — when the
tickets env is configured — a Linear issue carrying the `heal` label in
Todo (`pipeline.LinearCardFiler`, the MAQ-221 heal queue the dedicated
pipeline-healer claims). The card names the handle, pane/window, the
expected spawn path, and the class diagnosis. Cards auto-resolve when the
premise heals (`session_id` registers, or the row leaves the live set) —
`resolved_by` records `doctor:healed` / `doctor:agent-gone`, and the board
copy closes to Done best-effort. Since MAQ-477 the same agent-gone predicate
runs for **every** open card bound to an agent (`internal/doctor/cardjanitor.go`),
not just the doctor kind: the card's premise dies when its agent leaves the
live set, whatever producer filed it (for example the sidecar's
`first_token_stall` cards).

**Tier-1: the deterministic heal seam (MAQ-273).** Since MAQ-273 the card
is the ESCALATION path, not the first response. Before filing, each
finding is matched against the deterministic heal registry
(`internal/heal`; `Config.Registry`, wired to `heal.DefaultRegistry` in
`cmd_start.go`):

- **Known finding (registry hit)** — the doctor applies the fix in place,
  logs the outcome as evidence in the daemon log, and files NO card (card
  filing is a scarce resource: the 07/12 `USAGE_LIMIT_EXCEEDED` quota
  incident retried every sweep while slots were exhausted). The shipped
  fix is `requeue_dead_inbox` (kind `prompt_undelivered`): flip the
  finding's own `agent_inbox` dead rows back to `pending`, attempts reset,
  releasing them to the stock delivery machinery — the storm class is
  usually a transient stall the rows never retry out of. Fixes are
  idempotent and guarded by the same r1-suicide contract as the healer
  soul (migration 048): a fix never restarts/redeploys the orchestrator
  and never touches anything outside the finding's own rows — the heal
  package has no process surface at all (enforced by test).
- **Budget spent** — the per-finding-kind attempt counter
  (`heal_attempts`, migration 050) increments on every applied attempt;
  a finding still detected after `MAQUINISTA_DOCTOR_MAX_AUTO_HEALS`
  (default 3) escalates to exactly ONE heal card whose
  `operator_cards.metadata` embeds `{auto_heal: {kind, fix, attempts,
  history[]}}` (mirrored into the card body), so the spawned healer
  starts from history instead of blind retry 0. Post-escalation sweeps
  apply no further fixes; the open-card dedup holds the line at one.
- **Unknown finding** — no registry entry: cards immediately. Tier-1
  never blocks tier-2.
- **Episode reset** — a counter whose row stops being detected (healed,
  or left the live set) is deleted: a later recurrence starts a fresh
  episode instead of escalating on inherited attempts. The reset keys on
  the ROW, not the class — a requeued row sitting `pending` classifies as
  healthy-waiting (skip) but is still detected, so a persistent stall
  keeps its count and walks to escalation instead of looping tier-1
  forever.

The sweep is **tmux-backed only (MAQ-284)**: its premise — env reaches the
pane, so the runner can register a session — does not hold under the
firecracker backend, where `DATABASE_URL` is withheld by design (P4) and
transcripts reach the host via the VM mirror, not a hook. Firecracker
deployments skip the sweep entirely (`Config.SandboxBackend`, the same
no-op contract as `SweepStaleWindowBindings`): an empty `session_id`
there is the mirror pipeline being down — re-spawning reproduces it, and
carding it feeds the heal loop, which mints a healer whose fresh pane
cards again (the 07/12 storm, MAQ-268…287).

**Firecracker arm: the orphan run-dir sweep (MAQ-293).** The same loop
carries the backend's complementary arm: under the firecracker backend
(`Config.SandboxRunDir` set from the parsed config) every sweep pass
walks `<runDir>/<agentID>/` and collects the space-heavy runtime
artifacts (`disk.img` ≥400MB materialized rootfs, `serial.log`, the
`api.sock`/`vmux.sock*` sockets) of dirs whose firecracker process died
outside the provider's lifecycle — daemon SIGKILL, host crash, hand-
killed FC: the no-orphan `Stop()` only runs on code paths that execute.
A dir is skipped when (a) a live process binds it (one `/proc` cmdline
scan: the `--api-sock`/`--config-file` args name the run dir — the same
authority the dashboard's VM panel derives `running` from), (b) its
mtime is inside the orphan grace (`MAQUINISTA_DOCTOR_ORPHAN_GRACE`,
default 5 m — between `MkdirAll` and `cmd.Start()` the launcher copies
the disk, so a just-booting VM owns a dir no process binds yet), or (c)
it holds FC snapshot artifacts (`snapshot-*` = hibernated, restorable —
their `disk.img` backs the snapshot). The durable record stays:
`transcript/` (the monitor's VMSource), `config.json`, `profile.txt`.
Collection is logged per dir with the bytes reclaimed (Result tally
`Orphans`/`OrphanBytes`), never carded — removal is the fix, nothing is
left for an operator to act on. Under tmux the arm no-ops (nothing there
owns run dirs); the two arms are premise-exclusive by design.

**Task arm: the state-vs-artifact sweep (MAQ-321).** The same loop also
cards tasks whose STATE promises an artifact that does not exist — runs
for EVERY backend (tasks and their PR artifacts are host-side state, so
the tmux-only gate does not apply) and before the backend gate. Two
classes, measured from `tasks.status_since` (migration 051: a trigger
bumps the timestamp whenever status changes — the time-in-state signal
no other table carried):

- **NOPR** (`doctor_ready_no_pr`, grace `MAQUINISTA_DOCTOR_NOPR_GRACE`,
  default 10 m): `ready_to_merge` with `pr_url` NULL. The merge enqueue
  pass requires `pr_url` AND `worktree_path`, so it skips such tasks
  silently every tick — the board counts them Ready to Merge while
  `merge_queue` has no row and nothing advances them.
- **stalled without artifact** (`doctor_stalled_no_artifact`, grace
  `MAQUINISTA_DOCTOR_STALL_GRACE`, default 15 m — wider than the freeze
  watchdog's spawn bound so the sweep never races a working leg):
  pipeline task in `review`/`pending_approval` with `pr_url` NULL and no
  live agents row. The dispatch pass spawns reviewers only for `review`
  tasks WITH a worktree, `pending_approval` is watched by no leg, and a
  pr_url never materializes on its own. Non-pipeline tasks parked in
  review via `MarkReview` are the DESIGNED PR-less exception (no ticket
  mapping = excluded) — carding them was the storm-class false positive
  this doctor just went through. The card names the task's newest freeze
  class (`first_token_stall` / `true_freeze` / `silent_success`/
  unclassified) in its title, body and Pipeline announce (MAQ-343), so
  "why was my leg killed" is answerable from the card itself.

Cards dedup on `(kind, task_id)` (the `operator_cards.task_id` column,
migration 051 — agent columns stay empty), announce on the Pipeline
topic, file via the same Filer, and auto-resolve when the premise heals
(`pr_url` lands, the task leaves the state, a live agent picks it up) or
the task row is deleted (`doctor:healed` / `doctor:task-gone`). Card and
notify ONLY — no tier-1 seam: the doctor cannot invent a PR URL. The
machine-side fix lives one layer earlier: since MAQ-367 the outbox
drainer refuses an `open_pr` whose branch carries no delivered artifact
and re-dispatches the task to `ready` (`redispatchUndelivered`), so a
NOPR stint heals through the normal scheduler/review path; the doctor
card remains the loud fallback and auto-resolves on the status move.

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

**Dashboard spawn** (`maquinista-ui/src/lib/actions.ts:spawnAgentFromDashboard`)
- Operator fills a form in the UI.
- DB-only: inserts `agents` row with `status='provisioning'`, empty
  `instance_ref`/`tmux_window`, plus an `agent_souls` row cloned from the
  chosen template.
- No tmux window, no runner, no Telegram topic at creation time.
- Reconcile loop (`runDashboardAgentReconcile`) provisions the tmux pane
  within ~5 s.
- `RunTopicProvisioner` creates the Telegram forum topic within ~15 s.

**Operator spawn** (`maquinista agent spawn` / orchestrator)
- Direct CLI or orchestrator-driven. Inserts row and launches tmux window
  in one step via `agent.SpawnWithLayout`.

## Reconcile loop

`reconcileAgentPanes` runs at startup and every 5 s via
`runDashboardAgentReconcile`. It finds rows in live/`provisioning` states
whose instance handle is absent or stale and calls `respawnAgent` for each.
It deliberately does NOT select `stopped` rows: stop is user intent, not a
crash to heal.

Each failed respawn increments `agents.respawn_failures` atomically. After
five consecutive failures (MAQ-463) the same UPDATE flips the row to `dead`
and emits exactly one Pipeline alert; the next tick no longer selects the
row, so attempt six cannot happen without an explicit resume.

`respawnAgent` resolves workspace layout → ensures the sandbox session →
resolves runner command → opens the tmux window / boots the VM → waits for
runner ready → updates `agents.instance_ref` (and the tmux-specific
`tmux_window` binding only for tmux legs) and resets the breaker.

Before the first respawn of a boot, `agent.SweepStaleWindowBindings`
(MAQ-38) clears every `tmux_window` binding that no longer resolves to a
pane named for the row's own id — tmux window ids (@N) restart with the
tmux server, so post-crash rows would otherwise claim the ids fresh
panes draw and poison the monitor's window→agent attribution (outbox
rows under stale ids, watchdog freshness feeding dead rows). Live-row
collisions are notified once on the Pipeline topic at boot.

After each pass, `sweepRetiredVMLegs` (MAQ-335) destroys every booted
firecracker leg whose agent row is gone, terminal (`dead`/`archived`),
or operator-killed (`stop_requested`). The leg is joined to its row by
`agents.id` (MAQ-339) — the provider instance id on every backend — not
by `tmux_window` (now tmux-specific; `instance_ref` is the canonical
handle, MAQ-521); keying on `tmux_window` made every newborn VM look like
`row gone` and tore it down mid-boot. Retirement marks the row dead,
but the leg's microVM kept booting until this sweep existed (the retire
kill only spoke tmux; a VM id there is a silent no-op). Plain `stopped`
rows are never touched: they are user intent, and the explicit resume
path flips them to `provisioning` when a boot is wanted. Backend without
`sandbox.Destroyer` (tmux): no-op.

Resume semantics: if `agents.session_id` is set (written by the
SessionStart hook), the runner is launched with `--resume <session_id>`
so Claude's conversation history survives restarts.

## Completion contract (pipeline agents, ADR-0008)

A pipeline agent (implementor / reviewer / fixer) ends its round through
exactly one accepted completion verb — `maquinista-done <task-id>
"<summary>"` for implementor and fixer rounds, the final `VERDICT:` line
for reviewers. The contract lives in the souls (migration 035), the CLI
prompt builder, and the review/fix prompt bodies.

The done verb has two transports over ONE guarded transition (db.MarkDone,
ADR-0008 as amended by MAQ-303): the host pane runs the verbatim script
SQL (scripts/maquinista-done), while a VM guest sends the completion
envelope over vsock port 5005 (see sandbox.md §Completion channel —
internal/completion performs the same guarded transition host-side). The
verb semantics — exactly-once, claim-checked, never a red proof — are
substrate-invariant. Since ADR-0031 VG-1 both transports also refuse a
done whose worktree has tracked, uncommitted files (the ADR-0008 nudge
names them); a dirty tree whose branch already moved (commit ≥ episode
start, or HEAD == recorded PR head) is a silent-success bypass to review,
and untracked files never block.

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
