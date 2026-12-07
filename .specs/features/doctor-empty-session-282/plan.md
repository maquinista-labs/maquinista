# MAQ-282 doctor card (empty session_id, pane maquinista:@215) — plan

## Goal

Resolve the doctor finding `[MAQ-282] Doctor: live agent with empty session_id
(pane maquinista:@215)` correctly. The finding's subject is the agents row
`healer-c638ef80-cca1-4b79-8b46-8e29652cf850` (r1 implementor of task
`c638ef80` / MAQ-281, cwd `maquinista.maq281`, started 14:34:14+01), which the
daemon doctor (ADR-0018 D5) saw live with an empty `agents.session_id`.

## Diagnosis (locate, with evidence)

The card's own body is wrong about the mechanism for this deployment. It
asserts the claude runner hook (`hook/hook.go`) never fired because
AGENT_ID/DATABASE_URL never reached the pane env. Production runs
`MAQUINISTA_DEFAULT_RUNNER=pi` (`/home/barceloneta/code/maquinista/.env`) and
**pi is hookless** — `internal/monitor/source_pi.go`:

> Session discovery is hookless: pi has no SessionStart hook, so the bot
> writes a preliminary agents row and this source backfills
> `agents.session_id` by locating the session file for the row's cwd.

pi creates its session JSONL lazily on the first delivered message (see
`STATE.md` FILA E1 evidence: a spawned pane with no first message creates no
transcript). So an empty `session_id` on a pi agent means the sidecar never
delivered the first inbox prompt to that pane — there is no transcript to
discover, and no env fix would have changed that.

Timeline proof (all times 2026-12-07 CET, from `agents` / `operator_cards`):

- 14:14:14 → 14:35:15 — twelve consecutive task-scheduler healer spawns
  (5-minute cadence), every one with `session_id IS NULL`. Same spawn code
  that later binds fine, so the spawn-path env gate
  (`agentspawn.ResolveRunnerCmd`, which injects AGENT_ID + DATABASE_URL when
  `cfg.DatabaseURL != ""` and `SandboxBackend != "firecracker"`; prod .env has
  the URL present and `MAQUINISTA_SANDBOX_BACKEND=tmux`) was not the delta.
- 14:36 — orchestrator daemon restarted (PID 350826, checkout
  `/home/barceloneta/code/maquinista` @ `670e628`, the heal-queue merge).
- 14:42:05 → 14:43:22 — next dispatch wave (r2 spawns): every row bound a
  `session_id` within seconds of spawn. The delta is the daemon restart, i.e.
  the pre-restart boot's runtime state (sidecar first-message delivery /
  monitor pi discovery), not a code regression at HEAD.
- 14:44:37 — the card's subject row left the live set (watchdog reap,
  ~10 min spawn grace + idle bound).
- 14:46:04 — doctor sweep resolved the card itself:
  `operator_cards` #281 → `status='resolved'`, `resolved_by='doctor:agent-gone'`
  (`internal/doctor/doctor.go` `resolveHealed` arm 2: "a dead row's empty
  session is not a live failure").

## Scope / remediation decision

**Runtime remediation: none — verified no-op.** The card's two prescribed
actions (human re-spawn via a sanctioned path, or manual session binding) are
both moot: the sanctioned path already re-spawned the underlying task
(MAQ-281 `-r2` bound session `01a250bf…`; live `-r3` on window
`maquinista-e2e:@268` holds session `01a250dc…` and is healthy), and manual
binding is explicitly banned by the card ("Doctor must NOT auto-repair
this"). A healer hand-patching a resolved finding would be exactly the
one-off the state machine bans.

**Deliverable: this dossier.** Per the pipeline-healer soul, the branch/PR is
the deliverable; here it carries the verification record (checks.md) so the
reviewer can audit the no-op decision on evidence. The task closes through
the normal review path.

## Non-goals

- No code change: the premise the doctor watched (live row, empty session_id)
  does not hold at HEAD or in the live DB; there is nothing at HEAD to fix
  for this card.
- Not fixing the doctor card body's claude-specific diagnosis paragraph
  (`internal/doctor/doctor.go` `unregisteredCardBody`) — flagged as an
  adjacent finding in task context; a separate card should make it
  runner-aware.
- Not fixing the systemic gap that self-resolved heal cards leave claimed
  healer tasks with no sanctioned no-op closure (12+ sibling healers froze
  into the 30-minute watchdog) — flagged in task context for its own finding.
- Not debugging STATE.md FILA E1 (first message not injected into fresh pi
  panes) — that is the upstream cause and already has an owner/tick loop.

## Risks

- The review path expects a diff; this PR's diff is documentation only. That
  is deliberate: for a self-resolved finding, manufacturing a code change
  would be noise, and the healer soul names needs-human only when the fix is
  out of reach — here the fix already happened (without anyone).
- If a new empty-session_id row appears later, it files a NEW card (dedup key
  is per-agent while open); this closure does not mask future incidents —
  the doctor re-files per ADR-0017 dedup rules.
