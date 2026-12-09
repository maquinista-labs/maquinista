# Heal MAQ-328 — stalled pending_approval MAQ-325 (approved work, no PR, no live agent)

## Finding

Doctor card MAQ-328 (`operator_cards` row 288, kind `doctor_stalled_no_artifact`,
opened 13:33:14 CET 09/12 by the state-vs-artifact sweep, MAQ-321): pipeline
task 458d7d3a (`[MAQ-325] SetPRUrl re-flips ready_to_merge back to review —
make the transition state-aware`) sat `pending_approval` with `pr_url` NULL
and no live `agents` row — a state that expects a PR artifact nothing alive
is producing (internal/doctor/tasksweep.go `detectStalledSQL`). The heal task
(f3a1fa63, this task) was minted from the Linear card and claimed 13:50:46 by
`healer-f3a1fa63` (this episode).

## Diagnosis

Two stacked failures, neither of which the card's own framing names:

1. **The artifact failure — the round's work was done and approved, but never
   committed.** Implementor r3 recorded its result at 08/12 20:16:33
   ("SetPRUrl is state-aware … full go test ./… green, arch/pipeline.md
   synced") and reviewer r4 issued `VERDICT: approve` at 20:48:55 (checks.md
   C3). Yet branch `maq325` had ZERO commits for the task: the whole fix sat
   as four uncommitted modified files in the worktree
   (`arch/pipeline.md`, `cmd/maquinista/cmd_tasks.go`,
   `internal/tools/tasks/tasks.go`, `internal/tools/tasks/tasks_test.go`;
   checks.md C5). When the approve landed, the owed `open_pr` side effect
   (MAQ-320) had nothing to open — no pushed branch, no diff — and the task
   ended the night in `pending_approval`. The end-of-turn commit leg of the
   round is the missing artifact the sweep carded; the card is factually
   right ("a pr_url never materializes on its own") and silent on why: the
   PR's ingredients existed only as a dirty working tree.
2. **The stall amplifier — four sanctioned re-spawns froze on first-token
   hangs.** The card's re-open arm was exercised twice and produced zero
   output both times: implementors r4/r5 (12:23/12:33) watchdog-froze —
   "no outbox activity for 30m0s past the 10m0s spawn grace", parking
   needs-human at 12:43 — the 13:15:31 cli requeue ("sanctioned
   pending_approval escape, manual-ops") spawned r6, frozen again by 13:25
   (checks.md C4); r7 (13:59) died the same way. The class was live during
   this very heal — my own pane needed its first-token stall interrupt
   (13:52:47 observation row, checks.md C8) — and got its deterministic fix
   on `main` mid-episode (`internal/sidecar/firsttoken.go`, C8). So
   "re-open the round" kept re-entering a freezer; the round needed its
   artifact landed, not another respawn.

A subtlety worth recording: the card auto-resolved at 13:59:46
(`doctor:healed`) on r7's brief live pickup — one of the sweep's three
resolution arms ("a live agent picks it up") — while the underlying stall
persisted (r7 produced nothing and died). Resolved ≠ fixed; what actually
closes the premise is the `pr_url` this heal landed (checks.md C1/C2).

## Resolution

The card's re-open arm, taken to its intended end — the round continues by
landing the artifact it already earned (all typed verbs, no manual state
writes, C9):

1. Committed the approved working tree as 62777ce (exactly the four files,
   C5); removed one duplicated `ready_to_merge` setup statement the
   implementor left in the new test before committing.
2. Merged `origin/main` into `maq325` twice as `main` moved during the heal
   (26a3e53, then dc54fd2 — #115 PR-link writeback, #116 tmux session fixes,
   and the firsttoken stall fix among them);
   `git merge-base --is-ancestor origin/main HEAD` exits 0 on the pushed
   head (C7, the ADR-0008 silent-success artifact).
3. Re-ran the proofs on the merged tree: `go build ./…`, `go vet ./…`, the
   `tasks` package, `cmd/maquinista`, and a full `go test ./…` (46 packages
   ok + cmd/maquinista ok; the single FAIL was the linker hitting the 2.7G
   `/tmp` partition, not a test — C7).
4. Pushed `maq325`, opened PR #117 (title carries `[MAQ-325]`, body in the
   What?/Why? template, C6), and recorded it with the typed verb
   `maquinista tasks set-pr --id 458d7d3a …` — the task left
   `pending_approval` → `review` with `pr_url` stamped (C2). The dispatch
   pass spawns a fresh reviewer for `review` tasks with a worktree, which is
   the card's "re-open the round" outcome, now with the artifact in place.
5. `maquinista tasks release 458d7d3a` (idempotent; retired the stale
   non-dead rows so nothing wedges the reviewer spawn on
   `uq_agents_task_live`).

## Remediation decision

**This branch ships evidence, not the class fix.** The card forbids
auto-repair ("the fix leg is the merger-phase state transition, P-01; this
card's whole job is to make the silent skip loud") — implementing a
stall-watching leg here would collide with P-01's ownership exactly the way
the `heal-maq280-storm-gen1` precedent declined to re-implement PR #90. The
first-token amplifier is likewise already owned on `main`
(`internal/sidecar/firsttoken.go`). What this PR carries instead is this
dossier (`plan.md` + `checks.md` with command-exit proofs), so the review
pipeline validates the heal — the completion route of the MAQ-280 precedent.

A route note for the next healer reading this: the zero-diff
`maquinista-done` path is re-card bait for heal tasks — a PR-less park in
`review` re-matches `detectStalledSQL` (the ticket-mapping filter only
excludes tasks without `ticket_issue_id`), and a worktree-mode done would
enqueue a merge of a no-diff branch. The PR route (`set-pr` on a real
evidence PR) is the designed PR-less-exception-free completion; this spec
exists so that PR has a diff.

## Update — merge-time (09/12 ~14:40 CET)

None yet; the review round on PR #117 (task 458d7d3a) and on this dossier's
PR proceed on their own pipelines. If the reviewer objects to landing
another role's approved work: the objection rides the PR comment and
re-dispatches the work — the same sanctioned mechanism this heal used, and
the reason the round is resumable at all.
