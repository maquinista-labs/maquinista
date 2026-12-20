# Heal MAQ-429 checks

Profile: light

## Intent

Prove MAQ-429 healed through the machine's own transitions: the stalled
MAQ-428 now carries PR #227, sits in `review`, and the recovered tree passes
the Go gates that the previous review rounds never reached. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -c "SELECT id, kind, status, task_id, issue_key FROM operator_cards WHERE id=628;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='61c1e6fb-dfbf-4ccb-978e-599b35ca0bd8';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='61c1e6fb-dfbf-4ccb-978e-599b35ca0bd8';"
```

Observed before the heal: card 628 `doctor_stalled_no_artifact | open |
MAQ-429`; target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq428`; no live agent row.

### C2 — the branch carried the artifact; the host worktree was stale

```
cd /home/barceloneta/code/maquinista.maq428
git status -sb            # before reset: ## maq428...origin/main, at 90d08aa
git log --oneline 90d08aa..origin/maq428
```

Observed: four task commits on `origin/maq428` (`4b9c57f`, `dfd239b`,
`43573f3`, `a5f8185`) while the host worktree sat clean at the spawn base.

### C3 — the three test regressions were reproduced

```
cd /home/barceloneta/code/maquinista.maq428
go test ./internal/pipeline 2>&1 | grep -- '--- FAIL' -A2
go test ./internal/taskscheduler 2>&1 | grep -- '--- FAIL' -A2
```

Observed:

- `TestVerdict_NotifyPerOutcome/needs-human` received the round-cap card.
- `TestOrphanSweep_RetiresUnrecoverableRow` found zero alerts for the new
  `Orphan retired` wording.
- `TestRetireFrozenClaims{,_RespawnCapParks,_NeverStreamedClassifiedStall}`
  found zero action-named notes because the short `impl-*` test ids rendered
  as `Agent silent`.

### C4 — the recovered tree is green

```
cd /home/barceloneta/code/maquinista.maq428
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./...; echo test_rc=$?
```

Observed after the fix: build 0, vet 0, full suite 0 (all packages `ok`).

### C5 — PR #227 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq428
gh pr view 227 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 227 --json headRefOid --jq .headRefOid)"
```

Observed: `OPEN | [MAQ-428] Notifications: prefix pipeline cards with a
readable action name, not emoji-only | .../pull/227 | maq428 -> main`;
`headRefOid` is `d41cfdd`, the healed worktree HEAD. The body carries
`## What?` and `## Why?` and cites MAQ-428.

### C6 — the target task carries the PR through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='61c1e6fb-dfbf-4ccb-978e-599b35ca0bd8';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/227 | open | 3`.

### C7 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=628;"
```

The card's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #227, so the next sweep closes row 628 with `doctor:healed`. No SQL writes
were used to force it.

### C8 — transition provenance: typed verbs only

Transitions used: `git` (fetch/reset/commit/push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads are read-only
SELECTs.
