# Heal MAQ-359 — stalled pending_approval MAQ-68 (approved work never left the guest; recovered from the transcript and landed as PR #176)

## Finding

Doctor card MAQ-359 (`operator_cards` row 560, kind
`doctor_stalled_no_artifact`, filed 19:56:13 CET 14/12 by the state-vs-artifact
sweep, MAQ-321): pipeline task `d750f188-9c2c-4644-81ef-27dffd5137b0`
(`[MAQ-68] ADR-0016 R-05 — merge-leg mismatch guard (worktree origin vs PR
repo)`) sat `pending_approval` with `pr_url` NULL and no live `agents` row —
a state that expects a PR artifact with nothing alive producing it. The heal
task (this task, `7041b65a-a47e-4198-8cc8-4cc1d74345e5`) was minted from the
Linear card and claimed by the healer episode.

## Diagnosis

**The round produced the implementation and got it approved; the artifact
never left the guest VM.** The host worktree
`/home/barceloneta/code/maquinista.maq68` was clean at `6bfc863` (the spawn
base), branch `maq68` had no task commit and was one commit behind
`origin/main`; `git reflog` on the worktree showed only `reset: moving to
HEAD`. The implementor's result row nevertheless described the exact landed
feature ("compare worktree origin owner/repo with PR repo at both enqueue
doors plus claimed-entry re-check; mismatch parks pending_approval with
observation naming both URLs, no re-parenting. Added tests and
arch/pipeline.md docs."), and the reviewer recorded `VERDICT: approve`.

The approve enqueued the owed `open_pr` intent (MAQ-320), which failed six
times with:

```
outbox: open_pr failed after 6 attempts: delivery check for
d750f188-9c2c-4644-81ef-27dffd5137b0: nothing delivered — 0 commits ahead of
origin/main (branch "maq68")
```

On the sixth failure `failIntent` parked the task
`ready_to_merge → pending_approval` — exactly the state the doctor carded.
The missing artifact is the end-of-turn commit/push: the guest implementor's
edits existed only in its guest filesystem, not in a host-visible commit or
remote branch.

The guest VM is gone, but its host-retained transcript survives at
`/home/barceloneta/sandbox-run/implementor-d750f188-9c2c-4644-81ef-27dffd5137b0/transcript/`.
It records every `edit`/`write` tool call that produced the approved tree:
five edits to `internal/pipeline/merge.go`, one new test file with two
follow-up edits, and two `arch/pipeline.md` edits. The edits were replayed
onto a fresh `maq68` from the spawn base with unique-match assertions; no
content was invented.

## Resolution

The card's re-open arm, taken to its intended end — the round continues by
landing the artifact it already earned (all typed verbs, no manual state
writes):

1. Replayed the implementor's transcript edits onto `maq68`
   (`/tmp/replay_maq68.py`, matching each old text exactly once), producing
   the same three files the result row describes:
   `internal/pipeline/merge.go`, `internal/pipeline/merge_repo_guard_test.go`,
   `arch/pipeline.md`.
2. Ran `gofmt -l` (empty), `go build ./...`, `go vet ./internal/pipeline/...`,
   the new guard tests (`-v`, all PASS, including the DB-backed enqueue and
   approve doors), and the full `internal/pipeline` suite
   (`ok … 75.788s`).
3. Committed as `99acdb6` (`[MAQ-68] Merge-leg repo mismatch guard: worktree
   origin vs PR repo`) and merged current `origin/main` (`381f10e`), reran
   build + guard tests green.
4. Pushed `maq68`, opened **PR #176** with title case, the `[MAQ-68]`
   identifier, and the required `## What?` / `## Why?` body, then recorded it
   with the typed verb:
   `maquinista tasks set-pr --id d750f188… --url …/pull/176` → task
   `review | pr_url | pr_state=open`. `maquinista tasks release` found no live
   row (already released), so nothing can wedge the reviewer spawn on
   `uq_agents_task_live`.

The doctor card's auto-resolution arm ("`pr_url` lands") is now true; the
next sweep closes row 560. The dispatch pass spawns a reviewer for `review`
tasks with a worktree, so the round resumes with the artifact in place.

## Why the class fix is not here

The card forbids auto-repair ("the fix leg is the merger-phase state
transition, P-01; this card's whole job is to make the silent skip loud").
The open_pr attempt cap and the pending_approval park already behaved as
designed (`failIntent`). What this heal adds is the specific artifact, not a
stall-watching leg that would collide with P-01's ownership — same precedent
as `heal-maq328-stalled-maq325` and `heal-maq330-stalled-maq303`.

## arch/ impact

The MAQ-68 PR itself updates `arch/pipeline.md` (enqueue pass, approve door,
and claimed-entry re-check for the R-05 guard). This heal dossier adds no
further structural change.
