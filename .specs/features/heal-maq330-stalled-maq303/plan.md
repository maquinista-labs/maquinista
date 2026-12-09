# Heal MAQ-330 — stalled pending_approval MAQ-303 (approved work, unpushed branch, no PR, no live agent)

## Finding

Doctor card MAQ-330 (`operator_cards` row 294, kind `doctor_stalled_no_artifact`,
filed 15:39+ CET 09/12 by the state-vs-artifact sweep, MAQ-321): pipeline task
367d7a8c (`[MAQ-303] Guest-to-host completion channel via vsock + ADR-0008
amendment (ADR-0021 unblock 2)`) sat `pending_approval` with `pr_url` NULL and
no live `agents` row — a state that expects a PR artifact nothing alive is
producing (internal/doctor/tasksweep.go `detectStalledSQL`). The heal task
(fff09e9f, this task) was minted from the Linear card and claimed by
`healer-fff09e9f` (this episode).

## Diagnosis

**The artifact failure — the round's work was committed, reviewed and
approved, but the branch never left the worktree.** Implementor r3 recorded
its result at 15:05:38 ("MAQ-303 landed: … one guarded done transition, two
transports …", checks.md C3) and committed the whole feature as 8e62c4a on
branch `maq303` (24 files, +2375/−54 — protocol, completion handler,
`guest_open_pr` outbox kind, ADR amendments, box proof; C3). Reviewer r1
issued `VERDICT: approve` at 15:38:16 after one first-token stall interrupt.
The approve enqueued the owed `open_pr` intent (MAQ-320), and the drainer
failed it six times in ~67 s: `gh pr create --head maq303: exit status 1` —
because **branch `maq303` had never been pushed** (`git rev-parse
origin/maq303` → unknown revision; `git status -sb` → `ahead 1, behind 4`
against origin/main; checks.md C1). `PRCreate` (internal/gh/runner.go)
assumes the head branch exists on the remote; adoption (`PRExistsForHead`,
`PROpenForKey`) only looks at existing PRs — no leg in the open_pr path
pushes. On the 6th failure (> `MaxAttempts` 5) `failIntent` parked the task
`ready_to_merge → pending_approval` with the escape verdict (15:39:23, C1)
— the state the card found.

**Structural note (pre-existing gap, not this card's repair):** the
pre-PR push belongs to no leg — the merger's lease-push (merge drain)
runs only after a PR exists. MAQ-320's merger leg closed the
"ready_to_merge with no PR" hole for PR-less-but-pushed branches; the
never-pushed branch falls through the drainer's six attempts into the
park. With MAQ-302's git relay on `main` a VM implementor can now push
itself, but tmux-native implementors have no push contract either. This
is the same ownership lane the card names: card/notify only — the fix
leg is the merger-phase transition ticket (P-01).

## Resolution

The card's re-open arm, taken to its intended end — the round continues by
landing the artifact it already earned:

1. Merged `origin/main` into `maq303` (32b92b0 at the time) and resolved the
   real conflicts: `internal/pipeline/outbox.go` (HEAD's `body` override for
   the guest envelope vs main's `key` adoption — the union signature
   `openPRForTask(..., title, key, body)`, both call sites carry the key) and
   `outbox_test.go` (both additive test sets kept), plus the two arch docs.
   Second merge mid-heal when `main` moved again (a7d0d64 — MAQ-325's
   state-aware SetPRUrl, the other heal's fix, landed as PR #117 during this
   episode); the queue's own merge-up later folded `main` in remotely
   (d5a874a, 16:37:01 observation), and the worktree was aligned to it
   (`git reset --hard origin/maq303` — the local merge commits' trees are
   strict subsets of the remote's; C7).
2. Re-ran the proofs on the merged tree: `go build ./…`, `go vet ./…`, the
   full `internal/pipeline` suite (481 s ok, both test sets running),
   `internal/tools/tasks`, `internal/db`, `internal/completion`,
   `internal/sandbox/...`, and the remaining 49 packages — 0 FAIL (C5).
3. Pushed `maq303`, opened PR #122 (title carries `[MAQ-303]`, body in the
   What?/Why? template, C2), and recorded it with the typed verb
   `maquinista tasks set-pr` — the task left `pending_approval` → `review`
   with `pr_url` stamped (C2). The doctor card auto-resolved on the sweep's
   next tick (`doctor:healed`, 16:24:46, C4). `maquinista tasks release`
   retired one stale implementor row so nothing wedges a reviewer spawn on
   `uq_agents_task_live`.
4. The machine then ran the round on its own: fresh reviewer (three
   first-token stall interrupts, re-driven in place) approved at 16:29:28 →
   `ready_to_merge` → PR #122 adopted → merge queue entry 278 → **test gate
   red at 16:46:43** → task `changes_requested` (C7). The gate red was
   environmental, caused by this heal's own operator: my cleanup
   `rm -rf /tmp/maquinista-gateclone-*` at ~16:36 deleted the gate's LIVE
   clone (`gateclone-782702090`, materialized ~16:30) mid-run — every
   remaining package died with `chdir …/tree: no such file or directory`
   (C7). Lesson recorded: gateclone dirs are live gates' trees; the
   `owner.pid` marker (MAQ-275) is how you tell a neighbor from an orphan —
   never glob-delete them while a gate may run.
5. The gate-failure recovery exposed **a second wedge, documented here but
   not repaired (C8)**: `parkGateFailure` promises "status → changes_requested
   spawns a fresh fixer", but `fixerCandidatesSQL` INNER-JOINs on the task's
   newest verdict being `VERDICT: request_changes` — after a gate failure the
   newest verdict is `approve`, so no fixer can ever be minted; the doctor's
   stalled sweep watches only `review`/`pending_approval`; a
   `changes_requested` task WITH a `pr_url` is therefore watched by no leg at
   all (the MAQ-54 superseded-episode shape, unhandled on the gate path).
   Recovered with the repo's own typed safety-net verb
   `maquinista tasks mark-review` — the task re-entered `review` and the
   dispatch pass minted reviewer `-r4` (running as of this writing, C6/C8).

## Remediation decision

**This branch ships evidence, not the class fix.** The card forbids
auto-repair ("the fix leg is the merger-phase state transition, P-01; this
card's whole job is to make the silent skip loud") — same precedent as
`heal-maq328-stalled-maq325`, which declined to re-implement an owned leg.
Two class defects are named for follow-up tickets:

1. **Push-before-create gap**: the open_pr leg (and `PRCreate`) assume a
   pushed head branch; no leg pushes, so a never-pushed branch burns the
   attempt cap and parks needs-human. Smallest fix: push the resolved
   branch before create in `openPRForTask` (or a push contract in the
   done path).
2. **Gate-failure fixer wedge**: `parkGateFailure`'s changes_requested arm
   cannot spawn its fixer when the newest verdict is `approve`
   (`fixerCandidatesSQL` verdict JOIN); the doctor sweep should card
   unwatched `changes_requested` tasks (or the arm should write a
   synthetic request_changes verdict / route through the MAQ-54 ready
   requeue).

What this PR carries instead is this dossier (`plan.md` + `checks.md` with
command-exit proofs), so the review pipeline validates the heal.

A route note for the next healer: the heal target's own PR (#122) carries
the stalled round's work; this dossier's PR exists so the heal task itself
completes through the PR route (`set-pr` + done), not the re-card-bait
zero-diff done path (see `heal-maq328-stalled-maq325/plan.md`).

## Update — merge-time (09/12 ~17:00 CET)

Reviewer `-r4` is live on the re-opened round; the gate re-runs on a quiet
box (the false red's causes — my killed 900 s suite run's orphan clone and
the deleted live clone — are gone). If the reviewer objects to landing
another role's approved work: the objection rides the PR comment and
re-dispatches the work — the same sanctioned mechanism this heal used.
