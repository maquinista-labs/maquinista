# MAQ-285 doctor card (empty session_id, pane maquinista:@218) — no-op remediation dossier

## Goal

Resolve the doctor finding `[MAQ-285] Doctor: live agent with empty session_id
(pane maquinista:@218)` (task `eb658ef7-c4ff-431b-b5dc-8044bf7cdaf8`). The
finding's subject is the agents row `healer-eb888f0f-d0a4-40fb-9a31-a17dd25e6530`
(round-1 healer of task `eb888f0f-d0a4-40fb-9a31-a17dd25e6530` / the MAQ-278
card, cwd `/home/barceloneta/code/maquinista.maq278`, started 14:35:00+01),
which the daemon doctor (ADR-0018 D5) saw live with an empty
`agents.session_id`.

This is the same finding class as the merged MAQ-281 (PR #99), MAQ-282
(PR #93) and MAQ-283 (PR #101) dossiers: a wave-1 spawn from the broken
pre-restart window. **Finding of this heal: no remediation is warranted —
the card's premise stopped holding at 14:46:04+01, before any healer
touched it, and the underlying work the zombie existed to do is already
merged.** This spec is the deliverable; it contains no code change.

## Round-history note (why this fix round exists)

Healer rounds r2–r4 diagnosed exactly this zero-diff outcome and recorded it
in `task_context`, but shipped no artifact: no spec, no commit, no push, no
PR — so review round 1 correctly returned `request_changes` ("the claimed
implementation does not exist"). This fix round delivers the missing
artifacts: this dossier (`plan.md` + `checks.md`), the branch commit, the
pushed branch, and the PR with the AGENTS.md-mandated title/body.

## Diagnosis (evidence-backed timeline, all times 2026-12-07 CET)

1. **14:35:00** — r1 `healer-eb888f0f…` spawns inside the broken pre-restart
   wave (wave-1 spawns 14:14–14:35 all unbound; daemon restart 14:36:01,
   documented by the merged MAQ-282 dossier, PR #93). Its `/work-on-task`
   prompt was **never enqueued**: `SELECT count(*) FROM agent_inbox WHERE
   agent_id='healer-eb888f0f-…'` → `0`. With no first message reaching the
   pane, pi (hookless — session binding is transcript discovery per cwd,
   `internal/monitor/source_pi.go`) never creates a session, so
   `agents.session_id` stays empty. Zero `agent_outbox` rows confirm the
   black hole the card describes.
2. **14:41:04** — the doctor's sweep (`detectSQL`,
   `internal/doctor/doctor.go:170-181`: live rows past the 3 min grace,
   `DefaultGrace` doctor.go:65, live set `liveStatusSQL` doctor.go:60) files
   card #284 (`operator_cards`, kind `doctor_unregistered_session`, dedup
   key = the raw id — pipeline workers carry no handle, `dedupKey()`
   doctor.go:160-165) → Linear issue MAQ-285 → heal task `eb658ef7`.
3. **14:45:08** — the watchdog retires the frozen r1 ("no outbox activity
   for 30m0s past the 10m0s spawn grace", `task_context` observation;
   retire + requeue in one tx, `internal/taskscheduler/freeze.go:160`). The
   row leaves the live set (`status='dead'`, last_seen 14:45:08) and its
   pane `maquinista:@218` disappears (absent from `tmux list-panes -a`).
4. **14:45:24** — the scheduler re-spawns r2 through the sanctioned path
   with `AGENT_ID`/`DATABASE_URL` injected; the hook fires and
   `session_id = 01a250c0-8987-71ae-b878-ecf08eaef826` registers.
5. **14:46:04** — **the card resolves itself** via `resolveHealed` gone-arm
   (`internal/doctor/doctor.go:399-404`: "the row left the live set … a dead
   row's empty session is not a live failure"): card #284 →
   `status='resolved'`, `resolved_by='doctor:agent-gone'`. No human closed
   it; the state moved under it.
6. **Aftermath** — the sanctioned re-spawn chain completed the underlying
   job: r2 (frozen 15:16:18, retired) → r3, which bound
   `01a250dc-eabf-77f9-9ef3-fd7ea21a8a1c` and carried task `eb888f0f`
   (the MAQ-278 card) to `status='done'`, `pr_state='merged'`.

Point 6 is what makes this card strictly moot, beyond the usual
self-resolution: the card's prescribed human action ("re-spawn the agent
through the sanctioned path, or bind the session manually") targets a spawn
whose **work product is already merged** — there is nothing left to re-spawn
or bind. The box-wide live set is clean (`count(*)` of live rows with empty
`session_id` → `0`), so the failure class is not recurring.

## Scope / remediation decision

**Runtime remediation: none — verified no-op.**

- The sanctioned re-spawn loop already healed the chain (r2/r3 bound
  sessions normally).
- Manual session binding is explicitly forbidden by the card ("Doctor must
  NOT auto-repair this — binding another spawn's state by hand is exactly
  the one-off the state machine bans").
- The zombie's underlying task is done + merged; re-running it would
  duplicate merged work.

**Deliverable: this dossier.** Per the healer/fixer soul, the branch/PR is
the deliverable; here it carries the diagnosis and the proof record
(`checks.md`) so the reviewer can audit the no-op decision on evidence. The
task closes through the normal review path.

## Non-goals

- No code change: the premise the doctor watched does not hold at HEAD or in
  the live DB; there is nothing at HEAD to fix for this card.
- Not fixing the card body's claude-hook mechanism paragraph — this
  deployment runs `MAQUINISTA_DEFAULT_RUNNER=pi`, which is hookless;
  corrected upstream by the merged MAQ-282 dossier (PR #93) and its
  follow-ups.
- Not touching the doctor-storm systemic gap (18 self-referential healer
  cards minted while young panes predate their first message) — tracked as
  item E7 in `.specs/STATE.md`; deserves its own scoped fix, not a rider on
  a no-op dossier.

## Risks

- The review path expects a diff; this PR's diff is documentation only.
  That is deliberate and precedented: MAQ-281 (PR #99) and MAQ-283 (PR #101)
  merged as docs-only dossiers for the same finding class. Manufacturing a
  code change for a self-resolved finding would be noise.
- If a new empty-`session_id` row appears later, the doctor files a NEW card
  (dedup key is per-agent while open); this closure masks nothing.

## Proof plan

See `checks.md`: every claim above is re-verified with exact commands
against the live DB (`$DATABASE_URL`, read-only SELECTs — no manual state
flips anywhere), plus the full suite gate at HEAD `de12130`, which is green
**without** the `MAQUINISTA_SKIP_DOCKER_TESTS` skip switch the r2/r3 context
rows planned around: PR #91 (merged at `de12130`) landed migration 049
(healer `a2a_envelope` backfill) and the `internal/soul` test updates, so
the cohort-wide blocker those rounds flagged is gone.
