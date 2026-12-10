# Heal MAQ-334 — stalled review MAQ-333 (PR opened, pr_url never stamped, no live agent at sweep time)

## Finding

Doctor card MAQ-334 (`operator_cards` row 328, kind `doctor_stalled_no_artifact`,
filed ~09:38 CET 10/12 by the state-vs-artifact sweep, MAQ-321): pipeline task
0c9785e4 (`[MAQ-333] Approvals topic card is dead code: EventRouter never wired
+ SOS text advertises bare approve`) sat `review` with `pr_url` NULL and no live
`agents` row — a state that expects a PR artifact nothing alive is producing
(internal/doctor/tasksweep.go `detectStalledSQL`). The heal task (caa69513, this
task) was minted from the Linear card and claimed by
`healer-caa69513` (froze on first-token, auto-retired; this episode is
`healer-caa69513-r2`, attempt 2/3).

## Diagnosis

**The artifact existed — only its DB stamp was missing.** Unlike
`heal-maq328-stalled-maq325` (work never committed) and
`heal-maq330-stalled-maq303` (branch never pushed), everything the PR needs was
already on GitHub: implementor r1 landed commit 9148444 on branch `maq333`
(pushed, in sync with origin), opened **PR #128** (OPEN, head `maq333`, title
carries `[MAQ-333]`, body in the What?/Why? template — checks.md C1/C3), and
posted its RESULT at 09:22:14 ("MAQ-333 done — PR #128 …"). Then its agent row
died at **09:22:19 — five seconds after the result** — without running the
typed `maquinista tasks set-pr` verb. `tasks.pr_url` stayed NULL while the
status flip to `review` landed, producing exactly the sweep's premise:
review-with-no-artifact (checks.md C4).

**The amplifier was the same first-token stall class, already owned.**
Reviewers r1 (09:24), r2 (09:32→09:42), r3 (09:44) all froze before a first
token; the freeze watchdog auto-retired each and respawned in-round
(`operator_cards` 326/330, `watchdog:retired`). The sweep carded the task at
~09:38 during one of the resulting no-live-row windows. By the time this heal
diagnosed (09:52), the watchdog had already retired r3 and minted **r4**
(09:52:51) — so the maq328/maq330-style `tasks release` step was deliberately
**skipped**: releasing would have retired a fresh, live reviewer row mid-round.
The r4 spawn proves the round's own liveness machinery was never broken; only
the stamp was missing.

**A resolved-≠-fixed replay (maq328's subtlety, confirmed):** card 328 flipped
`doctor:healed` at 09:46:01 — the sweep's "a live agent picks it up" arm fired
on r3's brief live row — while the actual premise (`pr_url` NULL) persisted.
What truly closes the premise is the `pr_url` this heal stamped (checks.md
C5/C6).

## Resolution

The missing transition, applied via its own typed verb — no hand state writes:

1. Verified the artifact end-to-end before stamping: PR #128 OPEN with head
   `maq333` @ 9148444, branch in sync with origin (checks.md C1/C3), and the
   implementor's RESULT context row claiming that exact PR.
2. `maquinista tasks set-pr --id 0c9785e4-… --url
   https://github.com/maquinista-labs/maquinista/pull/128` → exit 0; task row
   now `review | pr_url=#128 | pr_state=open` (checks.md C5). This is the
   exact verb the implementor died before running — the guarded SetPRUrl
   transition (MAQ-22/MAQ-325 semantics) announced the PR-opened note once.
3. **No `tasks release`**: reviewer r4 was live (spawned 09:52:51) and is the
   round's legitimate worker; `Release` retires every non-dead row for the
   task and would have wedged a healthy round. The stale-row wedge the
   precedents cleared simply did not exist here (checks.md C4/C7).
4. Card 328's premise is closed at the source: `pr_url` landed and the task's
   newest state is review-with-artifact, which `detectStalledSQL` does not
   match (its PR-less exception covers MarkReview-parked non-pipeline tasks
   only; this task is pipeline, now with a URL — checks.md C6).

## Remediation decision

**This branch ships evidence, not the class fix** — same precedent as
`heal-maq328` and `heal-maq330`: the card forbids auto-repair ("the fix leg is
the merger-phase state transition, P-01; this card's whole job is to make the
silent skip loud"), and the fixer-dies-after-result wedge has an owner forming
on `main` (`052_pr_url_sync_drain.sql` landed mid-heal; the first-token
amplifier is owned by `internal/sidecar/firsttoken.go`). Two class observations
for follow-up tickets:

1. **Result-then-death without set-pr**: an implementor that posts its RESULT
   and dies before `set-pr` leaves review-without-artifact. A dispatch-pass
   guard (outbox RESULT on a review task with `pr_url` NULL → stamp from the
   RESULT's PR link, or heal-prompt) would close it; not implemented here.
2. **Sweep timing vs watchdog windows**: the sweep cards during the seconds-wide
   no-live-row gap between watchdog retire and in-round respawn (r3's gap
   produced this card; r4's spawn 10 min later would have resolved it anyway).
   Harmless given auto-resolution arms, but a sweep-side grace window would
   cut card noise.

What this PR carries instead is this dossier (`plan.md` + `checks.md` with
command-exit proofs), so the review pipeline validates the heal — the
completion route of both precedents (PR route, never the zero-diff
`maquinista-done` path, which is re-card bait).

## Route note for the next healer

The healed task's own PR (#128) carries the stalled round's work and is now
correctly stamped; reviewer r4 continues the round on its own. This dossier's
PR exists so the heal task itself completes through the PR route (`set-pr` +
`release`), not the re-card-bait zero-diff done path.
