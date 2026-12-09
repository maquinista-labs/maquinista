# Tmux session-name fnmatch collision — exact-match existence

ADR-0017 heal card MAQ-270 (doctor: live agent with empty session_id,
pane maquinista:@204). The carded row self-resolved (dead, card resolved
`doctor:agent-gone` 14:28), but the diagnosis (task 56bc2239 context
observations, 07/12) exposed a structural defect that produced the whole
card family (MAQ-270..287) and leaves every production pane homed inside
a foreign session.

## Failure (grounded)

`internal/tmux/tmux.go` `SessionExists` answers existence via
`tmux has-session -t <name>`. tmux resolves `-t` targets with
fnmatch(3): `has-session -t maquinista` also matches `maquinista-e2e`.
Verified live on barceloneta 07/12 (~15:2x, tmux 3.5a, shared default
socket, only session `maquinista-e2e` up):

- `tmux has-session -t maquinista` → exit 0 (wrong: no such session)
- `tmux has-session -t =maquinista` → `can't find session: maquinista`
- `tmux new-window -t maquinista …` → window lands in `maquinista-e2e`

Production (`maquinista.service`, `TMUX_SESSION_NAME=maquinista`) and the
e2e harness (`maquinista-e2e`) share the default tmux server. Because the
fnmatch hit short-circuits `EnsureSession`, the real `maquinista` session
is never created and **every daemon-spawned pane — implementors,
reviewers, fixers, healers — is physically homed in `maquinista-e2e`**
while `agents.tmux_session` records `maquinista`.

Destructive corollary, code-verified:
`cmd/maquinista/cmd_orchestrator.go` `runOrchestratorStop` Phase 5 does
`if tmux.SessionExists(sessionName) { tmux.KillSession(sessionName) }`.
`SessionExists('maquinista')` returns true on the fnmatch hit and
`kill-session -t maquinista` wipes `maquinista-e2e` — massacring every
pane of BOTH deployments mid-turn (the 14:44–14:46 mass pane death that
fed the doctor's 14:46 `agent-gone` sweep is consistent with a
session-level kill only production panes were exposed to, because they
were homed in the foreign session).

tmux prefers the exact-name match once it exists (verified: with both
sessions up, `-t maquinista` targeted the real `maquinista`), so fixing
existence checking alone repairs placement and isolation. All other
helpers target `session:@N` / `session:windowName`; with the exact
session existing, resolution is exact-preferred, and window ids (`@N`)
are globally unique anyway.

## Remediation (smallest safe)

1. `SessionExists(name)` lists `tmux list-sessions -F '#{session_name}'`
   and compares names **exactly**. This fixes `EnsureSession` (creates
   the true session when only a prefix-collision lives) and the
   `orchestrator stop` guard (skips the kill when the exact session is
   absent — a kill of a non-existent exact name is already tolered via
   `IsWindowDead`).
2. `KillSession(session)` targets `=<session>` (tmux's disable-fnmatch
   prefix) — a destructive op must never glob. Guarded call sites keep
   their behavior; the `=` form errors `can't find session` for missing
   exact names, which `IsWindowDead` already maps to nil.

No call-site changes; no state-machine change; no schema change.

## Out of scope (filed as task-context observations, 07/12)

- Heal-queue self-cannibalization (per-attempt `-rN` dedup keys filing a
  new Linear issue per failed healer attempt).
- Watchdog requeue lag (~30 min/attempt) vs prompt dead-pane detection.
- pi dying after consecutive empty assistant messages (provider flakiness).
- Hardcoded `tmux_session='maquinista'` in `orchestrator.EnsureAgent`,
  `a2a/subagent.go`, `cmd_agent.go` (non-production spawn paths).

## Handoff

Single file (`internal/tmux/tmux.go`), ~20 lines, one new test file —
one slice, no split.
