# Heal MAQ-424 — stalled pending_approval MAQ-380 (branch artifact existed; PR opened as #217)

## Finding

Doctor card MAQ-424 (`operator_cards` row 590, kind
`doctor_stalled_no_artifact`, filed 2026-12-18 17:54 CET by the
state-vs-artifact sweep, MAQ-321): pipeline task
`3f9f7281-884c-4de0-96fc-c7d2031b828a`
(`[MAQ-380] Docs: ADR-0009 Rev 5/6 landscape re-run + web-app-first pivot
(2026-12-18) + ADR-0012 trigger check + PRD ranking`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. The latest
freeze class was `unclassified`, and the task had been parked since
17:36:14 CET after review round 3 hit the cap. Worktree:
`/home/barceloneta/code/maquinista.maq380`.

## Diagnosis

**The work was on the remote branch; the task had no PR and its host
worktree was stale.** The task branch `origin/maq380` carried five commits
past the spawn base (`ca12d08`, `ca61897`, `f7897da`, `2c0fd69`, `a7ff8ce`)
— the ADR-0009 Rev 5/6 amendments, the ADR-0012 trigger check, the PRD
markdown/PDF and its generator, plus the PDF layout fixes from the review
rounds. The host worktree, however, was still clean at the spawn base
`965f982`; it had never been reset to `origin/maq380`, so the pipeline's
round 3 reviewed `f7897da` while the owner had already pushed the cover
fix in `a7ff8ce`.

**Why the card matched:** the task was parked by the review-round cap
(`VERDICT: request_changes (round cap 3 reached — needs human)`) with
`pr_url` NULL. The pipeline had posted its round comments against the
older open PR #212 (`docs-landscape-rerun`), a pre-task partial PR that
contains only the two ADR commits and none of the PRD/PDF work. That PR is
not the task artifact: its head does not carry the branch the task worked
on, and its diff omits the PRD ranking the task's body requires.

**The artifact also still had two concrete defects at the pushed head.**
The committed PDF's arrow paths emitted the operator before its operands
(`m x y l …` instead of `x y m …`), so `pdftotext` reported malformed path
streams, and the `±` tolerance in the F0 acceptance criterion was silently
dropped by `sanitize()`. Both were explicitly named in the review rounds,
so leaving them would only burn another round.

## Resolution

Landed the already-earned artifact through the machine's own transitions
and made the two remaining PDF contract fixes:

1. Fast-forwarded the target worktree to `origin/maq380` (it was clean at
   the stale spawn base) and merged current `origin/main` (`b22ba53`),
   resolving the single ADR-0009 amendment-list conflict by keeping both
   the Rev 5/6 amendments and MAQ-384's F0-surface amendment.
2. Fixed `scripts/prd-pdf.mjs`:
   - `arrowPath()` now emits PDF coordinates before the `m`/`l` operator
     (`x y m`, not `m x y`), so the arrow shafts are valid paths.
   - `sanitize()` maps `±` to `+/-`, preserving the F0 tolerance in the
     rendered PDF.
3. Regenerated `docs/prd/2026-12-18-prd-priority-ranking.pdf` with the
   repo's own `node scripts/prd-pdf.mjs`; a second run reproduces it
   byte-for-byte, and `pdftotext` now parses the whole PDF without a syntax
   error.
4. Pushed `maq380`, opened **PR #217** (title case, `## What?` / `## Why?`
   body citing MAQ-380), and recorded it with the typed verb
   `maquinista tasks set-pr`. The target task moved
   `pending_approval → review` with `pr_url=.../pull/217` and
   `pr_state=open`; no SQL writes touched task state. PR #217's head is
   `20476d7`, the same commit as the healed worktree, and its file list
   carries the PRD markdown/PDF, the generator, and both ADRs.
5. The doctor card's auto-resolution arm is now true (`pr_url` landed and
   the task left `pending_approval`); the next sweep can close row 590.

**Review budget stays spent.** `set-pr` does not reset `review_rounds`, so
the counter remains 3. The next reviewer spawn is round 4 and, because
`DefaultMaxReviewRounds` is 3, any `request_changes` on #217 re-parks the
task immediately (`applyVerdict`: `review_rounds >= maxRounds` →
`pending_approval`). No sanctioned transition resets the review budget when
a new PR supersedes the old artifact, and this heal deliberately did not
hand-edit the counter. #217 gets one more review under the existing cap; a
further request_changes is a human decision, not another fixer round.

PR #212 is left untouched: it is a pre-task manual partial PR, not the
branch this task produced, and this heal does not close other people's PRs.
The task now points at #217, so PR comments, pickup markers and the merge
queue use the artifact that actually carries the task's work.

## Why the class fix is not here

The card explicitly says: "Doctor must NOT auto-repair this — the outbox
drainer re-dispatches it when the branch carries no artifact (MAQ-367);
this card's whole job is to make the silent skip loud." This heal restores
the specific artifact and leaves the class-level state machine to its
existing owners (the drainer/merger-phase transitions and the review
round-cap park). No new watcher leg was added.

## arch/ impact

None. The target PR changes ADRs, PRD docs, and a standalone PDF generator
script; no tables, daemons, routes, or data flows change.
