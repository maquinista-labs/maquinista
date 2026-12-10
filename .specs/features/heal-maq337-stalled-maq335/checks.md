# Checks — heal MAQ-337 (stalled review MAQ-335, PR never opened, artifact completed)

All commands run 10/12/2026 CET from `/home/barceloneta/code/maquinista.maq337`
(heal worktree) and `/home/barceloneta/code/maquinista.maq335` (task worktree)
unless noted. DB reads via `psql "$DATABASE_URL"` with the box `.env`.

## C1 — The card and its premise at diagnosis time (pre-fix state, ~16:10)

```
$ /home/barceloneta/code/maquinista/maquinista show 7b3565b5-81de-4781-b8cb-90a735e1b497
Title:    [MAQ-337] Doctor: pipeline task "[MAQ-335] …" is review with no PR and no live agent (stalled without artifact)
Status:   ● claimed (attempt 0/3)
… Body: Pipeline task is `review` but `tasks.pr_url` is NULL and no live `agents` row works on it …
* state: review since 2026-12-10T15:19:58+01:00 (in state for 50m6s)
* worktree: /home/barceloneta/code/maquinista.maq335

$ psql "$DATABASE_URL" -c "SELECT id, status, pr_url, pr_state FROM tasks WHERE id='059029e4-f81f-4a86-8e12-62c2cce18d35'"   # before heal
 status | pr_url | pr_state
--------+--------+----------
 review |        |
```

`pr_url`/`pr_state` NULL in `review` — the sweep's exact premise (pipeline
task, so the PR-less exception does not apply).

## C2 — No live agent at sweep time; the round's legs and their deaths

```
$ psql "$DATABASE_URL" -c "SELECT id, role, status, started_at FROM agents WHERE task_id='059029e4-f81f-4a86-8e12-62c2cce18d35' ORDER BY started_at"
                       id                        |    role     | status  |          started_at
-------------------------------------------------+-------------+---------+-------------------------------
 implementor-059029e4-f81f-4a86-8e12-62c2cce18d35 | implementor | dead    | 2026-12-10 14:50:01.67584+01
 reviewer-059029e4-f81f-4a86-8e12-62c2cce18d35   | reviewer    | dead    | 2026-12-10 15:20:08.173802+01
 reviewer-059029e4-f81f-4a86-8e12-62c2cce18d35-r2 | reviewer    | running | 2026-12-10 16:10:25.195087+01
```

Context journal (task_context): implementor first-token stall 15:04:58 →
RESULT 15:19:58 → reviewer r1 spawn 15:20:08 → `watchdog: reviewer frozen
(round 1) … auto-retired, fresh reviewer respawns in-round` 15:50:38 → card
filed 16:10:04 → r2 live 16:10:25. Sweep carded inside the retire→respawn
window.

## C3 — The round's work was landed and pushed, but NO PR existed (maq334 contrast)

```
$ cd /home/barceloneta/code/maquinista.maq335
$ git status -sb
## maq335...origin/main [ahead 1]
$ git rev-parse HEAD; git rev-parse origin/maq335
43fa9ea7feee45c7a80a99255549a5f2b1080665
43fa9ea7feee45c7a80a99255549a5f2b1080665
$ git diff main...HEAD --stat | tail -1
 10 files changed, 645 insertions(+), 10 deletions(-)
$ gh pr list --head maq335 --state all --json number,title,state,url
[]
```

Local == remote (pushed, clean), but `gh pr list` is empty: the implementor
died between `git push` and `gh pr create`. Unlike maq334 (PR #128 existed,
only the stamp was missing), there was no URL to `set-pr` — the PR-open
itself was the missing transition.

## C4 — Why a PR-less round cannot merge (the re-stall this heal prevents)

```
$ grep -n "pr_url IS NOT NULL" internal/pipeline/merge.go   # enqueue pass predicate
210:	  AND  t.pr_url IS NOT NULL
$ grep -n "readyNoPRAlertPass" internal/pipeline/dispatch.go  # MAQ-318 belt: alert-only
```

`RunMergeEnqueuePass` requires `pr_url IS NOT NULL`; the MAQ-318 belt only
emits the ⏳ alert. An approve verdict on the PR-less task lands
`ready_to_merge` with NULL `pr_url` → skipped by the enqueue pass forever →
stall #2.

## C5 — The heal: PR #131 opened from the pushed branch, stamped via typed set-pr

