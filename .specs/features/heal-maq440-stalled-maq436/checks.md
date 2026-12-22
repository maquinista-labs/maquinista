# Heal MAQ-440 checks

Profile: light

## Intent

Prove MAQ-440 healed through the machine's own transitions: the stalled
MAQ-436 now carries PR #231, sits in `review`, and the recovered tree passes
the Go gates that the previous review rounds never reached. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -c "SELECT id, kind, status, task_id, issue_key FROM operator_cards WHERE id=630;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='e6cb213e-785f-4dff-9efb-5c3723467828';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='e6cb213e-785f-4dff-9efb-5c3723467828';"
```

Observed before the heal: card 630 `doctor_stalled_no_artifact | open |
MAQ-440`; target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq436`; all six agent rows (implementor,
three reviewers, two fixers) `dead`.

### C2 — the branch carried the artifact; the host worktree was stale

```
cd /home/barceloneta/code/maquinista.maq436
git status -sb            # before reset: ## maq436...origin/main, at d0780a7
git log --oneline d0780a7..origin/maq436
```

Observed: three task commits on `origin/maq436` (`493c9ad`, `fc5f891`,
`bd5160b`) while the host worktree sat at the spawn base `d0780a7`. No PR
existed (`gh pr list --head maq436` was empty): the guest legs pushed but no
leg opened the PR.

### C3 — the last review round's blocking finding was reproduced

```
psql "$PGURL" -c "SELECT content FROM task_context WHERE task_id='e6cb213e-785f-4dff-9efb-5c3723467828' AND kind='verdict' ORDER BY created_at DESC LIMIT 1;"
git show origin/maq436:internal/taskscheduler/taskscheduler.go | sed -n '425,465p'
```

Observed r3 finding: dedup routes *any* ready task with an open PR to
`review`, but `reviewCandidatesSQL`, liveness, and the doctor stalled sweep
all require `metadata->>'ticket_issue_id'`. The recovered code confirmed the
condition was worktree-scoped only, not pipeline-scoped.

### C4 — the recovered tree is green

```
cd /home/barceloneta/code/maquinista.maq436
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./internal/taskscheduler/... -count=1; echo test_rc=$?
```

Observed after the fix: build 0, vet 0, `ok
github.com/maquinista-labs/maquinista/internal/taskscheduler 15.247s`.
Targeted `TestDispatchOne_{OpenPRRoutesToReviewNoSpawn,
OpenPRNonPipelineSpawns, OpenPRWithoutWorktreeParks, ClosedPRSpawns,
NullPRStateSpawns, LiveMergeQueueBlocksSpawn, ReadyTaskFlow}` all PASS. The
new test covers the r3 blocker: a non-pipeline ready task with
`pr_state='open'` still spawns an implementor and lands `claimed`.

### C5 — PR #231 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq436
gh pr view 231 --json number,state,title,url,headRefName,headRefOid,baseRefName,body
test "$(git rev-parse HEAD)" = "$(gh pr view 231 --json headRefOid --jq .headRefOid)"
```

Observed: `OPEN | [MAQ-436] Dedup implementor spawns against an already-open
PR | https://github.com/maquinista-labs/maquinista/pull/231 | maq436 -> main`;
`headRefOid` is `9be1f5c`, the recovered worktree HEAD. The body carries
`## What?` and `## Why?` and cites MAQ-436.

### C6 — the target task carries the PR through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='e6cb213e-785f-4dff-9efb-5c3723467828';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/231 | open | 3`.

### C7 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=630;"
```

The card's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #231, so the next sweep closes row 630 with `doctor:healed`. No SQL writes
were used to force it.

### C8 — transition provenance: typed verbs only

Transitions used: `git` (fetch/reset/commit/push), `gh pr create`, and
`maquinista tasks set-pr`. No hand SQL against `tasks`, `agents`,
`operator_cards`, or `merge_queue`; state reads are read-only SELECTs.
