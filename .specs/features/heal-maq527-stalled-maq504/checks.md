# Heal MAQ-527 checks

Profile: light

## Intent

Prove MAQ-527 healed through the machine's own transitions: the stalled
MAQ-504 now carries PR #315, sits in `review`, and the already-pushed
docs-only branch builds and follows the PR contract. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise before the heal

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=650;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='37349de3-e9af-473d-b99e-0d7d9c00725f';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='37349de3-e9af-473d-b99e-0d7d9c00725f' ORDER BY started_at;"
```

Observed before the heal: card 650 `doctor_stalled_no_artifact | open |
task_id=37349de3… | resolved_by NULL`; target task `pending_approval`,
`pr_url` NULL, `review_rounds=3`, worktree
`/home/barceloneta/code/maquinista.maq504`; every implementor/reviewer/fixer
row `dead`.

### C2 — the artifact was delivered on the branch, but no PR existed

```
cd /home/barceloneta/code/maquinista.maq504
git ls-remote origin refs/heads/maq504   # 49b7b96 before this heal
git log --oneline origin/maq504 -6
gh pr list --state all --head maq504
```

Observed: `origin/maq504` carried five docs-only commits ending `49b7b96`
(ADR `ADRs/0034-native-task-board-behind-provider-seam.md`, ledger
`.specs/features/native-task-board/tasks.md`); the implementor result note
described the same; pre-review gate passed on `49b7b96`. `gh pr list`
returned `[]`. The local worktree was on a stale branch at `560e9ab` with
different draft files, so it was restored from `origin/maq504` first.

### C3 — the rebased branch builds and follows the docs-only contract

```
cd /home/barceloneta/code/maquinista.maq504
git diff --stat origin/main..HEAD
git diff --name-only origin/main..HEAD
git diff --check origin/main..HEAD; echo diffcheck=$?
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
```

Observed after `d843433`: exactly three docs files changed
(`.specs/features/native-task-board/tasks.md`,
`ADRs/0034-native-task-board-behind-provider-seam.md`, `ADRs/README.md`);
diffcheck 0; build 0; vet 0. No workflow, runtime or schema file is touched.

### C4 — PR #315 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq504
gh pr view 315 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 315 --json headRefOid --jq .headRefOid)"; echo headmatch=$?
```

Observed: `OPEN | [MAQ-504] ADR-0034: Native task board behind the provider
seam (spec-first, docs-only) | .../pull/315 | maq504 -> main | MERGEABLE`;
`headRefOid` `d843433` matches the worktree HEAD (`headmatch=0`). The body
carries `## What?` and `## Why?` and cites MAQ-504.

### C5 — the target task carries the PR through the typed transition

```
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='37349de3-e9af-473d-b99e-0d7d9c00725f';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/315 | open | 3`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=650;"
```

Card 650's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #315, so the next sweep resolves the row with `doctor:healed`. No SQL
writes were used to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (restore, rebase, push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.
