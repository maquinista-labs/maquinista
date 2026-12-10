# Checks — heal MAQ-334 (stalled review MAQ-333, pr_url never stamped)

All commands run 10/12/2026 CET from `/home/barceloneta/code/maquinista.maq334`
(heal worktree) and `/home/barceloneta/code/maquinista.maq333` (task worktree)
unless noted. DB reads via `psql "$DATABASE_URL"` with the box `.env`.

## C1 — The PR artifact exists (OPEN, correct head, template body)

```
$ cd /home/barceloneta/code/maquinista.maq333
$ gh pr view 128 --json number,state,headRefName,url
{"baseRefName":"main","body":"## What?\n\n- **Approvals-topic card is live code
again.** … \n\n## Why?\n\nMAQ-333: two defects on the same human-approval
surface. …","headRefName":"maq333","number":128,"state":"OPEN",
"title":"[MAQ-333] Approvals card joins the park fan-out as its third leg;
approve verb honors bare approve on parked PRs",
"url":"https://github.com/maquinista-labs/maquinista/pull/128"}
$ gh pr view 128 --json number,state,headRefName,url -q '{n:.number,state:.state,head:.headRefName,url:.url}'
{"head":"maq333","n":128,"state":"OPEN","url":"https://github.com/maquinista-labs/maquinista/pull/128"}
exit=0
```

Title carries `[MAQ-333]`; body has both `## What?` and `## Why?` sections.

## C2 — The stall premise at diagnosis time (pre-fix state, 09:45–09:52)

```
$ psql "$DATABASE_URL" -c "SELECT id, status, pr_url, pr_state, worktree_path, claimed_by FROM tasks WHERE id='0c9785e4-6144-489b-abf1-e0d857e5ddb4'"
                  id                  | status | pr_url | pr_state |              worktree_path               | claimed_by
--------------------------------------+--------+--------+----------+------------------------------------------+------------
 0c9785e4-6144-489b-abf1-e0d857e5ddb4 | review |        |          | /home/barceloneta/code/maquinista.maq333 |
```

`pr_url`/`pr_state` NULL in `review` — the sweep's exact premise. (Non-pipeline
MarkReview parks are excluded by the sweep; this task is pipeline, so the NULL
was a defect, not the exception.)

## C3 — The round's work was landed and pushed (nothing to re-do)

```
$ cd /home/barceloneta/code/maquinista.maq333
$ git status -sb
## maq333...origin/maq333
$ git log --oneline -1
9148444 [MAQ-333] Approvals card joins the park fan-out as its third leg; approve verb honors bare approve on parked PRs
$ git rev-parse HEAD; git rev-parse origin/maq333
91484440e9f65986d1b3dab2a559ddf8c12b5183
91484440e9f65986d1b3dab2a559ddf8c12b5183
exit=0
```

Local == remote == PR head: branch pushed, zero uncommitted work, zero
ahead/behind. Contrast: maq328 had zero commits (dirty tree), maq330 had an
unpushed branch.

## C4 — Result-then-death timeline (why pr_url never landed)

```
$ psql "$DATABASE_URL" -t -A -c "SELECT id||' '||status||' '||COALESCE(last_seen::text,'-') FROM agents WHERE task_id='0c9785e4-6144-489b-abf1-e0d857e5ddb4' ORDER BY last_seen"
implementor-0c9785e4-6144-489b-abf1-e0d857e5ddb4 dead 2026-12-10 09:22:19.389521+01
reviewer-0c9785e4-6144-489b-abf1-e0d857e5ddb4 dead 2026-12-10 09:32:19.399871+01
reviewer-0c9785e4-6144-489b-abf1-e0d857e5ddb4-r2 dead 2026-12-10 09:42:31.376508+01
reviewer-0c9785e4-6144-489b-abf1-e0d857e5ddb4-r3 dead 2026-12-10 09:52:41.380911+01
reviewer-0c9785e4-6144-489b-abf1-e0d857e5ddb4-r4 running 2026-12-10 09:53:03.861309+01
```

Implementor posted its RESULT at 09:22:14 (`maquinista show` context:
"MAQ-333 done — PR #128 (branch maq333, commit 9148444)") and its row died
**five seconds later** — `set-pr` never ran. r1–r3 reviewers froze on
first-token stalls (cards 326/330 `watchdog:retired`); the watchdog respawned
r4 at 09:52:51 on its own.

## C5 — The heal transition: typed set-pr, guarded, announced

```
$ ./maquinista tasks set-pr --id 0c9785e4-6144-489b-abf1-e0d857e5ddb4 \
    --url "https://github.com/maquinista-labs/maquinista/pull/128"
exit=0
$ psql "$DATABASE_URL" -t -A -c "SELECT status||' | '||COALESCE(pr_url,'NULL')||' | '||COALESCE(pr_state,'NULL') FROM tasks WHERE id='0c9785e4-6144-489b-abf1-e0d857e5ddb4'"
review | https://github.com/maquinista-labs/maquinista/pull/128 | open
```

No SQL hand-writes anywhere in this heal; the only task mutation is the typed
verb (guarded SetPRUrl, MAQ-22/MAQ-325 semantics — stays `review`, stamps
`pr_state='open'`, fires the PR-opened Pipeline note exactly once).

## C6 — Card resolution: resolved-≠-fixed, then fixed at the source

```
$ psql "$DATABASE_URL" -t -A -c "SELECT id||' '||kind||' '||status||' '||COALESCE(resolved_by,'-')||' '||COALESCE(resolved_at::text,'-') FROM operator_cards WHERE dedup_key='0c9785e4-6144-489b-abf1-e0d857e5ddb4'"
328 doctor_stalled_no_artifact resolved doctor:healed 2026-12-10 09:46:01.364812+01
```

Card 328 auto-resolved at 09:46 on the "live agent picks it up" arm (r3's brief
live row) — **before** the premise actually closed (r3 froze; pr_url still
NULL until 09:53). Same resolved-≠-fixed subtlety as maq328's r7 pickup. The
premise itself closed with C5's stamp; `detectStalledSQL` no longer matches a
pipeline task in `review` **with** a `pr_url`.

## C7 — Deliberate skip of `tasks release` (live row mid-round)

This heal intentionally does NOT run `maquinista tasks release
0c9785e4-…`: at decision time (09:52:55) reviewer r4 was the task's one live
row (spawned 09:52:51, C4), freshly minted by the freeze watchdog's in-round
respawn. `Release` retires every non-dead row for the task — running it would
have killed a healthy round (and `uq_agents_task_live` would then have allowed
a duplicate spawn). The stale-row wedge the maq328/maq330 heals cleared did
not exist here.

## C8 — Dossier tree proofs (this PR's diff is docs-only)

```
$ cd /home/barceloneta/code/maquinista.maq334
$ git fetch origin && git merge origin/main --ff-only
8 files changed, 443 insertions(+), 16 deletions(-)
create mode 100644 internal/db/migrations/052_pr_url_sync_drain.sql
$ git status -sb
## maq334...origin/main
$ go build ./... && echo BUILD_OK
BUILD_OK
$ go vet ./... && echo VET_OK
VET_OK
```

Synced to origin/main before branching the dossier (ff-only, clean). The diff
adds `.specs/features/heal-maq334-stalled-maq333/{plan.md,checks.md}` only.
