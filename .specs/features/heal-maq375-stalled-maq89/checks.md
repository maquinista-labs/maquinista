# Heal MAQ-375 checks

Profile: light

## Intent

Prove the stalled MAQ-89 round got its intended artifact landed through the
machine's own transitions: the target task now carries PR #200 and sits in
`review`; the PR removes the embedded dashboard serve path and its Go gate is
green. `$PGURL` is the daemon's `DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, issue_key, task_id FROM operator_cards WHERE task_id='2aceff7d-808d-410e-818b-ae85a0223681';"
psql "$PGURL" -c "SELECT id, status, pr_url, worktree_path FROM tasks WHERE id IN ('2aceff7d-808d-410e-818b-ae85a0223681','78a1e1da-fb51-4446-8993-55f294e53295');"
```

Observed before the heal: operator card row 587,
`doctor_stalled_no_artifact | open | MAQ-375`; target task was
`pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq89`.

### C2 — the round finished in the guest but never committed on the host

```
cat /home/barceloneta/sandbox-run/implementor-2aceff7d-808d-410e-818b-ae85a0223681/transcript/*.jsonl
cd /home/barceloneta/code/maquinista.maq89 && git reflog --oneline -5
git -C /home/barceloneta/code/maquinista.maq89 rev-parse origin/maq89
```

Observed before recovery: the transcript contains the complete `rm -rf`,
`edit`, `write`, `cat >` and `node` mutation sequence for the cutover and the
final `maquinista-done`; the host worktree was clean at `ce78584` with zero
commits ahead of `origin/main`; `origin/maq89` did not resolve. The
pre-review gate observation names exactly that missing ref.

### C3 — the recovered tree implements the accepted contract

```
cd /home/barceloneta/code/maquinista.maq89 && git show --stat --oneline 953b3b9
cd /home/barceloneta/code/maquinista.maq89 && git diff --name-status ce78584..HEAD
```

Observed: the cutover commit deletes `internal/dashboard/*`,
`internal/tunnel/manager.go`, `cmd/maquinista/cmd_dashboard*.go`,
`scripts/systemd/maquinista-dashboard.service`, `maquinista-ui/SOURCE.sha`,
and `scripts/dashboard-source-hash.sh`; it rewrites `/dashboard` to use
`MAQUINISTA_DASHBOARD_URL`, makes top-level start/stop/status/logs
orchestrator-only, and updates `Makefile`, deploy script, arch, docs and UI
e2e setup. A new `TestDashboardCommandRemoved` pins the removed CLI.

### C4 — no old serve-path references remain in runnable code

```
cd /home/barceloneta/code/maquinista.maq89 && \
  ! test -d internal/dashboard && ! test -d internal/tunnel && \
  ! find . -path ./.git -prune -o -name standalone.tgz -print | grep -q . && \
  ! grep -rq 'dashboardStart\|runDashboardStart\|dashboardSpec' cmd internal
```

Observed: exit 0. Remaining `MAQUINISTA_DASHBOARD_AUTH`/`THEME` references
are UI-tier env vars or historical plans, not the retired agent serve path.

### C5 — full Go gate green on the merged tree

```
cd /home/barceloneta/code/maquinista.maq89 && go test ./...
cd /home/barceloneta/code/maquinista.maq89 && go vet ./...
```

Observed: every package `ok` (including `cmd/maquinista`, `internal/config`,
`internal/bot`, `internal/pipeline`); `go vet` produced no output.

### C6 — the branch is based on current main

```
cd /home/barceloneta/code/maquinista.maq89 && git log --oneline --decorate -4
```

Observed: `953b3b9` (the cutover) plus merge commit `cd6ed97` on top of
`68a767d` (`origin/main`). PR #200 reports `HEAD maq89 -> base main` and
`MERGEABLE`.

### C7 — PR #200 is open and stamped on the target task

```
gh pr view 200 --json state,title,url,headRefName,baseRefName,mergeable
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='2aceff7d-808d-410e-818b-ae85a0223681';"
```

Observed: `OPEN | [MAQ-89] Cutover + decommission the embedded dashboard
serve path | https://github.com/maquinista-labs/maquinista/pull/200 |
maq89 -> main | MERGEABLE`; target task `review | .../pull/200 | open`.

### C8 — transition provenance: typed verbs only

Transitions used: `git` (replay, commit, merge, push), `gh pr create`,
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, or `merge_queue` (state changes are read-only SELECTs).