# Heal MAQ-450 checks

Profile: light

## Intent

Prove MAQ-450 healed through the machine's own transitions: the stalled
MAQ-443 now carries PR #240, sits in `review`, and the recovered tree passes
the Go gates the guest leg could not run. `$PGURL` is the daemon's
`DATABASE_URL`.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -c "SELECT id, kind, status, task_id, issue_key, resolved_by FROM operator_cards WHERE id=632;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, worktree_path FROM tasks WHERE id='80aa0485-006e-4e24-a63f-f52a97ae17be';"
psql "$PGURL" -c "SELECT id, role, status, runner_type FROM agents WHERE task_id='80aa0485-006e-4e24-a63f-f52a97ae17be';"
```

Observed before the heal: card 632 open against MAQ-443; target task
`pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq443`; the only implementor row `dead`
with `runner_type=vm`.

Observed after `set-pr`: target task `review | .../pull/240 | open`;
card 632 resolves on the next doctor sweep.

### C2 — the host worktree held no artifact

```
cd /home/barceloneta/code/maquinista.maq443
git status -sb
git log --oneline -1
git branch -r --list origin/maq443
```

Observed before the heal: branch `maq443` clean and level with `origin/main`
at `67a311c`; `origin/maq443` did not exist. The pre-review gate's
`rev-parse origin/maq443` failure was therefore accurate.

### C3 — the guest transcript carried the lost writes

```
ls /home/barceloneta/sandbox-run/implementor-80aa0485-006e-4e24-a63f-f52a97ae17be/transcript/
jq -r 'select(.type=="message" and .message.role=="assistant") | .message.content[]? | select(.type=="toolCall") | .arguments.command' \
  /home/barceloneta/sandbox-run/implementor-80aa0485-006e-4e24-a63f-f52a97ae17be/transcript/*.jsonl | wc -l
```

Observed: one retained JSONL transcript with 128 bash tool calls, including
the migration, monitor, reconciliation and regression-test writes.

### C4 — the replayed tree is green on the host

```
cd /home/barceloneta/code/maquinista.maq443
gofmt -l internal/monitor/event.go internal/monitor/monitor.go internal/monitor/sink.go internal/monitor/sink_outbox.go internal/monitor/source_bridge.go internal/monitor/source_pi.go internal/monitor/source_vm.go internal/monitor/transcript.go internal/monitor/vm_reconcile.go internal/monitor/source_vm_reconcile_test.go cmd/maquinista/cmd_start.go
go build ./...; echo build_rc=$?
go vet ./internal/monitor/... ./cmd/maquinista/...; echo vet_rc=$?
go test ./...; echo test_rc=$?
```

Observed after replay + the batched-outbox test-contract correction:
build 0, vet 0, full suite 0 (all packages `ok`). The monitor regression
tests specifically pass:

```
go test ./internal/monitor -run 'TestVMSource_DefersWatermarkUntilCommit|TestVMSource_DiscoverIncludesStoppedMirror|TestReconcileVMHistory' -count=1
```

### C5 — PR #240 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq443
gh pr view 240 --json number,state,title,url,headRefName,headRefOid,baseRefName,body
test "$(git rev-parse HEAD)" = "$(gh pr view 240 --json headRefOid --jq .headRefOid)"
```

Observed: `OPEN | [MAQ-443] VM chat history: persist-before-advance + boot
reconciliation | .../pull/240 | maq443 -> main`; `headRefOid` is `b3e1ef2`,
the healed worktree HEAD. The body carries `## What?` and `## Why?` and cites
MAQ-443.

### C6 — the target task carries the PR through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='80aa0485-006e-4e24-a63f-f52a97ae17be';"
```

Observed after `maquinista tasks set-pr`: `review |
https://github.com/maquinista-labs/maquinista/pull/240 | open`.

### C7 — the doctor card premise no longer holds

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_by FROM operator_cards WHERE id=632;"
```

The card's auto-resolution predicate is `pr_url IS NOT NULL OR status NOT IN
('review','pending_approval') OR a live agent exists`; `pr_url` now carries
PR #240, so the doctor closes the card itself on the next sweep. No SQL write
forced it.

### C8 — transition provenance: typed verbs only

Transitions used: `git` (replay/push), `gh pr create`, and
`maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran against `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads are read-only
SELECTs. This dossier's own task is completed through the normal
`set-pr`/`mark-review` route.
