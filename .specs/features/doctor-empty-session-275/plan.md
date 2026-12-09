# MAQ-275 doctor card (empty session_id, pane maquinista:@208) — plan

## Goal

Resolve the doctor finding `[MAQ-275] Doctor: live agent with empty session_id
(pane maquinista:@208)` correctly. The finding's subject is the agents row
`healer-7ec93302-9e25-4059-8117-f7ba1bc6d785` (r1 implementor of task
`7ec93302` / MAQ-271, cwd `maquinista.maq271`, started 14:24:29+01), which the
daemon doctor (ADR-0018 D5) saw live with an empty `agents.session_id`.

## Diagnosis (locate, with evidence)

Same class and same pre-restart wave as MAQ-282 (dossier
`.specs/features/doctor-empty-session-282/`, merged as PR #93): the card body
asserts the claude runner hook (`hook/hook.go`) never fired because
AGENT_ID/DATABASE_URL never reached the pane env. Production runs
`MAQUINISTA_DEFAULT_RUNNER=pi` and **pi is hookless** —
`internal/monitor/source_pi.go` backfills `agents.session_id` by locating the
session file for the row's cwd, and pi creates the session JSONL lazily on the
first delivered message. An empty `session_id` on a pi agent means the sidecar
never delivered the first inbox prompt — not a failed env injection. The
subject row (spawned 14:24:29) sits squarely inside the twelve-spawn wave
14:14:14 → 14:35:15 that the MAQ-282 dossier proves all went unbound for that
reason, with the 14:36 daemon restart as the delta that healed binding for
every later spawn.

Timeline proof (all times 2026-12-07 CET, from `agents` / `operator_cards` /
`tasks`):

- 14:24:29 — subject row spawned (pi, window `@208`, cwd
  `maquinista.maq271`), `session_id` empty.
- 14:28:13 — doctor filed the card: `operator_cards` #266,
  kind `doctor_unregistered_session`.
- 14:29:14 — heal task `eecb7954` (this task) created; its r1 healer spawned
  14:29:29, also unbound (still inside the pre-restart wave).
- 14:35:30 — subject row's `last_seen`; the task-scheduler watchdog reaped it
  (`status='dead'`) after the 10-minute spawn grace with zero outbox activity.
- 14:36:01 — doctor sweep resolved the card itself:
  `operator_cards` #266 → `status='resolved'`, `resolved_by='doctor:agent-gone'`.
- 14:36 — orchestrator daemon restart (per the MAQ-282 dossier timeline).
- 14:36:04 → onward — every subsequent spawn binds: task `7ec93302`'s r2
  (14:36:04) and r6 (16:15:33) both bound and healthy; this task's own r2
  (14:39:35) and r3 (16:25:01) both bound.

## Scope / remediation decision

**Runtime remediation: none — verified no-op.** The card's two prescribed
actions (human re-spawn via a sanctioned path, or manual session binding) are
both moot and one is banned:

- The card auto-resolved through the state machine's own sweep
  (`doctor:agent-gone`) eleven minutes after filing — the subject row left the
  live set, which is the card's own documented auto-resolve condition.
- The sanctioned re-spawn loop already healed the underlying work without any
  hand-patching: task `7ec93302` progressed r1 (dead, unbound — the incident)
  → r2/r6 (bound, healthy) and now sits in `status='review'` with a PR.
- Manual binding is explicitly forbidden by the card ("Doctor must NOT
  auto-repair this — binding another spawn's state by hand is exactly the
  one-off the state machine bans").

Per the pipeline-healer contract this task therefore delivers the
evidence-backed verdict instead of a runtime patch: this dossier is the
verification record (see `checks.md` for the DB proofs and gate runs).

## Adjacent red gates surfaced by this round (all fixed on this branch)

While proving r2's no-op verdict, the round's `go test ./...` gate surfaced
three real gate defects at HEAD (independent of this card's finding):

1. **Soul red gate** (r2's find, remediation = PR #95's original content):
   `TestMigration046_A2AEnvelopeSeeded` — migration 048 seeded the
   `pipeline-healer` soul template *after* 046's guarded `a2a_envelope`
   backfill had run, so the healer template (and every soul cloned from it)
   shipped with an empty envelope, silently breaking ADR-0018 D1 ("protocol
   born with the agent") for exactly the agent class the pipeline spawns to
   heal itself. `TestMigration035_Seed` additionally hardcoded the pipeline-%
   template count to the EX-02 set of 5, so 048's legitimate 6th template
   read as a stale-count failure. Fixed: guarded + idempotent migration
   `049_a2a_envelope_backfill.sql` re-issues 046's backfill; the 035 count
   assertion derives from an explicit `seededOutside035` list.

2. **Gate-leak false positive** (r3): `TestRunMergeDrainPass_TestGateLoopsFixerThenParks`
   failed with `gate worktree(s) leaked under /tmp` — `assertNoGateLeak`
   globs the SHARED TempDir while sibling healer panes run the same suite
   concurrently (3+ live `pipeline.test` processes during the run; one live
   sibling clone observed at check time). A neighbor's LIVE clone read as
   this run's leak → false changes_requested, and the merge gate of any
   pipeline-touching PR hits the same trap under fleet load. Fixed:
   `gateTree` stamps `owner.pid` into every clone root; the new `gateLeaks`
   helper skips live-foreign-owner trees, still flags unmarked / dead-owner /
   own trees; hermetic regression test `TestGateLeaksConcurrentOwner` runs
   against a private root so it cannot pollute the TempDir sibling suites
   are globbing.

3. **The 10-minute package alarm** (r3): `internal/pipeline` failed four
   consecutive runs at exactly `600.1s` — go test's stock per-package
   timeout. The panic traces were misread as a testcontainers hang at first
   (the `Reaper.connect.func1` frame is the normally-parked termination
   goroutine); the timestamps in the package log prove the suite was
   progressing normally the whole window, and the alarm caught a fresh test
   1s into startup. Pipeline is the heaviest container churner (container
   per test, ~50 scenarios); under the concurrent healer fleet it needs
   longer than 10m per package. Every test that got to run passed. Fixed at
   both gates that bake in the 10m assumption:
   - `scripts/maquinista-done` (implementor done-gate): default test cmd is
     now `go test -timeout 30m ./...`.
   - merge gate (`mergegate.go`): `testGateTimeout` 10m → 30m, and
     `testGateCmd` now carries `-timeout 25m` so the package alarm sits
     below the gate budget — a real hang yields the go-test panic report
     (with stacks) instead of a silent subprocess kill.
   - `internal/dbtest.PgContainer` additionally bounds each container-start
     attempt (180s ctx deadline — the docker API calls inside `Run` run on
     the given ctx and can otherwise block indefinitely under a congested
     daemon), terminates the partial container, and retries once before
     falling back to the pre-existing skip policy. This converts a
     multi-minute dockerd stall into a bounded retry instead of a dead
     package.

The dossier + these remediations share the branch/PR so the reviewer sees
the no-op verdict and the gate repairs it surfaced in one review.

## r5 resolution (2026-12-09): rebase onto post-#91 main

PR #91 (MAQ-287, the complete soul carrier per the r1 verification note)
merged while this branch waited, carrying the scoped backfill
(`049_healer_a2a_envelope.sql`) AND the third soul fix this branch lacked
(`wantReasoning["pipeline-healer"] = "standard"` in TestPipelineDispatchExtras).
Rebase resolution:

- **Our `049_a2a_envelope_backfill.sql` dropped** — numbering collision with
  main's `049_healer_a2a_envelope.sql`, which already remediated the only row
  046 left empty (verified live: `SELECT count(*) ... WHERE a2a_envelope=''`
  → 0 templates, 0 agent_souls). Ours was broader (all empty envelopes) but
  post-#91 it fires on zero rows — dead weight with a confusing name.
- **Soul tests keep our `seededOutside035` delta** — still absent from main;
  it makes TestMigration035_Seed derive the pipeline-% count instead of
  hardcoding it.
- **`-p 1` (MAQ-277, merged meanwhile) combined with our `-timeout 25m`**:
  `testGateCmd = ["go", "test", "-p", "1", "-timeout", "25m"]` — serialization
  against container-churn OOM AND the package alarm below the 30m gate budget;
  gate-leg assertions re-anchored to `go test -p 1 -timeout 25m`.
- **Leak-check model: ours (pid markers) replaces main's snapshot canary.**
  MAQ-277 independently landed `gateDirsAtStart`/`gateLeak`/
  `TestGateLeakClassification` for the same incident (two overlapping gates
  red-ing each other). The two models contradict on one case: a mid-run
  crashed sibling (ours: dead-owner → leak NOW; snapshot: born-mid-run →
  never), and the snapshot false-positives on siblings that started before
  our binary (the exact fleet-load red this branch documents). The
  pid-marker model subsumes every case the snapshot test pinned: host tree
  not a leak ✓, concurrent live sibling not a leak ✓ (stronger: regardless
  of start order), previous-run survivor = leak ✓. Only residual gap is
  pid-reuse on an abandoned marker (astronomically unlikely mid-suite); the
  snapshot variant is retired with the subsumption recorded here.
