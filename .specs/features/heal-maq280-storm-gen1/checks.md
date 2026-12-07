# Heal MAQ-280 checks

Profile: light

## Intent

Prove the MAQ-280 finding healed through the machine's own transitions (no
manual state writes), that the storm's fuel is gone, and that the two
code-level follow-ups are owned elsewhere (PR #90 class fix, PR #91 gate
fix) — so this completion legitimately ships evidence only. Every claim
names the exact command whose exit code settles it (tlc-spec-lean:
grounded claims, no prose proofs).

Note on validators: tlc-spec-lean `validate_plan.py` / `validate_checks.py`
/ `check_commit.py` are absent on this box (same precedent as
`heal-maq287-zombie-r3` and docs/run-logs/2026-10-02-pilot-ex07.md) —
checks below are hand-written, each with a command-exit proof. `$PGURL` is
the prod pool (`DATABASE_URL` of the daemon's `.env`).

## Checks

### C1 — the card auto-resolved, no hand closure

```
psql "$PGURL" -c "SELECT status, resolved_by, resolved_at FROM operator_cards WHERE dedup_key='healer-a883d521-1b9a-46f4-90b1-c898339b33be' AND kind='doctor_unregistered_session';"
```
Observed (15:59 CET): `resolved | doctor:agent-gone | 2026-12-07
14:41:09.073509+01`. The resolver is the doctor sweep
(internal/doctor/doctor.go `resolveHealed` "gone" arm), not a manual flip.

### C2 — the flagged row left the live set

```
psql "$PGURL" -c "SELECT status, session_id IS NULL OR session_id='' AS sid_empty FROM agents WHERE id='healer-a883d521-1b9a-46f4-90b1-c898339b33be';"
tmux list-windows -t maquinista -F '#{window_id}' | grep -c '@213'
```
Observed: `dead | t`; grep count `0` (pane @213 gone).

### C3 — the sanctioned respawn replaced the zombie and registered a session

```
psql "$PGURL" -c "SELECT session_id, tmux_window, status FROM agents WHERE id='healer-a883d521-1b9a-46f4-90b1-c898339b33be-r2';"
tmux list-windows -t maquinista -F '#{window_id} #{window_name}' | grep '@228'
```
Observed: `01a250bb-7447-7049-8ab6-8f8cb47a7896 | @228 | idle`; window
alive. This is the card body's requested action ("re-spawn the agent
through the sanctioned path") already executed by the scheduler: r2
minted via `agentspawn.SpawnFresh` at 14:39:50.781785, prompt delivered
(first outbox row 14:40:19), 48 outbox rows to date — r2 is the author of
PR #90, the storm's durable fix.

### C4 — the zombie never received a prompt (E1 root cause)

```
psql "$PGURL" -c "SELECT count(*) AS r1_outbox FROM agent_outbox WHERE agent_id='healer-a883d521-1b9a-46f4-90b1-c898339b33be';"
```
Observed: `0`. Zero transcript output + empty session + watchdog freeze
("no outbox activity past the 10m0s spawn grace") pins prompt delivery —
not spawn env — as the failure (STATE.md E1 chain,
internal/sidecar/manager.go:162 `driverFor`).

### C5 — the watchdog retired the zombie (state transition, not a kill)

```
journalctl -u maquinista.service --since "14:39" --until "14:41" | grep a883d521
```
Observed: `14:39:50 taskscheduler: watchdog retired frozen
healer-a883d521-1b9a-46f4-90b1-c898339b33be — reaper requeues same wake`
followed by `14:39:50 sidecar manager: spawned sidecar for agent
healer-a883d521-…-r2` (post-restart daemon pid 350826): retire → requeue →
sanctioned respawn, same wake.

### C6 — the environment root cause is flipped at the operator layer

```
grep SANDBOX_BACKEND /home/barceloneta/code/maquinista/.env /home/barceloneta/code/maquinista/.env.bak-20261207
```
Observed: `.env` → `tmux`; `.env.bak-20261207` → `firecracker`
(backup taken 14:35, restart 14:36:01 — before r2's healthy spawn at
14:39:50). The fix is config + restart by the operator loop, not agent
state surgery; recorded here as provenance.

### C7 — the storm's fuel is gone: no open doctor cards, none minted since

```
psql "$PGURL" -c "SELECT count(*) FILTER (WHERE status='open') AS open_cards, count(*) AS total, max(created_at) AS newest FROM operator_cards WHERE kind='doctor_unregistered_session';"
```
Observed (16:00 CET): `0 open / 105 total / newest 14:41:04` — no new
card in ~80 min across all sweeps (5-min cadence), and every storm card
(MAQ-278…287 cohort) is `resolved` `doctor:agent-gone`. The
self-referential loop (card → healer spawn → young pane → card) is
starved; its durable prevention is PR #90's runner-aware sweep.

### C8 — the class fix is owned and mergeable (no duplicate here)

```
gh pr view 90 --repo maquinista-labs/maquinista --json state,mergeable,files --jq '{state,mergeable,files:[.files[].path]}'
```
Observed: `OPEN`, `MERGEABLE`, files `internal/doctor/doctor.go`,
`internal/doctor/doctor_test.go`, `arch/agent-lifecycle.md`,
`arch/database.md` — runner-aware session cards + `healer` in
`expectedSpawn` (the exact misdiagnosis printed on this card's body) +
arch docs + tests. This branch touches none of those files.

C8 merge-time re-run (r5, 21:3x CET): `OPEN`, now `CONFLICTING` (main
moved past it), same file set. The `healer`-mint half of its scope
already landed on main via #94 (cf12bd7, doctor cards recognize healer
mints + fail loud on dropped pane env); the runner-aware session cards
remain #90's surface.

C9 merge-time re-run (r5): PR #91 is `MERGED` (de12130 on main) — the
shared done gate is green at current base; both tests pass on the merged
branch:

```
cd /home/barceloneta/code/maquinista.maq280 && go test ./internal/soul/ -run 'TestMigration046_A2AEnvelopeSeeded|TestMigration035_Seed' -count=1
```
Observed (r5): `ok  internal/soul` — the gate fix landed; C9's original
observations are kept verbatim as episode evidence.

### C10 — this branch compiles and vets clean (its own surface)

```
cd /home/barceloneta/code/maquinista.maq280 && go build ./... && go vet ./internal/doctor/
```
Observed: both pass. The branch adds only `.specs/features/
heal-maq280-storm-gen1/{plan.md,checks.md}` (markdown, no Go surface).

C10 merge-time re-run (r5, over the tree AFTER `git merge origin/main`,
merge commit 50ba7c0): `go build ./...` exit 0, `go vet ./internal/doctor/`
exit 0.

### C11 — main is an ancestor of the pushed head (ADR-0008 artifacts)

```
cd /home/barceloneta/code/maquinista.maq280 && git merge-base --is-ancestor origin/main HEAD && echo OK
git status --porcelain | wc -l
gh pr view 96 --repo maquinista-labs/maquinista --json mergeable,mergeStateStatus,headRefOid --jq '{mergeable,mergeStateStatus,headRefOid}'
```
Observed (r5, post-merge pre-push): `OK`; porcelain count `0`; PR #96
`MERGEABLE`/`CLEAN` with head OID equal to local HEAD. This is the
ADR-0008 silent-success artifacts check (`BranchUpToDate` in production
calls `IsAncestor(origin/main, HEAD)` + dirty-tree veto): with it green,
a turn-end observed without a done verb retires the worker and flips the
task straight to 'review' — no respawn burned (internal/taskscheduler/
freeze.go `retireSilentSuccess`).

### C12 — fix round (r5 fixer): the 5 gate failures were environmental + a stale-local-`main` gate-selection bug, both healed (no code change)

The parked episode (human comment 21:2x CET): "test gate failed on branch
maq280 after 5 gate failure(s)". Queue evidence (`merge_queue`, task
5340e889): entries 244/246/247 are re-open markers, not failures; **245**
= build gate could not run — `git worktree add` died with `No space left
on device` materializing the gate tree (environmental; `/tmp` now 1.5G
free, no litter); **248** = `test gate failed: \`go test ./internal/pipeline
./internal/sidecar ./internal/soul ./internal/taskscheduler\` fails`. A
docs-only branch must never have received that command at all — the gate
should have passed vacuously (`touchedPackages` → zero packages).

