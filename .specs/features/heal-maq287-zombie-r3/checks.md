# Heal MAQ-287 checks

Profile: light

## Intent

Prove the MAQ-287 finding healed through the machine's own transitions (no
manual state writes), and that the two PR #89 regressions blocking the
healer completion contract are fixed at this HEAD. Every claim names the
exact command whose exit code settles it (tlc-spec-lean: grounded claims,
no prose proofs).

Note on validators: tlc-spec-lean `validate_plan.py` / `validate_checks.py`
/ `check_commit.py` are absent on this box (same precedent as
docs/run-logs/2026-10-02-pilot-ex07.md) — checks below are hand-written,
each with a command-exit proof.

## Checks

### C1 — the card auto-resolved, no hand closure

```
psql "$DATABASE_URL" -c "SELECT status, resolved_by, resolved_at FROM operator_cards WHERE dedup_key='healer-7171fe9b-5c21-45c6-8293-22889eb10122-r3';"
```
Expected: `resolved | doctor:agent-gone | 2026-12-07 14:46:04+01`. The
resolver must be the doctor sweep (internal/doctor/doctor.go resolveHealed
"gone" arm), not a manual flip.

### C2 — the zombie row left the live set

```
psql "$DATABASE_URL" -c "SELECT status FROM agents WHERE id='healer-7171fe9b-5c21-45c6-8293-22889eb10122-r3';"
```
Expected: `dead`. Pane @220 gone:
`tmux list-panes -a -F '#{pane_id}' | grep -c '%220'` → `0`.

### C3 — the sanctioned respawn replaced the zombie and delivery works

```
psql "$DATABASE_URL" -c "SELECT session_id IS NOT NULL AND session_id <> '' AS has_sid FROM agents WHERE id='healer-7171fe9b-5c21-45c6-8293-22889eb10122-r4';"
psql "$DATABASE_URL" -c "SELECT status, claimed_by, claimed_at FROM tasks WHERE id='7171fe9b-5c21-45c6-8293-22889eb10122';"
```
Expected: r4 `has_sid = t` (prompt delivery restored post-restart: its
inbox row was enqueued 14:45:54.794, processed 14:45:55.304, ~0.5 s);
the underlying MAQ-269 heal task (7171fe9b) carries a live claim from the
next generation (r4 worked it, ran done, and reset on the red suite — see
its `test_failure` context row at 15:00:18, attempt 0/3 — then r5
claimed). The claim chain progressing generation-over-generation is the
state machine working; the red suite churning it is exactly what C5–C7
unblock.

### C4 — the dead generations never received a prompt (E1 root cause)

```
psql "$DATABASE_URL" -c "SELECT count(*) FROM agent_inbox WHERE agent_id IN ('healer-7171fe9b-5c21-45c6-8293-22889eb10122','healer-7171fe9b-5c21-45c6-8293-22889eb10122-r2','healer-7171fe9b-5c21-45c6-8293-22889eb10122-r3');"
```
Expected: `0`. Combined with the watchdog freeze rows in `task_context`
(14:24:44 / 14:35:30 / 14:45:39, "no outbox activity past the 10m0s spawn
grace") this pins prompt delivery — not spawn env — as the failure (E1).

### C5 — every soul template carries the A2A envelope (ADR-0018 D1 / AC1)

```
go test ./internal/soul/ -run 'TestMigration046_A2AEnvelopeSeeded' -count=1
```
Expected: pass. Red on main since 048 seeded `pipeline-healer` envelope-less
(failures reproduced at origin/main 216a5af before the fix); green after
migration 049 backfills it.

### C6 — the catalog count and dispatch extras cover the healer template

```
go test ./internal/soul/ -run 'TestMigration035_Seed|TestPipelineDispatchExtras' -count=1
```
Expected: pass (catalog = 6 `pipeline-%` templates including the healer;
its reasoning_class `standard` asserted).

### C7 — the whole suite is green at HEAD (the done gate)

```
go test ./...
```
Expected: exit 0. This is the exact command `scripts/maquinista-done` runs.
Two hazards documented live while proving this check:

1. Real failures fixed by this branch: `TestMigration035_Seed` (catalog
   count) and `TestMigration046_A2AEnvelopeSeeded` (healer envelope) —
   red on main since PR #89, reproduced at origin/main 216a5af before the
   fix.
2. Environmental, not code: /tmp (2.7G) exhausts when the storm cohort's
   healers run full suites concurrently ("no space left on device" in
   t.TempDir + testlog writes, seen 15:19–15:25); a concurrent
   `go clean -cache` on the shared `~/.cache/go-build` deleted entries
   mid-compile ("could not import … no such file or directory", killed
   MAQ-269 r4's done at 15:00:18 and this task's first done ~15:30); and
   the merge-gate tests scan the SHARED /tmp for leaked
   `maquinista-gateclone-*` dirs, so one pane's orphaned dir (from a
   disk-full cleanup failure) fails the gate tests in every concurrent
   pane (seen 16:21, dir gone on its own by 16:30 — transient).
   Proof run therefore: shared cache warmed first (`go build ./...`),
   go temp redirected to /home (`TMPDIR=$HOME/gotmp GOTMPDIR=$HOME/gotmp`),
   `go test -timeout 30m ./...` → 42 pkgs ok + the 5 gate-test fails on
   the foreign leaked dir, which then passes solo:
   `go test -timeout 30m ./internal/pipeline/` → ok. Same gates, no
   skipped tests; only scratch disk + timeout headroom move.

### C8 — no manual state writes in the heal

Audit trail: every write to task/live state in this episode came from a
pipeline component (watchdog retire rows in `task_context`, doctor
resolve rows in `operator_cards` keyed `doctor:agent-gone`) or from the
worker verbs (`maquinista-observe` context rows, agent_id
`healer-a6b1e124-…`). No `UPDATE agents/tasks/operator_cards` was issued
by the healer.
