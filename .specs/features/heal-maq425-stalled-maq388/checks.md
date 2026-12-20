# Heal MAQ-425 checks

Profile: light

## Intent

Prove the MAQ-425 finding healed through the machine's own transitions:
MAQ-388 now carries PR #221, sits in `review`, and the pushed tree passes the
pre-review build+vet gate that had rejected it three times. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, task_id, issue_key FROM operator_cards WHERE id=622;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='57fe056f-e764-407e-8e21-079183d286b0';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='57fe056f-e764-407e-8e21-079183d286b0';"
```

Observed before the heal: card 622 `doctor_stalled_no_artifact | open |
MAQ-425`; target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq388`; the implementor rows were all
`dead`.

### C2 — the branch carried the artifact; the host worktree was stale

```
cd /home/barceloneta/code/maquinista.maq388
git status -sb            # before reset: ## maq388...origin/main [behind 2], at 73ad6aa
git log --oneline 73ad6aa..origin/maq388
git show --stat --oneline 432f7df 43c4276 | head -40
```

Observed: two task commits on `origin/maq388` — the loop guard
(`internal/a2a/loopguard.go`, relay/gateway enforcement, tests,
`arch/messaging.md`) and the hardening (reply reset, system-event rendering)
— while the host worktree was clean at the spawn base.

### C3 — the vet failure was the redundant default assertion

```
cd /home/barceloneta/code/maquinista.maq388
git show 43c4276:internal/a2a/a2a_test.go | grep -n 'DefaultLoopMax'
# 145: if !cfg.Enabled || cfg.Max != DefaultLoopMax || cfg.Max != 12
go vet ./...  # pre-fix: a2a_test.go:145:21: suspect or: ...
```

Observed: the same tree was rejected by the pre-review gate three times with
the identical suspect-or finding; the task context records the failure at
20:43, 20:46, and 20:47 CET.

### C4 — the fixed tree vets clean and the relevant suites pass

```
cd /home/barceloneta/code/maquinista.maq388
go vet ./...; echo vet_rc=$?
go test ./internal/a2a ./internal/relay ./internal/gateway; echo test_rc=$?
```

Observed after the fix: `go vet ./...` exits 0; the three package suites
print `ok` for `internal/a2a`, `internal/relay`, and `internal/gateway`
(exit 0).

### C5 — PR #221 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq388
gh pr view 221 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 221 --json headRefOid --jq .headRefOid)"
git log --oneline -1
```

Observed: `OPEN | [MAQ-388] A2A loop guard: per-pair consecutive-message
cap, default 12, behind flag | https://github.com/maquinista-labs/maquinista/pull/221 |
maq388 -> main | MERGEABLE`; `headRefOid` is
`4a957890b017ea2ea73a80f9fbca56fb3ef0b86f`, the same commit as the healed
worktree HEAD (`4a95789`). The body carries `## What?` and `## Why?` and
cites MAQ-388.

### C6 — the target task carries the PR through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='57fe056f-e764-407e-8e21-079183d286b0';"
```

Observed after `maquinista tasks set-pr` and the successful gate retry:
`review | https://github.com/maquinista-labs/maquinista/pull/221 | open | 0`.
The first gate retry met a transient GitHub 503 fetch failure and parked
again; a later `git fetch origin` succeeded, so `maquinista tasks
mark-review` re-opened the retry. The review budget is untouched.

### C7 — the pre-review gate passed on the pushed SHA

```
psql "$PGURL" -c "SELECT kind, content, created_at FROM task_context WHERE task_id='57fe056f-e764-407e-8e21-079183d286b0' ORDER BY created_at DESC LIMIT 2;"
```

Observed: `pre-review gate passed on
4a957890b017ea2ea73a80f9fbca56fb3ef0b86f (branch maq388; build+vet 5.064s,
warm cache)`. The prior line is the infrastructure-failure verdict, not a
code rejection.

### C8 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=622;"
```

The card's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #221, so the next sweep can close row 622 with `doctor:healed`. No SQL
writes were used to force it.

### C9 — transition provenance: typed verbs only

Transitions used: `git` (fetch/reset/commit/push), `gh pr create`,
`maquinista tasks set-pr`, and `maquinista tasks mark-review` for the
infrastructure retry. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads are read-only
SELECTs.
