# Heal MAQ-468 checks

Profile: light

## Intent

Prove MAQ-468 healed through the machine's own transitions: the stalled
MAQ-460 left `pending_approval`, a fresh implementor round owns it, and the
doctor card's auto-resolution predicate is satisfied. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card and its premise before the heal

```
psql "$PGURL" -x -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=645;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, review_rounds, worktree_path FROM tasks WHERE id='c5f5802a-f55d-4743-b095-4fc126b16c58';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='c5f5802a-f55d-4743-b095-4fc126b16c58' ORDER BY started_at;"
```

Observed before the heal: card 645 `doctor_stalled_no_artifact | open |
task_id=c5f5802a… | resolved_by NULL`; target task `pending_approval`,
`pr_url` NULL, `review_rounds=0`, worktree
`/home/barceloneta/code/maquinista.maq460`; implementor rows r1/r2/r3 all
`dead`.

### C2 — no artifact existed on the host or the remote

```
cd /home/barceloneta/code/maquinista.maq460
git status --short --branch
git rev-parse HEAD
git log --oneline origin/main..HEAD
git ls-remote origin refs/heads/maq460
```

Observed: clean worktree on `maq460` at `600bf0e` (behind `origin/main` by 12
commits), zero commits ahead of main, and `git ls-remote` printed nothing for
`refs/heads/maq460`. The r3 result note claimed an implementation, but no
bytes were delivered; there was no branch or retained guest transcript to
recover.

### C3 — the task left pending_approval through the typed verb

```
cd /home/barceloneta/code/maquinista
./maquinista requeue c5f5802a-f55d-4743-b095-4fc126b16c58 --by healer-2bb3b538-908a-4326-95ca-56301fd5ee05
psql "$PGURL" -x -c "SELECT status, claimed_by, claimed_at, pr_url FROM tasks WHERE id='c5f5802a-f55d-4743-b095-4fc126b16c58';"
psql "$PGURL" -c "SELECT id, role, status, started_at FROM agents WHERE task_id='c5f5802a-f55d-4743-b095-4fc126b16c58' ORDER BY started_at DESC LIMIT 2;"
```

Observed: `Requeued: c5f5802a… (by healer-2bb3b538…)`; the task moved to
`claimed` under the scheduler, and `implementor-c5f5802a…-r4` came up
`running` with `claimed_by=@implementor-c5f5802a…-r4`. No SQL write was used
to force a transition.

### C4 — the branch starts from current main

```
cd /home/barceloneta/code/maquinista.maq460
git rev-parse --short HEAD
git status -sb
```

Observed: `91077d2` (`origin/main` tip at heal time), clean
`## maq460...origin/main`.

### C5 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=645;"
```

Card 645's auto-resolution predicate is "the task left `review`/
`pending_approval`, `pr_url` landed, or a live agent exists"; the requeue and
fresh r4 round satisfy it, so the next sweep resolves the row with
`doctor:healed`. No direct write to `operator_cards` was made.

### C6 — compile and vet gate on the heal diff

```
cd /home/barceloneta/code/maquinista.maq468
go build ./...; echo build_rc=$?
go vet ./...; echo vet_rc=$?
go test ./internal/doctor; echo doctor_rc=$?
```

Observed: build 0, vet 0, `internal/doctor` PASS. The full `go test ./...`
run on this box is red in `internal/sidecar`, `internal/soul`,
`internal/taskscheduler` with pre-existing shared-Postgres test-infra races
(`database "maquinista_t_…" does not exist`, `unexpected EOF` applying a
migration) — none of those packages are touched by this documentation-only
diff.

### C7 — transition provenance

Transitions used: `git merge --ff-only origin/main` on the clean subject
branch and `maquinista requeue` for `pending_approval → ready`. No SQL
`UPDATE`/`DELETE` ran against `tasks`, `agents`, `operator_cards`, or
`merge_queue`; state reads were read-only SELECTs.
