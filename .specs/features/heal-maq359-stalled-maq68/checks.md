# Heal MAQ-359 checks

Profile: light

## Intent

Prove the stalled MAQ-68 round got its approved artifact landed through the
machine's own transitions: the task now carries a PR and sits in `review`; the
PR is the work described by the implementor result and approved by the
reviewer; the lost tree was replayed from the retained guest transcript; and
the guard behaves as intended in the project suite. `$PGURL` is the daemon's
`DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, issue_key, task_id FROM operator_cards WHERE task_id='d750f188-9c2c-4644-81ef-27dffd5137b0';"
```
Observed: row 560, `doctor_stalled_no_artifact | open | MAQ-359 |
d750f188-9c2c-4644-81ef-27dffd5137b0` (created 19:56:13 CET 14/12). The card
remains open on purpose until the next sweep observes the healed state.

### C2 — the round was approved but the PR artifact never existed

```
psql "$PGURL" -c "SELECT kind, left(content,220) FROM task_context WHERE task_id='d750f188-9c2c-4644-81ef-27dffd5137b0' ORDER BY created_at;"
```
Observed: the implementor `result` describing the R-05 guard; reviewer
`VERDICT: approve`; then
`outbox: open_pr failed after 6 attempts … nothing delivered — 0 commits ahead
of origin/main (branch "maq68")`. That failure is the transition that parked
`ready_to_merge → pending_approval`.

### C3 — the host worktree had no task commit; the edits only existed in the guest transcript

```
cd /home/barceloneta/code/maquinista.maq68 && git reflog --oneline -5
ls /home/barceloneta/sandbox-run/implementor-d750f188-9c2c-4644-81ef-27dffd5137b0/transcript/
```
Observed before recovery: reflog showed only `reset: moving to HEAD` on
`6bfc863`; the transcript file
`2026-12-14T18-31-58-059Z_01a275d3-656a-7118-a49e-64dd5a5192be.jsonl` was
present (518 KB). Replay script asserted each transcript old text matched
exactly once on the spawn base before replacing it.

### C4 — the recovered tree is the approved work, and the guard proves both enqueue doors

```
cd /home/barceloneta/code/maquinista.maq68 && git show --stat --oneline 99acdb6
cd /home/barceloneta/code/maquinista.maq68 && go test ./internal/pipeline \
  -run 'TestMergeRepoMismatch|TestMergeEnqueuePass_RepoMismatchParks|TestRunMergeOnApprove_RepoMismatchParks' -count=1 -v
```
Observed: commit `99acdb6` changes exactly `arch/pipeline.md`,
`internal/pipeline/merge.go`, `internal/pipeline/merge_repo_guard_test.go`
(249 insertions, 4 deletions). The identity tests pass (https/ssh/case/local
origins), the DB-backed periodic-pass mismatch test parks with no queue row
and an observation naming both URLs, and the approve-door test fires zero
merges and creates no entry.

### C5 — the full touched suite is green on the merged head

```
cd /home/barceloneta/code/maquinista.maq68 && gofmt -l internal/pipeline/merge.go internal/pipeline/merge_repo_guard_test.go
cd /home/barceloneta/code/maquinista.maq68 && go build ./... && go vet ./internal/pipeline/...
cd /home/barceloneta/code/maquinista.maq68 && TMPDIR=$HOME/tmp go test ./internal/pipeline -count=1
cd /home/barceloneta/code/maquinista.maq68 && git merge-base --is-ancestor origin/main HEAD && echo ANCESTOR_OK
```
Observed: gofmt prints nothing; build and vet exit 0; full package
`ok github.com/maquinista-labs/maquinista/internal/pipeline 75.788s`;
`ANCESTOR_OK` on head `381f10e` after merging `origin/main`.

### C6 — PR #176 is open, conventional, and stamped with the typed verb

```
gh pr view 176 --json state,title,url --jq '.state+" | "+.title+" | "+.url'
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='d750f188-9c2c-4644-81ef-27dffd5137b0';"
```
Observed: `OPEN | [MAQ-68] Merge-leg repo mismatch guard (worktree origin vs
PR repo) | https://github.com/maquinista-labs/maquinista/pull/176`; task
`review | https://github.com/maquinista-labs/maquinista/pull/176 | open`.
Written by `maquinista tasks set-pr`; the stalled sweep's `pr_url IS NULL`
predicate can no longer match.

### C7 — transition provenance: typed verbs only

Transitions used: `git` (replay edits, commit, merge, push), `gh pr create`,
`maquinista tasks set-pr`, `maquinista tasks release`. No SQL `UPDATE`/`DELETE`
ran against `tasks`, `agents`, or `merge_queue` (state changes are read-only
psql SELECTs). The transcript replay is ordinary file editing on the target
worktree, not inherited runtime config.
