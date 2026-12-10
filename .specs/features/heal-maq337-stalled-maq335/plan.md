# Heal MAQ-337 — stalled review MAQ-335 (work pushed, PR never opened, no live agent at sweep time)

## Finding

Doctor card MAQ-337 (`operator_cards` row 335, kind `doctor_stalled_no_artifact`,
filed 16:10:04 CET 10/12 by the state-vs-artifact sweep, MAQ-321): pipeline task
059029e4 (`[MAQ-335] Pipeline: retired agent legs leak their Firecracker VM —
retire never tears the microVM down`) sat `review` with `pr_url` NULL and no
live `agents` row. The heal task (7b3565b5, this task) was minted from the
Linear card and claimed by `healer-7b3565b5` (its r1 froze on first-token and
was interrupted/re-driven in place per the 16:12:06 context row; this episode
is attempt 2/3 of the same prompt).

## Diagnosis

**The stall was artifact-incomplete, not liveness-dead — and unlike
`heal-maq334-stalled-maq333`, the PR itself was missing, not just its stamp.**
The round's implementor landed commit 43fa9ea on branch `maq335` (pushed, clean
tree, `HEAD == origin/maq335`), posted its full completion RESULT at
15:19:58 ("Committed 43fa9ea on maq335, pushed"), and its agent row died at
~15:20 — before running `gh pr create`. `gh pr list --head maq335` returned
`[]`: there was nothing on GitHub to stamp. So the maq334-style fix (typed
`set-pr` on an existing PR) had nothing to point at; the missing transition
here was the PR-open itself.

**Why a missing PR matters even with a live reviewer:** the merge enqueue pass
selects `ready_to_merge AND pr_url IS NOT NULL` (internal/pipeline/merge.go),
and the MAQ-318 belt for ready-to-merge-without-PR only *alerts* (⏳), it does
not open one. Had the round run to an approve verdict, the task would have
landed `ready_to_merge` with `pr_url` NULL and stalled a second time — the
exact silent skip this card family exists to make loud.

**Liveness had already self-healed by diagnosis time.** Reviewer r1 (spawned
15:20:08, ten seconds after the task hit review) froze before a first token;
the freeze watchdog retired it at 15:50:38 and announced "fresh reviewer
respawns in-round". The sweep carded the task at 16:10:04 — inside the
resulting no-live-row window — and reviewer r2 went live at 16:10:25, twenty
seconds after the heal task was claimed. The round's own machinery was never
broken; only the artifact was missing.

## Resolution

The missing artifact, completed without touching any state machine by hand:

1. Verified the landed work before completing it: `maq335` clean and in sync
   with origin (43fa9ea), diff vs main 10 files +645/−10, touched-package
   tests green (`go test ./internal/sandbox/... ./cmd/maquinista/...`, checks.md C6).
2. Opened **PR #131** from the pushed branch (`[MAQ-335] …` title in title
   case, `## What?` / `## Why?` body per the PR template, provenance note
   crediting the dead implementor's commit — checks.md C5).
3. `maquinista tasks set-pr --id 059029e4-… --url …/pull/131` → exit 0; task
   row now `review | pr_url=#131 | pr_state=open` (checks.md C5). This is the
   guarded SetPRUrl transition (MAQ-22/MAQ-325 semantics) — the exact verb
   pair the implementor died before running.
4. Card 335 resolved itself at 16:15:05 — the card's stated auto-resolution
   arm ("pr_url lands") fired on the stamp, closing the premise at the source
   (checks.md C7).
5. **No `tasks release` on 059029e4**: reviewer r2 was live mid-round and
   `Release` retires every non-dead row for the task — the maq334 subtlety
   again (checks.md C8).

## Remediation decision

**This branch ships evidence, not the class fix** — same precedent as
`heal-maq328` / `heal-maq330` / `heal-maq334`. The card explicitly forbids
auto-repair ("the fix leg is the merger-phase state transition, P-01; this
card's whole job is to make the silent skip loud"), and the underlying classes
have owners forming: the result-then-death wedge has `052_pr_url_sync_drain.sql`
on main, and the first-token amplifier is owned by
`internal/sidecar/firsttoken.go`. Class observations filed for follow-up:

1. **Implementor dies between push and `gh pr create`** (new variant of the
   maq334 result-then-death class): leaves `review` with NO PR at all, which
   `set-pr`-style drains cannot repair — there is no URL to stamp. A
   dispatch-pass guard could open the PR from the pushed branch when a review
   task's `pr_url` is NULL and its branch is ahead of main with a clean tree,
   or at minimum heal-prompt with the branch name. Not implemented here.
2. **Watchdog retire→respawn gap is not seconds-wide** (strengthens maq334's
   observation #2): r1 retired 15:50:38, r2 spawned 16:10:25 — a 20-minute
   no-live-row window (outbox-idle self-heal cadence), easily long enough for
   the sweep to card a task whose round is merely between legs. Harmless given
   the auto-resolution arms, but it is the third card of this family filed
   into a transient window (328, 334, 337); a sweep-side grace window or a
   faster respawn re-drive would cut the noise at the source.
3. **`TestEnsureAgent_Concurrency_UniqueLive` flakes under box load** (hit by
   this heal's own proof run, checks.md C9): `mintAgentID` runs outside the
   insert transaction, so two concurrent `EnsureAgent` callers can mint the
   SAME id before either row exists; the loser violates `agents_pkey`
   (23505), which the error handler does not map to the
   `ErrAgentAlreadyLive` sentinel (it only matches `uq_agents_task_live`),
   so the test's `want 1 and 1` sees an unexpected error. Isolation proof:
   `-count=3` green at this commit. Fix sketch for a dedicated ticket: on a
   pkey-duplicate insert error, take the same `lookupLiveAgent` fallback as
   the unique-live arm (or mint+insert inside one transaction with a retry).

What this PR carries instead is this dossier (`plan.md` + `checks.md` with
command-exit proofs), so the review pipeline validates the heal — the
completion route of all three precedents (PR route via `set-pr`, never the
zero-diff `maquinista-done` path, which is re-card bait).

## Route note for the next healer / reviewer

The healed task's round (059029e4) now has its artifact: PR #131 carries the
stalled work, `pr_url`/`pr_state` are stamped, and live reviewer r2 continues
the round on its own — its verdict now lands in a mergeable state. This
dossier's PR exists so the heal task itself (7b3565b5 / MAQ-337) completes
through the PR route (`set-pr` + `release` + done verb).

## Proof note for this PR's reviewer (added post-flake)

This heal's first done-verb proof run failed on the C9 flake (single test,
load-sensitive, markdown-only branch). Re-dispatch is the sanctioned
transition: the next implementor leg should find this PR open + stamped and
only needs to re-run the done verb — no new PR, no re-diagnosis. When
reviewing, if the full suite trips `TestEnsureAgent_Concurrency_UniqueLive`,
re-run that package in isolation (`go test ./internal/orchestrator/ -run
TestEnsureAgent_Concurrency_UniqueLive -count=3`) — green isolation runs at
this commit are the acceptance signal; the race itself is observation #3
above, owned separately.
