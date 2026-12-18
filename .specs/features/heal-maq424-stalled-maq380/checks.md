# Heal MAQ-424 checks

Profile: light

## Intent

Prove the MAQ-424 finding healed through the machine's own transitions:
MAQ-380 now carries PR #217, sits in `review`, and the PR delivers the full
task artifact (ADR-0009 Rev 5/6, ADR-0012 trigger check, PRD ranking +
deterministic PDF) rather than the stale partial PR #212. `$PGURL` is the
daemon's `DATABASE_URL`.

## Checks

### C1 — the card found the exact state

```
psql "$PGURL" -c "SELECT id, kind, status, task_id FROM operator_cards WHERE id=590;"
psql "$PGURL" -x -c "SELECT id, status, pr_url, pr_state, worktree_path FROM tasks WHERE id='3f9f7281-884c-4de0-96fc-c7d2031b828a';"
psql "$PGURL" -c "SELECT id, role, status FROM agents WHERE task_id='3f9f7281-884c-4de0-96fc-c7d2031b828a';"
```

Observed before the heal: card 590 `doctor_stalled_no_artifact | open`;
target task `pending_approval` with `pr_url` NULL at
`/home/barceloneta/code/maquinista.maq380`; all six agent rows `dead`.

### C2 — the branch carried the artifact; the host worktree was stale

```
cd /home/barceloneta/code/maquinista.maq380
git log --oneline origin/main..origin/maq380
git status -sb            # before reset: ## maq380...origin/main [behind 2], at 965f982
git show --stat --oneline ca12d08 f7897da 2c0fd69 a7ff8ce | head -40
```

Observed: five task commits on `origin/maq380` (ADRs + PRD + PDF
generator + two PDF layout fix commits) while the host worktree was still
at the spawn base `965f982` with a clean tree. The review round 3 comment
therefore described `f7897da` while `a7ff8ce` already carried the cover
layout fix on the remote.

### C3 — PR #212 is not the task artifact

```
gh api repos/maquinista-labs/maquinista/pulls/212 --jq '{head:.head.ref,sha:.head.sha}'
gh api repos/maquinista-labs/maquinista/pulls/212/files --jq '.[].filename'
```

Observed: head `docs-landscape-rerun` at `ea1945d`; files are only
`ADRs/0009-…md` and `ADRs/0012-…md` — no PRD markdown/PDF, no generator,
and a head branch different from the task branch. It predates the task
(created 09:16Z; task created 16:19Z) and is not the work `maq380` produced.

### C4 — the target worktree now carries the artifact on current main

```
cd /home/barceloneta/code/maquinista.maq380
git fetch origin
git status -sb
git log --oneline --decorate -8
```

Observed after the heal: `## maq380...origin/main [ahead 8]`; HEAD
`20476d7` on top of merge commit `d2d1675` (current `origin/main`
`b22ba53`), with the five task commits preserved. The ADR-0009 merge
conflict kept both the Rev 5/6 amendments and MAQ-384's F0-surface
amendment.

### C5 — the PDF is valid and deterministic

```
cd /home/barceloneta/code/maquinista.maq380
node scripts/prd-pdf.mjs
git diff --exit-code -- docs/prd/2026-12-18-prd-priority-ranking.pdf
pdftotext docs/prd/2026-12-18-prd-priority-ranking.pdf /tmp/prd.txt
grep -n 'within +/-20%' /tmp/prd.txt
node --check scripts/prd-pdf.mjs
```

Observed: generator writes 19 pages / 61,145 bytes; a second run is
byte-identical (`git diff --exit-code` succeeds); `pdftotext` exits 0 with
no syntax errors (the pre-heal PDF failed with
`Too few (0) args to 'm' operator`); the F0 criterion renders as
`within +/-20%` (the pre-heal PDF dropped `±`); `node --check` passes.

### C6 — PR #217 is the healed artifact and follows the PR contract

```
cd /home/barceloneta/code/maquinista.maq380
gh pr view 217 --json number,state,title,url,headRefName,headRefOid,baseRefName,mergeable,body
test "$(git rev-parse HEAD)" = "$(gh pr view 217 --json headRefOid --jq .headRefOid)"
gh pr view 217 --json files --jq '.files[].path' | sort | tee /tmp/pr217-files.txt
for f in \
  ADRs/0009-grok-bot-coding-product-mvp-and-pricing.md \
  ADRs/0012-laze-benchmark.md \
  docs/prd/2026-12-18-prd-priority-ranking.md \
  docs/prd/2026-12-18-prd-priority-ranking.pdf \
  scripts/prd-pdf.mjs; do
  grep -qxF "$f" /tmp/pr217-files.txt || { echo "MISSING $f"; exit 1; }
done
echo PR217_ARTIFACT_OK
```

Observed: `OPEN | [MAQ-380] Docs: ADR-0009 Rev 5/6 landscape re-run +
web-app-first pivot + PRD ranking |
https://github.com/maquinista-labs/maquinista/pull/217 | maq380 -> main |
MERGEABLE`; `headRefOid` is `20476d719f440b563663bd3327783785ff3eac8f`, the
same commit as `git rev-parse HEAD` in the healed worktree; the body carries
`## What?` and `## Why?` and cites MAQ-380. The PR file list is exactly:
`ADRs/0009-grok-bot-coding-product-mvp-and-pricing.md`,
`ADRs/0012-laze-benchmark.md`, `ADRs/README.md`,
`docs/prd/2026-12-18-prd-priority-ranking.md`,
`docs/prd/2026-12-18-prd-priority-ranking.pdf`, `docs/prd/README.md`, and
`scripts/prd-pdf.mjs`; the loop prints `PR217_ARTIFACT_OK`, so the artifact
claim is pinned to the PR contents, not just the local worktree.

### C7 — the target task left pending_approval through the typed transition

```
psql "$PGURL" -c "SELECT status, pr_url, pr_state FROM tasks WHERE id='3f9f7281-884c-4de0-96fc-c7d2031b828a';"
```

Observed after `maquinista tasks set-pr` (exit 0): `review |
https://github.com/maquinista-labs/maquinista/pull/217 | open`. The
review-round counter stayed at 3 — `set-pr` records the PR and flips the
status, it does not reset the review budget.

**Round-budget limitation (stated plainly):** with
`DefaultMaxReviewRounds = 3`, `recordReviewRound` incrementing before the
review, and `applyVerdict` parking on `changes_requested` when
`review_rounds >= maxRounds`, the next reviewer spawn for #217 is round 4 and
**any** `request_changes` verdict immediately re-parks the task in
`pending_approval`. The machine has no sanctioned transition that resets
`review_rounds` when a new PR supersedes an old artifact, and this heal did
not hand-reset the counter (no SQL writes). #217 therefore gets one more
review round under the existing cap; if it requests changes, a human decides
the next move rather than assuming the fixer loop still has budget.

The card's premise (`pending_approval` + `pr_url` NULL) no longer matches,
so the sweep's auto-resolution arm applies on its next tick.

### C8 — the tree still builds and vets

```
cd /home/barceloneta/code/maquinista.maq380 && go build ./... && go vet ./... && echo BUILD_VET_OK
```

Observed: `BUILD_VET_OK`. The target PR is docs/script-only; the build and
vet gates pass before the reviewer leg.

### C9 — transition provenance: typed verbs only

Transitions used: `git` (fast-forward, merge, commit, push), `gh pr
create`, and `maquinista tasks set-pr`. No SQL `UPDATE`/`DELETE` ran
against `tasks`, `agents`, or `merge_queue`; state reads are read-only
SELECTs.
