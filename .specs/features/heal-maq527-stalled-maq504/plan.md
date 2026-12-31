# Heal MAQ-527 — stalled MAQ-504 recovered from its pushed branch onto PR #315

## Finding

Doctor card 650 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-527, filed by the state-vs-artifact sweep at 03:00:46 CET) reported
pipeline task `37349de3-e9af-473d-b99e-0d7d9c00725f` —
`[MAQ-504] ADR-0034: native task board behind the provider seam (spec-first, docs-only)`
— sitting in `pending_approval` with `pr_url` NULL, no live `agents` row, and
worktree `/home/barceloneta/code/maquinista.maq504`. Last freeze class
`true_freeze`; review_rounds had capped at 3.

This is not an artifact-less round. `origin/maq504` carried five docs-only
commits (`5d17502`, `325d8f3`, `91b98cc`, `dcca998`, `49b7b96`) adding
ADR-0034 and the TB-01..TB-10 implementation ledger. The pre-review gate had
passed on `49b7b96`. What was missing was the PR hand-off and its typed
`tasks.pr_url` stamp — the same one-step-short seam documented in
`heal-maq486-stalled-maq474`.

## Diagnosis

1. **The completion path stopped before opening the PR.** Implementor r7
   recorded a clean result at 02:34:52 ("Docs-only MAQ-504 complete … pushed
   to origin") and the reviewer/fixer rounds ran on that pushed branch, but
   no leg ever called `gh pr create` or `maquinista tasks set-pr`. After the
   third `request_changes` verdict the round cap parked the task in
   `pending_approval`; with `pr_url` still NULL that pair matches the doctor's
   stalled-without-artifact predicate exactly.
2. **The daemon worktree held a stale branch.** `/home/barceloneta/code/maquinista.maq504`
   was checked out on local `maq504` at `560e9ab` — an older draft whose ADR
   filename (`ADRs/0034-native-task-board.md`, 321 lines) and ledger
   (179 lines) do not match the pushed branch (`ADRs/0034-native-task-board-behind-provider-seam.md`,
   477 lines; ledger 638 lines). The round-2 fixer result cites the stale
   draft's path and a nav baseline that only exists in that draft, which is
   consistent with that round working from the stale worktree and never
   pushing a commit. The pushed branch remains the authoritative artifact;
   the stale worktree was restored from `origin/maq504`, not merged.
3. **Nothing watches `pending_approval` + no PR.** Correctly carded by the
   doctor; the continuation is to land the artifact that already exists,
   not to re-open the implementation round or close the task.

## Resolution

1. Restored the subject worktree to the pushed branch
   (`git checkout -B maq504 origin/maq504`, head `49b7b96`), discarding the
   stale local draft.
2. Rebased the five docs-only commits onto current `origin/main` (`00c045b`),
   resolving the one `ADRs/README.md` conflict by keeping the new ADR-0034 row
   together with the already-landed 0036/0037 rows. Result: `d843433`.
3. Verified on the host: `go build ./...` rc=0, `go vet ./...` rc=0,
   `git diff --check origin/main..HEAD` rc=0; the diff is exactly three docs
   files. Force-pushed with lease (`49b7b96 → d843433`).
4. Opened **PR #315** against `main` with a title-case title and a
   `## What?` / `## Why?` body citing MAQ-504; `gh pr view` reports
   `OPEN | MERGEABLE`, and `headRefOid` equals the worktree HEAD.
5. Stamped the subject through the typed verb
   `maquinista tasks set-pr --id 37349de3… --url .../pull/315`. MAQ-504 now
   sits `review` with `pr_url=.../pull/315`, `pr_state=open`; doctor card
   650's auto-resolution predicate ("`pr_url` lands") is now true and the
   next sweep closes it with `doctor:healed`.

The round cap (3) still applies to the subject's review cycle: the artifact
is now visible for the human decision the park was asking for, but this heal
deliberately does not reset or bypass the cap. No SQL write touched `tasks`,
`agents`, `operator_cards`, or `merge_queue`; state reads were read-only
SELECTs.

## Adjacent finding (not fixed here)

Fixer round 2 and the stale worktree disagree with the pushed branch. The
round recorded a result against files that do not exist at `origin/maq504`,
which means a pipeline leg could report work that never landed. That is a
dispatch/staging seam concern (worktree vs staged branch identity) outside
this finding's scope; it is recorded as an observation on this heal task
rather than patched with a task-specific exception.

## Remediation decision

This task (MAQ-527) ships the heal evidence as this dossier PR. The MAQ-504
artifact travels in PR #315 so the normal review pipeline owns its quality.
No class-level code change is added: the state-vs-artifact doctor already
detects the condition, and the dispatch/review passes already own the round.

## arch/ impact

None. No schema, daemon topology, or routing change; this is a state
transition plus a documentation-only heal dossier.
