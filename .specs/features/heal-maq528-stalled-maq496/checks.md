# Heal MAQ-528 checks

Profile: light

## Intent

Prove MAQ-528 healed through the machine's own transitions: the stalled
MAQ-496 now carries PR #293, the PR is mergeable after the subject branch
folded in current main, and the branch builds and passes its targeted relay
suite. `$PGURL` is the daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise before the heal

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=651;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='4a70bc05-c072-4b38-bd48-8af9c0cfd546';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='4a70bc05-c072-4b38-bd48-8af9c0cfd546' ORDER BY started_at;"
```

Observed before the heal: card 651 `doctor_stalled_no_artifact | open |
task_id=4a70bc05… | resolved_by NULL`; subject task `review`, `pr_url` NULL,
`review_rounds=3`, worktree `/home/barceloneta/code/maquinista.maq496`; all
implementor/fixer rows `dead`, reviewer r3 `stopped`.

### C2 — the artifact already existed on GitHub

```
cd /home/barceloneta/code/maquinista.maq496
git log --oneline --decorate -6
gh pr view 293 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
```

Observed before the merge: `origin/maq496` at `309a7d5`; PR #293 `OPEN |
[MAQ-496] Reject .github pushes at the git relay | .../pull/293 | maq496 ->
main`, with the `## What?` / `## Why?` body citing MAQ-496. The PR was
`CONFLICTING` because `arch/sandbox.md` had collided with main's newer
MAQ-493/501/521 edits.

### C3 — the subject branch folds in main and the PR becomes mergeable

```
cd /home/barceloneta/code/maquinista.maq496
git merge origin/main
# conflict in arch/sandbox.md resolved by keeping main's MAQ-501 bullet and
# re-applying the MAQ-496 relay-guard sentence
git commit --no-edit
git push origin maq496
gh pr view 293 --json number,state,headRefOid,mergeable,mergeStateStatus
```

Observed: merge commit `b3669f5`; push `309a7d5..b3669f5`; PR #293 now
`OPEN | head b3669f5 | MERGEABLE`. `git diff --stat origin/main...HEAD`
still shows only the six MAQ-496 files (1078 insertions, 6 deletions).

### C4 — the merged subject tree builds and its targeted suite passes

```
cd /home/barceloneta/code/maquinista.maq496
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./internal/sandbox/gitrelay -count=1; echo gitrelay_rc=$?
```

Observed: build 0, vet 0, `ok github.com/maquinista-labs/maquinista/internal/sandbox/gitrelay 0.948s`.

### C5 — the subject task carries the PR through the typed transition

```
cd /home/barceloneta/code/maquinista.maq528
./maquinista tasks set-pr --id 4a70bc05-c072-4b38-bd48-8af9c0cfd546 \
  --url https://github.com/maquinista-labs/maquinista/pull/293
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='4a70bc05-c072-4b38-bd48-8af9c0cfd546';"
```

Observed after the typed verb: exit 0; task `review |
https://github.com/maquinista-labs/maquinista/pull/293 | open`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -x -c "SELECT id, kind, status, resolved_by, resolved_at FROM operator_cards WHERE id=651;"
```

Observed after the next doctor sweep: card 651 `resolved | doctor:healed |
2026-12-31 04:03:35+01`. Its auto-resolution predicate is `pr_url IS NOT NULL
OR status NOT IN ('review','pending_approval') OR a live agent exists`;
`pr_url` now carries PR #293, so the sweep closed it. No SQL writes were used
to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (merge main, commit, push) and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.
