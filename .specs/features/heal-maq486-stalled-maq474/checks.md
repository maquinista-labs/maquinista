# Heal MAQ-486 checks

Profile: light

## Intent

Prove MAQ-486 healed through the machine's own transitions: the stalled
MAQ-474 now carries PR #275, sits in `review`, and the branch that was already
pushed builds, passes its targeted suites, and follows the PR contract.
`$PGURL` is the daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise before the heal

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=648;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='8a163712-fff3-437a-ae66-52dc821c7a36';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='8a163712-fff3-437a-ae66-52dc821c7a36' ORDER BY started_at;"
```

Observed before the heal: card 648 `doctor_stalled_no_artifact | open |
task_id=8a163712… | resolved_by NULL`; target task `review`, `pr_url` NULL,
`review_rounds=2`, worktree `/home/barceloneta/code/maquinista.maq474`;
implementor rows r1/r2 `dead`, reviewer r1 `dead` (true_freeze at 30m),
reviewer r2 `running`.

### C2 — the artifact was delivered on the branch, but no PR existed

```
cd /home/barceloneta/code/maquinista.maq474
git ls-remote origin refs/heads/maq474   # 6b53d1d before this heal
git log --oneline origin/maq474 -3
gh pr list --state all --head maq474
```

Observed: `origin/maq474` carried `6b53d1d` on top of `d23f44e`; the r2
result note described the same implementation, and the pre-review gate passed
on `6b53d1d`. `gh pr list` returned `[]`.

### C3 — the build and targeted suites are green after the rebase

```
cd /home/barceloneta/code/maquinista.maq474
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./internal/gateway -count=1; echo gateway_rc=$?
cd maquinista-ui && npm ci --no-audit --no-fund
npx vitest run src/components/dash/fleet-pulse.test.tsx; echo fleet_rc=$?
```

Observed after `6d9b97f`: build 0, vet 0, full `internal/gateway` suite PASS
(including `TestDashboardInboxBadgeMatchesFeed`), Fleet Pulse Vitest 3/3 PASS.
The full UI suite's only failure
(`agent-card.test.tsx > shows the readable identity, id chip, and state
color`) reproduces unchanged on `origin/main` and is outside this diff.

### C4 — PR #275 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq474
gh pr view 275 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 275 --json headRefOid --jq .headRefOid)"
git diff --check origin/main..HEAD; echo diffcheck=$?
```

Observed: `OPEN | [MAQ-474] Reconcile Inbox badge with external signal feed |
.../pull/275 | maq474 -> main | MERGEABLE`; `headRefOid` `6d9b97f` matches the
worktree HEAD. The body carries `## What?` and `## Why?` and cites MAQ-474;
diff check rc=0.

### C5 — the target task carries the PR through the typed transition

```
psql "$PGURL" -x -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='8a163712-fff3-437a-ae66-52dc821c7a36';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/275 | open | 2`.

### C6 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=648;"
```

Card 648's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #275, so the next sweep resolves the row with `doctor:healed`. No SQL
writes were used to force it.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (restore, rebase, push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.
