# Heal MAQ-467 checks

Profile: light

## Intent

Prove MAQ-467 healed through the machine's own transitions: the stalled
MAQ-466 now carries PR #260, sits in `review`, and the round-3 blocker is
fixed and covered by tests. `$PGURL` is the daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=643;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='86e15df9-3d70-4376-9802-fbfb4d136d87';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='86e15df9-3d70-4376-9802-fbfb4d136d87';"
```

Observed before the heal: card 643 `doctor_stalled_no_artifact | open |
task_id=86e15df9… | resolved_by NULL`; target task `pending_approval` with
`pr_url` NULL at `/home/barceloneta/code/maquinista.maq466`; all seven agent
rows (implementor, two fixers, three reviewers) `dead`.

### C2 — the artifact was delivered on the branch, but no PR existed

```
cd /home/barceloneta/code/maquinista.maq466
git ls-remote origin refs/heads/maq466   # f1a4d8f before this heal
git log --oneline origin/maq466 -4
gh pr list --state all --head maq466 --json number,title,state,url
```

Observed: `origin/maq466` carried `511dea9`, `03289d0`, `f1a4d8f`; every
pre-review gate observation on the task recorded a passed SHA; `gh pr list`
returned `[]`. The local branch had been reset to `origin/main` (`8a0a08a`).

### C3 — the round-3 blocker is fixed and tested

```
cd /home/barceloneta/code/maquinista.maq466
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./internal/pipeline -run 'TestSync_DoesNotRegressDoneMapping|TestSync_InfraFailedParksBacklog|TestRecoverInfraFailedPass_SkipsDoneCard|TestRecoverInfraFailedPass_SkipsReclaimedCard|TestRecoverInfraFailedTask_RechecksMappingUnderLock' -v; echo pipeline_rc=$?
go test ./internal/db -run 'TestReopenFailedTask' -v; echo db_rc=$?
```

Observed after `c1107e8`: build 0, vet 0, targeted pipeline tests all PASS,
all three reopen tests PASS. The full `internal/pipeline` suite reaches the
pre-existing `TestOperatorActionForceMergeReportsPostTransitionStatus` failure
also present on `origin/main` (`task oa-force has no worktree`); it is outside
this diff. Sync now skips derivation when `last_synced_state='Done'`, and
`ReopenFailedTask` removes `stop_reason`/`infra_cause` while preserving other
metadata.

### C4 — PR #260 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq466
gh pr view 260 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 260 --json headRefOid --jq .headRefOid)"
git diff --check origin/main..HEAD; echo diffcheck=$?
```

Observed: `OPEN | [MAQ-466] Re-arm egress-failed implementors and park infra
cards in Backlog | .../pull/260 | maq466 -> main | MERGEABLE`; `headRefOid`
`c1107e8` matches the worktree HEAD. The body carries `## What?` and `## Why?`
and cites MAQ-466; diff check rc=0.

### C5 — the target task carries the PR through the typed transition

```
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='86e15df9-3d70-4376-9802-fbfb4d136d87';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/260 | open | 3`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=643;"
```

Card 643's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #260, so the next sweep resolves the row with `doctor:healed`. No SQL writes
were used to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (restore/commit/push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.