```
$ cd /home/barceloneta/code/maquinista.maq335
$ gh pr create --base main --head maq335 --title "[MAQ-335] Pipeline: retired agent legs tear their Firecracker VM down (sandbox.Destroyer + reconcile sweep)" --body "…"
https://github.com/maquinista-labs/maquinista/pull/131
$ gh pr view 131 --json number,state,headRefName,baseRefName,url -q '{n:.number,state:.state,head:.headRefName,base:.baseRefName,url:.url}'
{"base":"main","head":"maq335","n":131,"state":"OPEN","url":"https://github.com/maquinista-labs/maquinista/pull/131"}
$ /home/barceloneta/code/maquinista/maquinista tasks set-pr --id 059029e4-f81f-4a86-8e12-62c2cce18d35 --url https://github.com/maquinista-labs/maquinista/pull/131; echo "exit=$?"
exit=0
$ psql "$DATABASE_URL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='059029e4-f81f-4a86-8e12-62c2cce18d35'"   # after heal
 status |                         pr_url                         | pr_state
--------+--------------------------------------------------------+----------
 review | https://github.com/maquinista-labs/maquinista/pull/131 | open
```

Title carries `[MAQ-335]` in title case; body has `## What?` and `## Why?`
plus a provenance note crediting the dead implementor's 43fa9ea. Guarded
SetPRUrl transition, no hand SQL against `tasks`.

## C6 — The landed work is verified (touched-package tests at 43fa9ea)

```
$ cd /home/barceloneta/code/maquinista.maq335
$ go test ./internal/sandbox/... ./cmd/maquinista/...
ok  github.com/maquinista-labs/maquinista/internal/sandbox            (cached)
ok  github.com/maquinista-labs/maquinista/internal/sandbox/disk       (cached)
ok  github.com/maquinista-labs/maquinista/internal/sandbox/firecracker 2.803s
ok  github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/guestagent 4.496s
ok  github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/protocol   (cached)
ok  github.com/maquinista-labs/maquinista/internal/sandbox/firecracker/vsockdial   (cached)
ok  github.com/maquinista-labs/maquinista/internal/sandbox/gitrelay  0.401s
ok  github.com/maquinista-labs/maquinista/internal/sandbox/runner    (cached)
ok  github.com/maquinista-labs/maquinista/internal/sandbox/tmux      0.265s
ok  github.com/maquinista-labs/maquinista/cmd/maquinista             11.657s
```

Full suite was claimed green by the implementor's RESULT; the heal re-proved
every touched package.

## C7 — Card premise closed at the source (auto-resolution arm fired)

```
$ psql "$DATABASE_URL" -c "SELECT id, kind, status, resolved_at FROM operator_cards WHERE id=335"
 id  |            kind            |  status  |          resolved_at
-----+----------------------------+----------+-------------------------------
 335 | doctor_stalled_no_artifact | resolved | 2026-12-10 16:15:05.190303+01
```

Resolved ~1 min after the set-pr stamp — the card's own "pr_url lands" arm.
No manual card write.

## C8 — The live round was left alone (no release on the healed task)

```
$ psql "$DATABASE_URL" -c "SELECT id, role, status FROM agents WHERE task_id='059029e4-f81f-4a86-8e12-62c2cce18d35' AND status <> 'dead'"
                       id                        |    role  | status
-------------------------------------------------+----------+---------
 reviewer-059029e4-f81f-4a86-8e12-62c2cce18d35-r2 | reviewer | running
```

`tasks release` on 059029e4 was deliberately skipped: Release retires every
non-dead row for the task and would have killed the healthy mid-round r2
(maq334 precedent).

## C9 — Proof-run flake: TestEnsureAgent_Concurrency_UniqueLive (load-sensitive, pre-existing)

```
$ ./scripts/maquinista-done 7b3565b5-… "<summary>"        # full suite, ~16:20, box loaded (reviewer r2 round + healer fleet)
--- FAIL: TestEnsureAgent_Concurrency_UniqueLive (2.94s)
    ensure_agent_test.go:166: unexpected error: ensure_agent: insert agents:
      ERROR: duplicate key value violates unique constraint "agents_pkey" (SQLSTATE 23505)
    ensure_agent_test.go:170: success=1 alreadyLive=0, want 1 and 1
FAIL	github.com/maquinista-labs/maquinista/internal/orchestrator	10.685s
ok  	github.com/maquinista-labs/maquinista/internal/pipeline	370.905s   # every other package green

$ cd /home/barceloneta/code/maquinista.maq337
$ go test ./internal/orchestrator/ -run TestEnsureAgent_Concurrency_UniqueLive -count=3
--- PASS: TestEnsureAgent_Concurrency_UniqueLive (1.32s)   # x3
ok  	github.com/maquinista-labs/maquinista/internal/orchestrator	4.121s
```

Mechanism (internal/orchestrator/ensure_agent.go): `mintAgentID` runs before
the INSERT, outside the transaction — two concurrent callers can mint the
same id; the loser violates `agents_pkey`, which the handler only maps to the
already-live sentinel for `uq_agents_task_live`, so it surfaces as an
unexpected error. Branch under proof is markdown-only (this dossier); the
race exists on `main`. Filed as class observation #3 in plan.md — fix belongs
to a dedicated orchestrator ticket, not this heal (evidence-only precedent).
The fail branch reset the task to `ready` (attempt 0/3, claim cleared) —
scheduler re-dispatch is the sanctioned retry transition; the next leg only
re-runs the done verb.
