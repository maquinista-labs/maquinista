# Heal MAQ-455 checks

Profile: light

## Intent

Prove MAQ-455 healed through the machine's own transitions: the stalled
MAQ-432 now carries PR #243, sits in `review`, and the recovered tree passes
the Go gates that the previous review rounds never reached. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=634;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='3ac57717-4767-4273-ae4b-d1886fa50f60';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='3ac57717-4767-4273-ae4b-d1886fa50f60';"
```

Observed before the heal: card 634 `doctor_stalled_no_artifact | open |
task_id=3ac57717… | resolved_by NULL`; target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq432`; no live agent row.

### C2 — both implementors died with no host artifact

```
cd /home/barceloneta/code/maquinista.maq432
git status -sb          # before replay: clean at 5d73696
git ls-remote origin refs/heads/maq432   # empty before push
psql "$PGURL" -c "SELECT id, role, runner_type, cwd, status FROM agents WHERE task_id='3ac57717-4767-4273-ae4b-d1886fa50f60' ORDER BY started_at;"
```

Observed: both `implementor-3ac57717…` and `-r2` were `runner_type=vm`,
`cwd=/work`, now `dead`; host worktree clean at spawn base `5d73696` and
`origin/maq432` absent. The `-r2` transcript at
`/home/barceloneta/sandbox-run/implementor-3ac57717-4767-4273-ae4b-d1886fa50f60-r2/transcript/2026-12-21T19-38-03-980Z_01a29a1c-6d4a-74a7-ac36-6fd00048c01f.jsonl`
retained the write-producing commands for migration `067`,
`internal/nativejobs`, `internal/pipeline/decision_loops.go`, tests, bot/CLI
wiring and arch docs.

### C3 — the replayed tree builds, vets and tests green

```
cd /home/barceloneta/code/maquinista.maq432
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test -timeout 30m ./...; echo test_rc=$?
```

Observed after the duplicate-var fix and merge with `origin/main`: build 0,
vet 0, full suite 0 (all packages `ok`; `internal/pipeline` 115.355s,
`internal/nativejobs` 3.415s).

### C4 — PR #243 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq432
gh pr view 243 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 243 --json headRefOid --jq .headRefOid)"
git diff --check origin/main..HEAD; echo diffcheck=$?
```

Observed: `OPEN | [MAQ-432] Absorb external decision crons into native daemon
loops | .../pull/243 | maq432 -> main | MERGEABLE`; `headRefOid` is
`39b803f82de4a53c29b27507e1098a324f0e5d09`, matching the worktree HEAD. The
body carries `## What?` and `## Why?` and cites MAQ-432; diff check rc=0.

### C5 — the target task carries the PR through the typed transition

```
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='3ac57717-4767-4273-ae4b-d1886fa50f60';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/243 | open | 0`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=634;"
```

Card 634's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #243, so the next sweep resolves row 634 with `doctor:healed`. No SQL writes
were used to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (replay/commit/merge/push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.
