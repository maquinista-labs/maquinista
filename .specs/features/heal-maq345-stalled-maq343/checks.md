# Heal MAQ-345 checks

Profile: light

## Intent

Prove the MAQ-345 finding: MAQ-343 produced two commits in its guest but the
relay credential mismatch kept both off `origin`, the second review approved a
base tree, `open_pr` failed, and the task parked. The heal recovers the lost
edits from the retained guest transcripts, proves the same change green on the
host, lands it as PR #141, and stamps the task through the typed `set-pr`
transition — never a hand state edit.

## Checks

### C1 — the card and its premise

```
psql "$PGURL" -c "SELECT id, kind, status, dedup_key FROM operator_cards WHERE id=467;"
psql "$PGURL" -c "SELECT id, status, pr_url, pr_state, worktree_path FROM tasks WHERE id='b2771314-93a1-4828-a456-1ce73780190f';"
```
Observed before: card 467 `doctor_stalled_no_artifact | open`; task
`pending_approval | pr_url NULL | pr_state NULL`, worktree
`/home/barceloneta/code/maquinista.maq343`.

### C2 — the claimed commits were never pushed and do not exist on the host

```
cd /home/barceloneta/code/maquinista.maq343
git status --porcelain && git rev-parse HEAD
git cat-file -t f6cc472; git cat-file -t e98fb92
git ls-remote origin refs/heads/maq343
gh pr list --state all --head maq343 --json number --jq 'length'
```
Observed: clean tree at `7a5d62b`; both `cat-file` calls `fatal: Not a valid
object name`; no remote `maq343`; 0 PRs. The result rows still name the two
commits — the artifacts lived only in the per-boot guest disk.

### C3 — the lost edits are recoverable from the retained guest transcripts

```
ls /home/barceloneta/sandbox-run/implementor-b2771314-93a1-4828-a456-1ce73780190f-r2/transcript/
ls /home/barceloneta/sandbox-run/fixer-b2771314-93a1-4828-a456-1ce73780190f/transcript/
grep -o 'e98fb92\|f6cc472' /home/barceloneta/sandbox-run/*b2771314*/transcript/* | sort | uniq -c
```
Observed: both transcript files exist; `f6cc472` appears in the implementor
transcript and `e98fb92` in the fixer transcript (commit-message tool results).
Replaying their `edit`/`write` calls reproduces the same 18-file diff named by
the implementor/fixer result rows.

### C4 — the replay is green at the recovered HEAD

```
cd /home/barceloneta/code/maquinista.maq343
go build ./... && go vet ./internal/pipeline ./internal/taskscheduler ./internal/doctor ./internal/egress ./internal/sandbox/gitrelay
go test ./internal/egress ./internal/sandbox/gitrelay ./internal/pipeline ./internal/taskscheduler ./internal/doctor -count=1
git log --oneline -2
```
Observed after rebase onto `origin/main`: build/vet exit 0; all five packages
`ok`; HEAD commits are `[MAQ-343] Git relay: resolve the box's GH credential
alias` and `[MAQ-343] Freeze watchdog: never-streamed retries requeue, not
park`.

### C5 — the artifact and the typed transition

```
gh pr view 141 --json number,title,headRefName,state,url
psql "$PGURL" -c "SELECT status, pr_url, pr_state, review_rounds FROM tasks WHERE id='b2771314-93a1-4828-a456-1ce73780190f';"
```
Observed: PR 141 `[MAQ-343] Freeze watchdog: never-streamed retries requeue
instead of parking`, head `maq343`, open; task now
`review | https://github.com/maquinista-labs/maquinista/pull/141 | open | 2`.
This is the guarded `SetPRUrl` transition, not a manual UPDATE.

### C6 — the doctor card resolves at the source

```
psql "$PGURL" -c "SELECT id, kind, status, resolved_at FROM operator_cards WHERE dedup_key='b2771314-93a1-4828-a456-1ce73780190f';"
```
After the next doctor sweep the card's stated auto-resolve arm (`pr_url` lands)
closes row 467. No card stays open against a task that now has its PR; the
review dispatcher takes over from here.

## Verdict

The stall was a delivery failure, not abandoned work. Both lost commits were
recovered from the retained transcripts, proven green on the host, pushed, and
opened as PR #141; `set-pr` flipped MAQ-343 back to `review` with the artifact
recorded. The doctor card auto-resolves on the next sweep, and this dossier's
own PR carries the evidence trail for the heal pipeline.
