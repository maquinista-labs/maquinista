# Heal MAQ-328 checks

Profile: light

## Intent

Prove the MAQ-328 finding healed through the machine's own transitions — the
stalled task 458d7d3a carries its PR, sits in `review`, and the card resolved
without a hand closure — that the landed PR is the round's already-approved
work, and that the two code-level follow-ups are owned elsewhere (P-01
merger-phase transition; firsttoken stall fix on `main`). Every claim names
the exact command whose exit code/output settles it (tlc-spec-lean: grounded
claims, no prose proofs).

Note on validators: tlc-spec-lean `validate_plan.py` / `validate_checks.py` /
`check_commit.py` are absent on this box (same precedent as
`heal-maq280-storm-gen1` and `heal-maq287-zombie-r3`) — checks below are
hand-written, each with a command-exit proof. `$PGURL` is the prod pool
(`DATABASE_URL` of the daemon's `.env`).

## Checks

### C1 — the card auto-resolved, no hand closure

```
psql "$PGURL" -c "SELECT id, status, resolved_by, resolved_at FROM operator_cards WHERE task_id='458d7d3a-2ea5-47d2-8349-d4465f1ea8d6' AND kind='doctor_stalled_no_artifact';"
```
Observed (09/12 14:2x CET): row 288 — `resolved | doctor:healed |
2026-12-09 13:59:46.315506+01`. The resolver is the doctor sweep
(internal/doctor/tasksweep.go `resolveTaskCards` healed arm, fired on r7's
live pickup). plan.md §Diagnosis records the resolved ≠ fixed subtlety; the
premise stayed closed because of C2.

### C2 — the stalled task now carries its PR and sits in review

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='458d7d3a-2ea5-47d2-8349-d4465f1ea8d6';"
```
Observed: `review | https://github.com/maquinista-labs/maquinista/pull/117 |
open`. Written by the typed verb `maquinista tasks set-pr` only; the stalled
sweep's predicate (`detectStalledSQL`: pr_url IS NULL) can no longer match.

### C3 — the landed PR is the round's approved work

```
psql "$PGURL" -c "SELECT kind, left(content,60) FROM task_context WHERE task_id='458d7d3a-2ea5-47d2-8349-d4465f1ea8d6' AND kind IN ('result','verdict') ORDER BY created_at LIMIT 2;"
```
Observed: r3's result ("SetPRUrl is state-aware: a ready_to_merge task is
never down…", 08/12 20:16:33) and `VERDICT: approve` (reviewer r4, 08/12
20:48:55). PR #117's commit 62777ce is that working tree (C5) — the heal
landed an approval that already happened, it did not self-approve.

### C4 — the stall amplifier: sanctioned respawns froze twice after the requeue

```
psql "$PGURL" -c "SELECT created_at, left(content,90) AS head FROM task_context WHERE task_id='458d7d3a-2ea5-47d2-8349-d4465f1ea8d6' AND (content LIKE 'watchdog: implementor%r[456]%' OR content LIKE 'requeued%') ORDER BY created_at;"
```
Observed: r4 frozen 12:33:30, r5 frozen + "3 respawns already spent, parking
needs-human" 12:43:31, `requeued to ready by cli — sanctioned
pending_approval escape (manual-ops)` 13:15:31, r6 frozen + "4 respawns
already spent, parking needs-human" 13:25:52. The re-open arm alone could
not recover while the first-token hang was live — the gap this heal closed
by landing the artifact instead of respawning again (plan.md §Diagnosis 2).

### C5 — the work tree was the uncommitted artifact, and the commit is exactly it

```
cd /home/barceloneta/code/maquinista.maq325 && git show --stat --oneline 62777ce | tail -6
```
Observed: 4 files — `arch/pipeline.md`, `cmd/maquinista/cmd_tasks.go`,
`internal/tools/tasks/tasks.go`, `internal/tools/tasks/tasks_test.go` — the
dirty tree the card found (`git status` pre-landing listed exactly these;
branch pointed at 02ed72f with zero task commits). The only edit made before
committing: removing a duplicated `ready_to_merge` setup statement from the
new test (diff-to-commit is otherwise the implementor's tree).

### C6 — PR #117 exists, is open, and follows the PR conventions

```
gh pr view 117 --json state,title,body --jq '.state + " | " + .title'
gh pr view 117 --json body --jq '.body' | grep -c '^## '
```
Observed: `OPEN | [MAQ-325] SetPRUrl re-flips ready_to_merge back to review —
make the transition state-aware`; body carries exactly the `## What?` /
`## Why?` sections (grep count 2), title in title case with the Linear id —
the two request_changes rules of CLAUDE.md.

### C7 — proofs on the merged tree; main is an ancestor (ADR-0008 artifact)

```
cd /home/barceloneta/code/maquinista.maq325 && git merge-base --is-ancestor origin/main HEAD && echo ANCESTOR_OK
cd /home/barceloneta/code/maquinista.maq325 && go build ./... && go vet ./... && echo BUILD_VET_OK
cd /home/barceloneta/code/maquinista.maq325 && TMPDIR=$HOME/tmp go test ./internal/tools/tasks/... ./cmd/maquinista/...
```
Observed: `ANCESTOR_OK` on pushed head dc54fd2 (merges 26a3e53 and the later
#116); build + vet exit 0; `tasks` package ok (149.7s, includes
TestSetPRUrl_ReadyToMergeStaysPut and the MAQ-22 transition test), 
`cmd/maquinista` ok (34.9s). Full `go test ./…` earlier on 26a3e53: 46
packages ok, sole FAIL was `cmd/maquinista [build failed]` — the linker
mapping the test binary onto the 2.7G `/tmp` partition
("no space left on device"), re-run with `TMPDIR=$HOME/tmp` → ok. No test
failure anywhere in the episode.

### C8 — the first-token amplifier was live during this heal and is fixed on main

```
psql "$PGURL" -c "SELECT created_at, left(content,80) FROM task_context WHERE task_id='f3a1fa63-3535-4c17-b3a8-b8cf8fab5ba2' AND content LIKE 'first-token stall%';"
ls /home/barceloneta/code/maquinista.maq325/internal/sidecar/firsttoken.go
```
Observed: the 13:52:47 observation row on this heal's own task ("…the model
never emitted a first token; attempt 1/3; interrupting the hung request
(ESC) and re-driving the same prompt in place") — the same class that froze
r4–r7 — and `firsttoken.go` present on the merged `maq325` branch (landed on
`main` mid-episode). The amplifier is owned upstream; this heal did not
touch it.

### C9 — transition provenance: typed verbs only, no manual state writes

Transitions used in this episode, all sanctioned surfaces: `git`
(commit/merge/push), `gh pr create`, `maquinista tasks set-pr`,
`maquinista tasks release` (idempotent, retired 0 live rows — all of
r4–r7 were already watchdog-dead). NO SQL UPDATE/DELETE was run against
`tasks`, `agents`, `merge_queue`, or `operator_cards` (STATE.md law 2;
CLAUDE.md "add the transition, not a one-off"). The only direct
`task_context` INSERTs are this heal's append-only observation/result rows —
the same shape the watchdog and `scripts/maquinista-done` write — recorded
because the skill's `maquinista context add` verb does not exist on any
binary in this checkout (verified: `maquinista context --help` → unknown
command on both this and the prod binary).