**Root cause (248).** `runMergeGate` passes `baseRef = "origin/main"` into
`gateTree`, which `git clone --shared`s the task repo. A clone maps the
SOURCE's *local branches* to its `origin/*` refs — and the shared repo's
local `main` was stale (`fcc2db4`, 3 commits behind real origin/main
`3f621cc`, the #91/#102/#92 merges). The gate's ancestor/up-to-date
checks read the worktree's *fresh* `origin/main`, but package selection
diffed against the clone's *stale* alias — sweeping main's own Go changes
into the branch's diff. Evidence (clone probe, pre-heal):

```
git clone --shared --no-checkout /home/barceloneta/code/maquinista.maq280 /tmp/probe && \
  git -C /tmp/probe rev-parse origin/main
```
Observed (pre-heal): `fcc2db4…`; merge-base `fcc2db4…`; diff vs
`origin/maq280` included `internal/**/*.go` from #92/#97/#91 — exactly the
four over-selected packages. The red itself was load-shaped: the identical
tree ran the same quad-suite red once under concurrent load (21:24, a
sibling box-loop was re-running the full pipeline suite in parallel) and
green twice after (332 s / ok). Under a 10-minute gate timeout
(`mergegate.go testGateTimeout`), contention alone can park a PR.

**Remediation (this round, no code change).** The primary checkout's
`main` was clean, strictly behind, on its tracked branch:

```
cd /home/barceloneta/code/maquinista && git pull --ff-only
```
Observed: fast-forward `fcc2db4 → 3f621cc` (= `origin/main`); status
still only the pre-existing untracked probe file. Post-heal probe: clone's
`origin/main` = `3f621cc`, merge-base = `3f621cc`, diff vs
`origin/maq280` = **only the two `.specs` files** → `touchedPackages`
selects zero → the next gate's test leg passes vacuously and the build
leg compiles (C10). The retry is deterministic, not a re-roll.

**Owned elsewhere (residual class, not this PR).** The aliasing itself —
a gate resolving `origin/<base>` inside a throwaway clone whose origin is
the *local* task repo — stays a hazard for any branch whose base-side
local ref drifts; the durable fix belongs on main's surface
(`internal/pipeline/mergegate.go` `gateTree`/base resolution: pass the
SHA resolved post-fetch in the worktree, or fetch inside the clone).
Deliberately not patched here: docs-only scope (reviewer-round 3–5
findings), zero overlap with #90's in-flight files.

**Re-run proofs on HEAD 748692e (unchanged):** `go build ./...` exit 0;
`go vet ./internal/doctor/` exit 0; `go test ./internal/soul/ -run
'TestMigration046_A2AEnvelopeSeeded|TestMigration035_Seed' -count=1` →
`ok internal/soul`; `git merge-base --is-ancestor origin/main HEAD` → OK;
porcelain 0; PR #96 `MERGEABLE`/`CLEAN`, head OID = local HEAD.
