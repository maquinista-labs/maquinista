# Heal MAQ-369 checks

Profile: light

## Intent

Prove the stalled MAQ-361 round got its approved artifact landed through the
machine's own transitions: the task now carries PR #181 and sits in
`review`; the PR diff is the work described by the approved implementor
result; the lost tree was replayed from the retained guest transcript; and
the recovered code passes its tests on the merged head. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the doctor card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, dedup_key FROM operator_cards WHERE dedup_key='53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434';"
psql "$PGURL" -c "SELECT id, status, pr_url, pr_state FROM tasks WHERE id='53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434';"
```
Observed before recovery: card 569 `doctor_stalled_no_artifact | open |
53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434`; task `pending_approval` with
`pr_url` NULL. The card is left for the sweep to auto-resolve after the
`pr_url` transition.

### C2 — the round was approved but the tree never left the guest

```
psql "$PGURL" -c "SELECT kind, left(content,220) FROM task_context WHERE task_id='53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434' ORDER BY created_at;"
cd /home/barceloneta/code/maquinista.maq361 && git reflog --oneline -5
ls /home/barceloneta/sandbox-run/implementor-53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434-r2/transcript/
```
Observed: implementor r2 result; reviewer r2 `VERDICT: request_changes`;
fixer result; reviewer r3 `VERDICT: approve`; then
`outbox: open_pr failed after 6 attempts … nothing delivered — 0 commits
ahead of origin/main (branch "maq361")`. Before recovery the worktree
reflog showed only `reset: moving to HEAD` at `d579689`; the 1.2 MB r2
transcript was present.

### C3 — replay is the approved work, with the guest's duplicate removed

```
cd /home/barceloneta/code/maquinista.maq361 && git show --stat --oneline adc908e
cd /home/barceloneta/code/maquinista.maq361 && git show --stat --oneline 5f3d64a
cd /home/barceloneta/code/maquinista.maq361 && grep -c "func AgentStalledBeforeFirstToken" internal/pipeline/freeze.go
```
Observed: `adc908e` changes exactly the ten files the approved result names
(`arch/pipeline.md`, `internal/pipeline/freeze.go`, `parkfanout.go`,
`sync.go`, `firsttoken_test.go`, `internal/taskscheduler/freeze.go` +
test, `internal/doctor/tasksweep.go` + test, `internal/sidecar/firsttoken.go`;
501 insertions, 89 deletions). `5f3d64a` removes the duplicate classifier
block the guest inserted twice (`1 file changed, 83 deletions(-)`); the grep
count is `1`.

### C4 — the recovered policy is green on the merged head

```
cd /home/barceloneta/code/maquinista.maq361 && gofmt -l <changed go files>
cd /home/barceloneta/code/maquinista.maq361 && go build ./...
cd /home/barceloneta/code/maquinista.maq361 && go vet ./internal/pipeline/... ./internal/taskscheduler/... ./internal/doctor/... ./internal/sidecar/...
cd /home/barceloneta/code/maquinista.maq361 && go test ./internal/pipeline ./internal/taskscheduler ./internal/doctor -count=1
cd /home/barceloneta/code/maquinista.maq361 && git merge-base --is-ancestor origin/main HEAD && echo ANCESTOR_OK
```
Observed: gofmt prints nothing; build and vet exit 0; the three DB-backed
packages pass (`pipeline 92.400s`, `taskscheduler 16.263s`, `doctor
13.010s`); `ANCESTOR_OK` after merging `origin/main` (MAQ-367 included).
The focused stall/park-card tests also pass:

```
go test ./internal/pipeline ./internal/taskscheduler ./internal/doctor ./internal/sidecar \
  -run 'TestAgentStalledBeforeFirstToken|TestCountFreezeRetires|TestReviewerStallReuseRound|TestWatchdog_StallClassifiedAndReissued|TestRetireFrozenClaims_NeverStreamedClassifiedStall|TestTaskSweep_StalledCardNamesFreezeClass|TestTaskSweep_ParkedCardDiagnosisNamesVerdict|TestNotifyParkFanout' -count=1
```

### C5 — PR #181 is open, conventional, and stamped with the typed verb

```
gh pr view 181 --json state,title,url --jq '.state+" | "+.title+" | "+.url'
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434';"
```
Observed: `OPEN | [MAQ-361] First-token stalls stop as infra failures, not
Needs Human | https://github.com/maquinista-labs/maquinista/pull/181`; task
`review | https://github.com/maquinista-labs/maquinista/pull/181 | open`.
Written by `maquinista tasks set-pr`; the sweep predicate
(`pending_approval` + `pr_url IS NULL`) can no longer match. The PR body has
the required `## What?` / `## Why?` sections and cites MAQ-361.

### C6 — transition provenance: typed verbs only

Transitions used on the target: `git` (transcript replay, commit, merge,
push), `gh pr create`, `maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE`
ran against `tasks`, `agents`, or `merge_queue`; psql was read-only. The heal
task itself records its evidence in this dossier and uses the normal
`set-pr` / `release` / `mark-review` skill path.
