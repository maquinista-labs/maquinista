# MAQ-281 doctor card (empty session_id, pane maquinista:@214) — plan

## Goal

Resolve the doctor finding `[MAQ-281] Doctor: live agent with empty session_id
(pane maquinista:@214)` correctly. The finding's subject is the agents row
`healer-56bc2239-2eb7-4455-a3a5-4e141fd059fd-r2` (round-2 healer of task
`56bc2239-2eb7-4455-a3a5-4e141fd059fd` / MAQ-270, cwd
`/home/barceloneta/code/maquinista.maq270`, started 14:30:00+01), which the
daemon doctor (ADR-0018 D5) saw live with an empty `agents.session_id`.

## Diagnosis (locate, with evidence)

The card's premise no longer holds, and the failure class it watched did not
recur in this chain. Two sources settle it:

1. **The row left the live set** — `agents` row
   `healer-56bc2239-…-r2` is `status='dead'` (last_seen 14:40:06+01), and its
   pane `maquinista:@214` is gone from `tmux list-windows`. Per the doctor's
   own resolution rule ("a dead row's empty session is not a live failure",
   `internal/doctor/doctor.go` `resolveHealed` arm 2), the card resolved
   itself: `operator_cards` #275 → `status='resolved'`,
   `resolved_by='doctor:agent-gone'`, `resolved_at 14:41:09+01`. No human
   closed it; the state moved under it.
2. **The mechanism claim in the card body is corrected by the merged
   MAQ-282 dossier** (PR #93, commit `7c27438`,
   `.specs/features/doctor-empty-session-282/plan.md`): this deployment runs
   `MAQUINISTA_DEFAULT_RUNNER=pi`, and **pi is hookless** — session binding
   is transcript discovery per cwd (`internal/monitor/source_pi.go`), so an
   empty `session_id` means the sidecar never delivered the first inbox
   prompt, not missing env. The MAQ-282 dossier's timeline proof (wave-1
   spawns 14:14–14:35 all unbound; daemon restart 14:36; wave-2 14:42+ all
   bound) covers this card's subject exactly: r2 spawned 14:30:00 — inside
   the broken pre-restart wave.

## Scope / remediation decision

**Runtime remediation: none — verified no-op.** The card's two prescribed
actions (human re-spawn via a sanctioned path, or manual session binding)
are both moot: the sanctioned re-spawn loop already continued the chain with
sessions binding normally, and manual binding is explicitly banned by the
card ("Doctor must NOT auto-repair this"). A healer hand-patching a resolved
finding would be exactly the one-off the state machine bans.

**Deliverable: this dossier.** Per the pipeline-healer soul, the branch/PR is
the deliverable; here it carries the verification record (checks.md) so the
reviewer can audit the no-op decision on evidence. The task closes through
the normal review path.

## Current state of the affected chain (verified live)

- r1, r2 (the finding's cohort): `dead`, `session_id` empty — the incident.
- r3, r4: both spawned through the sanctioned path and **bound sessions**
  (`01a250bb…`, r4 bound as well) — the empty-session failure class did not
  recur after the daemon restart.
- The underlying task MAQ-270 has since parked `pending_approval`
  (claimed_by r4) — the pipeline's round-cap escape, needs human. That is
  MAQ-270's story, not this card's; flagged here for the operator's
  attention only.
- Box-wide live set is clean:
  `SELECT count(*) FROM agents WHERE status IN ('running','idle','working','spawning') AND (session_id IS NULL OR session_id='')`
  → `0` (as of 16:45+01). The doctor storm is over.

## Non-goals

- No code change: the premise the doctor watched does not hold at HEAD or in
  the live DB; there is nothing at HEAD to fix for this card.
- Not fixing the doctor card body's claude-specific diagnosis paragraph —
  already flagged as an adjacent finding by the MAQ-282 healer (PR #93) and
  addressed upstream by PR #94 ("recognize healer mints").
- **Not fixing the stale `internal/soul` tests that are red at HEAD**
  (`TestMigration035_Seed` expects 5 pipeline templates, finds 6 — migration
  048 seeds `pipeline-healer` but `pipeline_souls_test.go:15-21` was not
  updated; `TestMigration046_A2AEnvelopeSeeded` requires every template to
  carry the A2A envelope, which 048's INSERT omits). Both reproduce in
  isolation on a fresh container at HEAD `670e628` and at `origin/main`
  (`dcc9c3e`+ — no `internal/soul` changes upstream). This blocks every
  healer's `maquinista-done` full-suite gate at fresh checkouts and is
  almost certainly why the heal queue burned so many -rN rounds. **Flagged
  in task_context as its own finding — it deserves one card and one scoped
  fix (test list + a new migration backfilling the healer's envelope), not
  a silent rider on a no-op dossier.**
- Not debugging the `/tmp` gate-clone leak-check flake
  (`mergegate_test.go assertNoGateLeak` fails when a sibling's concurrent
  merge gate materializes `/tmp/maquinista-gateclone-*` mid-run) — shared-box
  interference, observed twice today; flagged in task_context.
- Not debugging the heal-queue thundering herd itself (18 cards → 18
  concurrent healers → load 229) — MAQ-282's dossier flagged the systemic
  gap; MAQ-286's PR #94 and the doctor storm's end already blunted it.

## Risks

- The review path expects a diff; this PR's diff is documentation only. That
  is deliberate: for a self-resolved finding, manufacturing a code change
  would be noise, and the healer soul names needs-human only when the fix is
  out of reach — here the fix already happened (without anyone).
- If a new empty-session_id row appears later, it files a NEW card (dedup
  key is per-agent while open); this closure does not mask future incidents —
  the doctor re-files per ADR-0017 dedup rules.
- The `maquinista-done` gate on this task runs the full suite with
  `MAQUINISTA_SKIP_DOCKER_TESTS=1` (the documented skip switch,
  `internal/dbtest.PgContainer`) because container-per-test churn under the
  sibling-healer stampede makes container-backed tests red for infra
  reasons. Same disclosure and precedent as the merged MAQ-282 checks.md.
