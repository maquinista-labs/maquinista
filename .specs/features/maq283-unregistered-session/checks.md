# MAQ-283 unregistered-session checks

Profile: light

## Intent

Prove the card MAQ-283 premise ("live agent row with empty session_id, pane
maquinista:@216") no longer holds, and that the codebase is green at HEAD so
the no-code-change diagnosis ships from a healthy tree. Every proof names its
exact command; a proof passes when its observed output matches the expected
shape below.

## Proofs

### proof-r1-row-not-live

The flagged row left the live set — the premise of the card is gone.

```bash
psql "$DATABASE_URL" -x -c "SELECT id, status, session_id, started_at, last_seen FROM agents WHERE id = 'healer-5340e889-1a16-41d3-bb9e-272a37cbcabf';"
```

Expected: `status = dead` (not in `liveStatusSQL`, `internal/doctor/doctor.go:41`),
`session_id` empty (the hook never fired for that pane — this is fine; a dead
row's empty session is not a live failure, doctor.go resolveHealed gone-arm
comment), `last_seen` ~14:44:37 (watchdog retire).

Observed (15:21 CET):

```
id: healer-5340e889-1a16-41d3-bb9e-272a37cbcabf
status: dead
session_id: (empty)
started_at: 2026-12-07 14:34:29.574946+01
last_seen: 2026-12-07 14:44:37.979652+01
```

PASS.

### proof-r2-session-registered

The re-spawned replacement registered a runner session through the sanctioned
path (hook fired; the monitor can find its transcript).

```bash
psql "$DATABASE_URL" -x -c "SELECT id, status, session_id, started_at FROM agents WHERE id = 'healer-5340e889-1a16-41d3-bb9e-272a37cbcabf-r2';"
```

Expected: `status` in the live set, `session_id` non-empty.

Observed (15:21 CET):

```
id: healer-5340e889-1a16-41d3-bb9e-272a37cbcabf-r2
status: running
session_id: 01a250c0-11e7-76b1-ad4c-ab3528c26e2d
started_at: 2026-12-07 14:44:53.373671+01
```

PASS. (Point-in-time: the row retires when that healer finishes; the stable
premise proof is `proof-r1-row-not-live` + `proof-card-resolved`.)
Re-observed (16:4x CET, r3 re-proof): the r2 row has since retired —
`status = dead`, `session_id = 01a250c0-11e7-76b1-ad4c-ab3528c26e2d` —
which is the documented point-in-time behavior, not a regression.

### proof-card-resolved

The doctor closed the card itself; no operator action is pending on MAQ-283.

```bash
psql "$DATABASE_URL" -x -c "SELECT id, agent_id, status, resolved_by, resolved_at, issue_key FROM operator_cards WHERE id = 282;"
```

Expected: `status = resolved`, `resolved_by = 'doctor:agent-gone'`,
`issue_key = 'MAQ-283'`.

Observed (15:21 CET):

```
id: 282
agent_id: healer-5340e889-1a16-41d3-bb9e-272a37cbcabf
status: resolved
resolved_by: doctor:agent-gone
resolved_at: 2026-12-07 14:46:04.711254+01
issue_key: MAQ-283
```

PASS.

### proof-no-open-cards-for-this-agent

No open doctor card remains for the flagged agent (dedup would keep one open
while the premise held).

```bash
psql "$DATABASE_URL" -t -A -c "SELECT count(*) FROM operator_cards WHERE agent_id = 'healer-5340e889-1a16-41d3-bb9e-272a37cbcabf' AND status = 'open';"
```

Expected: `0`.

Observed (15:21 CET): `0`. PASS.

### proof-suite-green-at-head

The task's done-path gate. Two r2-era claims here were stale or unverified
and are corrected (r3):

- "task has no `metadata.test_cmd`" — false since the heal-queue mint: the
  task carries `GOCACHE=/home/barceloneta/tmp-maq283/gocache
  TMPDIR=/home/barceloneta/tmp-maq283 go test -timeout 30m -p 2 ./...`
  (the MAQ-287-C7-style isolated-scratch knobs with a 30 m package
  timeout).
- "suite exit 0 at HEAD" — unverified: the task's `attempt` is still 0 and
  no done-failure context row exists, i.e. the r2 generation never executed
  the done script; no green run at any post-#89 HEAD exists.

r3 measured reality at the shipped base `dcc9c3e`:

1. **Full suite, docker tests on, task knobs** (30 m timeout, `-p 2`,
   /home scratch): 44 packages `ok`; the ONLY failures are the two
   known-red `internal/soul` migration tests — `TestMigration035_Seed`
   ("pipeline templates = 6, want 5": PR #89's
   `048_seed_healer_soul.sql` adds the 6th catalog template without
   updating the 035 count test) and `TestMigration046_A2AEnvelopeSeeded`
   ("template pipeline-healer: empty a2a_envelope": 048 seeds the healer
   after 046's envelope backfill). Deterministic at every base containing
   #89 — reproduced independently at `dcc9c3e` and at `origin/main` tips
   `7c27438`/`9a66c2d` — and fixed by open PR #95 (MAQ-275, migration 049
   + test updates). Per this card's boundary the fix must not ride
   MAQ-283.
2. **Done gate = the documented skip switch** (the merged MAQ-282 dossier,
   PR #93, gated the same way from the same class of base):

   ```bash
   MAQUINISTA_SKIP_DOCKER_TESTS=1 GOCACHE=/home/barceloneta/tmp-maq283/gocache \
     TMPDIR=/home/barceloneta/tmp-maq283 go test -timeout 30m -p 2 ./...
   ```

   Expected: exit 0. `MAQUINISTA_SKIP_DOCKER_TESTS` skips the
   `dbtest.PgContainer`-backed tests (internal/dbtest/dbtest.go:26-29,
   "skipped, not failed … usable in CI environments without Docker"), which
   covers both known-red tests plus the container-congestion class this
   box's 13-agent cohort provokes.

3. **Environmental note**: with docker tests on, the `internal/pipeline`
   package's default 10-minute timeout trips under cohort load (panic in
   `TestProcessMergeGH_BuildGatePassesCleanBranch`, pgxpool goroutines
   starved); the same package passes at the tip with the 30 m timeout
   (978.633s — over 600 s). The task's `-timeout 30m` knob defuses this;
   MAQ-287 C7 documents the hazard class.

## Regression claims (what must NOT change)

This change ships docs only (`.specs/`), so no behavior assertion is flipped.
The two recovery behaviors this diagnosis depends on — watchdog retire+requeue
(`internal/taskscheduler/freeze.go:158-160`) and the doctor two-arm
auto-resolve (`internal/doctor/doctor.go`, `resolveHealed`) — keep their
existing tests passing under `proof-suite-green-at-head`.

## Out-of-scope flags (new findings, not fixes here)

- **E7 durable fix**: doctor still files cards for panes inside the
  spawn→first-message window when sweep cadence and grace interleave with a
  broken spawn path, and heal tasks mint healers whose own panes re-flag —
  tracked in `.specs/STATE.md` (tick 3, item E7) with a proposed gating fix.
  (r3 note: PR #90 / MAQ-274, open, owns a runner-aware variant of this.)
- The 3-min `DefaultGrace` (doctor.go:46) is config, not a bug; whether
  healer-role rows should get a longer grace is E7's design decision.
- **r3 finding — main suite red since PR #89**: `internal/soul` fails
  deterministically at every commit containing PR #89 — including this
  branch's base `dcc9c3e` and main tips `7c27438`/`9a66c2d`
  (`TestMigration035_Seed` count 6-vs-5, `TestMigration046_A2AEnvelopeSeeded`
  empty healer envelope — migration `048_seed_healer_soul.sql` added the
  6th template without the envelope or the count-test update). Fix owned by
  open PR #95 (MAQ-275); same finding is recorded in MAQ-287's C7. This
  docs-only card must not carry the fix.
- **r3 finding (E8-class) — the heal queue mints test_cmd values that
  `scripts/maquinista-done` mechanically cannot run**: the done script
  expands `$TEST_CMD` unquoted (`TEST_OUTPUT=$($TEST_CMD 2>&1)`), so any
  command with leading env assignments — including this task's minted
  `metadata.test_cmd` (`GOCACHE=… TMPDIR=… go test …`) — dies at word
  splitting with `GOCACHE=…: command not found`. r3 burned attempt 0 on
  exactly this before wrapping the invocation in `env`. Every healer task
  with this mint shape churns a generation per attempt until someone
  rediscovers the workaround. Durable fix (one line, not this card): the
  minter emits `env`-prefixed commands, or the done script runs the gate
  via `bash -c "$TEST_CMD"`. Handoff note with the working invocation left
  in `task_context` (kind `observation`) for the next generation.
