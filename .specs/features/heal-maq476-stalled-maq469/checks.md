# Heal MAQ-476 checks

Profile: light

## Intent

Prove MAQ-476 healed through the machine's own transitions: the stalled
MAQ-469 now carries PR #269, sits in `review`, and the branch that failed the
pre-review build gate three times builds and passes its targeted tests.
`$PGURL` is the daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise before the heal

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=646;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='765dd249-78e4-478b-b598-84dbf44dec1c';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='765dd249-78e4-478b-b598-84dbf44dec1c' ORDER BY started_at;"
```

Observed before the heal: card 646 `doctor_stalled_no_artifact | open |
task_id=765dd249… | resolved_by NULL`; target task `pending_approval`,
`pr_url` NULL, `review_rounds=0`, worktree
`/home/barceloneta/code/maquinista.maq469`; implementor rows r1–r5 all `dead`.

### C2 — the artifact was delivered on the branch, but the build gate refused it

```
cd /home/barceloneta/code/maquinista.maq469
git ls-remote origin refs/heads/maq469   # 723417e before this heal
git log --oneline origin/maq469 -4
go build ./...
```

Observed: `origin/maq469` carried `5c85324`, `66a2168`, `723417e`; the
pre-review gate recorded the same `go build ./...` failure on all three
rounds (`EvaluateDone` worktree typed as `time.Time`; pattern hits appended
without `...`). `gh pr list --state all --head maq469` returned `[]`.

### C3 — the build and targeted suites are green after the repair

```
cd /home/barceloneta/code/maquinista.maq469
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./internal/verification ./internal/completion ./internal/db ./internal/gh -count=1; echo suites_rc=$?
go test ./internal/pipeline -run 'TestDoneScript_LogsShadowVerdict|TestDoneScript_RetiresTerminalAgents' -count=1; echo pane_rc=$?
```

Observed after `291b231`: build 0, vet 0, all four suites PASS, both pane-sink
tests PASS. The full `internal/pipeline` suite still carries the pre-existing
`TestOperatorActionForceMergeReportsPostTransitionStatus` failure; it also
fails on `origin/main` (`task oa-force has no worktree`) and is outside this
diff.

### C4 — PR #269 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq469
gh pr view 269 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 269 --json headRefOid --jq .headRefOid)"
git diff --check origin/main..HEAD; echo diffcheck=$?
```

Observed: `OPEN | [MAQ-469] VG-2: shadow-mode metrics for round-completion
gates | .../pull/269 | maq469 -> main | MERGEABLE`; `headRefOid` `291b231`
matches the worktree HEAD. The body carries `## What?` and `## Why?` and cites
MAQ-469; diff check rc=0.

### C5 — the target task carries the PR through the typed transition

```
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='765dd249-78e4-478b-b598-84dbf44dec1c';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/269 | open | 0`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=646;"
```

Card 646's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #269, so the next sweep resolves the row with `doctor:healed`. No SQL writes
were used to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (restore, rebase, commit, push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.
