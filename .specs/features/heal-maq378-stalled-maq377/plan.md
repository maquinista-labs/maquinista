# Heal MAQ-378 — stalled pending_approval MAQ-377 (dashboard UI v2 plan recovered as PR #208)

## Finding

Doctor card MAQ-378 (`operator_cards` row 589, kind
`doctor_stalled_no_artifact`, filed 2026-12-17 00:40:14 CET by the
state-vs-artifact sweep, MAQ-321): pipeline task
`3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca`
(`[MAQ-377] Dashboard UI v2: written plan + mockup board ...`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. The latest
freeze class was `unclassified` — no freeze observation had been recorded —
and the task had been parked since 00:21:44 CET. Worktree:
`/home/barceloneta/code/maquinista.maq377`.

## Diagnosis

The implementor round did the work in the guest, but none of it landed on
the host. The host worktree was clean at `c97fc33` (the spawn base, one
commit behind `origin/main` `58a25e9`), branch `maq377` had **zero commits
ahead of `origin/main`**, and there was no `origin/maq377` ref. The
pre-review gate failed exactly there:

```
resolve branch tip: rev-parse origin/maq377:
  git rev-parse refs/remotes/origin/maq377: exit status 128
```

The retained guest transcript
(`/home/barceloneta/sandbox-run/implementor-3f2bd4be-c1ac-4c9b-89e0-a8b3b3cba3ca/transcript/`)
contains the complete `write`/`edit` mutation sequence for the two design
files and the README link. The round reported success at 00:21:36 and never
committed or pushed; the park verdict at 00:21:44 was a pre-review
infrastructure failure, not a code rejection. So the artifact existed only
as guest tool calls, not as a host commit. The implementor `agents` row is
`dead`; no live agent owns the task.

## Resolution

Taken through the card's re-open arm to the intended artifact (typed verbs
only; no SQL writes to `tasks`, `agents`, or `merge_queue`):

1. Replayed the guest's successful filesystem mutations onto the clean
   `maq377` worktree in transcript order: `write` of
   `docs/design/dashboard-ui-v2.md` (step 44), `write` of
   `docs/design/dashboard-ui-v2-mockup.html` (step 46), `edit` of
   `maquinista-ui/README.md` (step 48), and `edit`s of the plan document
   (steps 50 and 66). The guest's intermediate python rewrite at step 64
   was superseded by the explicit edit at step 66; the replay uses that
   final edit state and reproduces the guest's own post-run verdict counts:
   Keep 25, Merge 5, Retire 2, Adopt 13, Reject 4.
2. Fast-forwarded `maq377` to current `origin/main` (`58a25e9`).
3. Verified the delivered contract: both files exist, `maquinista-ui/README.md`
   links both, the mockup board has no network references, all 28
   `src/components/dash` files and all 7 pages are named, exactly three
   options are presented, the document ends with 6 decisions, and the diff
   touches no `maquinista-ui/src/**` file.
4. Committed `a8d5e9b` (`[MAQ-377] Dashboard UI v2: written plan + mockup
   board`), pushed branch `maq377`, and opened PR **#208** with title case
   and the required `## What?` / `## Why?` body.
5. Recorded it with `maquinista tasks set-pr` → target task
   `review | pr_url=https://github.com/maquinista-labs/maquinista/pull/208 |
   pr_state=open`; `maquinista tasks mark-review` was an idempotent no-op.
   The pre-review gate then passed on `a8d5e9b` (build+vet 5.1 s), the
   reviewer leg returned `VERDICT: approve` at 00:44:15, and MAQ-377
   advanced to `ready_to_merge`.

The delivered plan inventories every route and component, compares Brisar
mobile shell patterns and Muse/Grok bot affordances with explicit
Keep/Adopt/Reject verdicts, presents exactly three options with costs and
one-way doors, recommends Option C (chat-first console), and ends with six
decisions for Otavio. The mockup board is one self-contained offline HTML
file with labeled A/B/C variants for Run, Fleet and Decisions.

The doctor card's auto-resolution arm (`pr_url` lands / the task leaves
`pending_approval`) is now true. Card 589 remains open only until the next
sweep observes the healed pair.

## Why the class fix is not here

The card explicitly forbids auto-repair: "Doctor must NOT auto-repair this —
the outbox drainer re-dispatches it when the branch carries no artifact
(MAQ-367); this card's whole job is to make the silent skip loud." The
doctor did not add a competing stall-watching leg. This heal restores the
specific artifact; the completion/landing path that left the guest work
uncommitted is the same class already owned by the drainer/merger-phase
transitions.

## arch/ impact

None. PR #208 is docs-only (`docs/design/*` plus a README link): a written
design plan and a static mockup board. No routes, tables, daemons, data
flows or runtime behavior change.
