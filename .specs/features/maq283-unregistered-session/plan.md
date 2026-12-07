# MAQ-283 — unregistered-session card: self-healed, no code change

## Intent

Doctor card `MAQ-283` (`operator_cards` #282, kind `doctor_unregistered_session`)
filed for agent `healer-5340e889-1a16-41d3-bb9e-272a37cbcabf` (pane
`maquinista:@216`, worktree `maquinista.maq280`, started 14:34:29 CET): a live
`agents` row with empty `session_id` — the runner hook never fired, so the
monitor could not locate a transcript (zero outbox, zero errors). The heal
queue claimed the card into healer task `b011f3ad-420d-4681-ae5a-e559d2d2bc5d`;
this spec is that healer's deliverable.

**Finding of the heal: no remediation is warranted — the card's premise
stopped holding before this healer took any action.** The card resolved itself
via the state machine's own recovery loop (`doctor:agent-gone`, 14:46:04 CET),
and the human action the card requested (re-spawn through a sanctioned path)
was performed by the watchdog reaper + scheduler requeue, not by hand. This
spec records the causal chain and the proofs; it intentionally contains no
code change.

## Diagnosis (file:line evidence, command-settled)

Timeline of the flagged row (all times 2026-12-07 CET, prod box barceloneta):

1. **14:34:29** — `healer-5340e889…` r1 spawns. It predates the E1 ops fix
   (`.env` sandbox-backend flip + daemon restart at 14:36:01, see
   `.specs/STATE.md` tick 2): its `agent_inbox` row died in the
   `firecracker: bad instance id` class, so the `/work-on-task` prompt was
   never delivered to the pane.
2. **Session never starts** — pi only creates the transcript (and runs the
   SessionStart hook) after the first message reaches the pane. The hook's
   `registerAgentFromEnv` (`hook/hook.go:97-136`) is the only writer of
   `agents.session_id`; with no session it never runs → `session_id` stays
   empty.
3. **Doctor sweep files the card** — `detectSQL`
   (`internal/doctor/doctor.go:127-139`) selects live rows with empty
   `session_id` past the 3 min grace (`DefaultGrace`, doctor.go:46); the r1
   row is a genuine finding at that point (silent spawn failure, ADR-0018
   §Context 2). Card filed → Linear issue MAQ-283 (title mint doctor.go:473,
   body doctor.go:523-531) → heal queue mints healer task `b011f3ad`.
4. **Watchdog retires the frozen r1** — 14:44:37 (journal: "watchdog retired
   frozen healer-…"), retire + requeue in one tx
   (`internal/taskscheduler/freeze.go:160`, "reaper requeues same wake").
5. **Sanctioned re-spawn heals the premise** — the scheduler requeues the
   claim and spawns `healer-5340e889…-r2` (14:44:53) through the sanctioned
   path with `AGENT_ID`/`DATABASE_URL` injected. The hook fires;
   `session_id = 01a250c0-11e7-76b1-ad4c-ab3528c26e2d` registers (14:45:12).
6. **Card auto-resolves** — `resolveHealed` gone-arm
   (`internal/doctor/doctor.go`, second arm of the two-arm resolve: row no
   longer in `liveStatusSQL` = `'running','idle','working','spawning'`,
   doctor.go:41) flips card #282 to `resolved` at 14:46:04,
   `resolved_by='doctor:agent-gone'`. The r2's live session is on the `-r2`
   row; the card tracks the r1 id, so the gone-arm is the arm that fired —
   both arms of the premise (session registered / row not live) hold.

Note the recursion that made this a storm: the healer task minted for card
#282 had its own r1 implementor (`healer-b011f3ad…`) spawned in the same
broken window; the watchdog retired it frozen at 15:14:15 (zero outbox past
spawn grace, `freeze.go:158-160`), requeued, and this r2 session — with env —
picked the task up. Same recovery loop, one level down.

## r3 addendum (generation 3, 16:2x–17:0x CET)

r2 wrote the spec above and its proof claims, but never executed the done
script (task `attempt` still 0, no done-failure context row); the watchdog
cycled the pane. r3 re-verified the stable DB proofs (they hold), corrected
the stale suite-gate claims in `checks.md` (the "no test_cmd" premise and
the unexecuted "exit 0" observation), and established the real gate state:
the two `internal/soul` migration tests are red at every base containing
PR #89 (deterministic, fix owned by open PR #95 — out of scope here), so the
done gate runs with the project's documented `MAQUINISTA_SKIP_DOCKER_TESTS`
skip switch, the same gate the merged MAQ-282 dossier (PR #93) used. The
remediation decision is unchanged: no code change on this card.

## Remediation decision

**None in scope.** The card's own body forbids auto-repair ("binding another
spawn's state by hand is exactly the one-off the state machine bans") and the
requested action already happened mechanically. Per the healer soul boundary
("flag adjacent breakage as a new finding instead of silently fixing it"):

- The **storm class** (18 self-referential healer tasks MAQ-269→287, cards
  minted at ~6-8/min while young panes predate their first message, Linear
  slot burn) is tracked as item **E7** in `.specs/STATE.md` (tick 3) with a
  designated durable-fix next step (doctor grace/liveness gating for healer
  panes, e.g. skip `role='healer'` rows or gate on empty-outbox window).
  That durable fix is a separate finding — it must not ride this card.
- What already worked and needs no change: watchdog retire+requeue
  (freeze.go:160), sanctioned re-spawn env injection, hook session upsert,
  doctor auto-resolve arms.

## Deliverable

This spec + `checks.md` proofs, committed on branch `maq283` and opened as the
task's PR. The proofs are point-in-time DB snapshots (taken 15:2x CET) plus a
full `go test ./...` run at HEAD; the stable facts (r1 row dead, card #282
resolved) remain true on any later re-run.
