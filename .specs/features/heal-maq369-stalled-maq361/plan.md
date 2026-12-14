# Heal MAQ-369 — stalled pending_approval MAQ-361 (approved guest work recovered and landed as PR #181)

## Finding

Doctor card MAQ-369 (kind `doctor_stalled_no_artifact`, task subject
`437a4a17-3ed3-4657-a74c-75cbbdf9bb26`): pipeline task
`53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434` (`[MAQ-361] Stall de primeiro
token não é veredito: redespachar a rodada em leg novo`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. Last freeze
class: `first_token_stall`.

## Diagnosis

**The round was reviewed and approved; the approved tree never left the
guest.** The MAQ-361 journal shows the complete chain:

1. implementor r1 produced a result, then a reviewer wrote
   `VERDICT: needs_human` for that first attempt;
2. implementor r2 (`implementor-53f1a98f-…-r2`) implemented the actual
   first-token-stall policy against the spawn base `d579689`, wrote its
   result, and ended its turn (`maquinista-done`) without committing or
   pushing — the guest filesystem was the only copy;
3. reviewer r2 asked for changes; a fixer round only handled review-body
   hygiene, and reviewer r3 wrote `VERDICT: approve`;
4. the approval enqueued `open_pr`, which failed six times:
   `outbox: open_pr failed after 6 attempts: … nothing delivered — 0 commits
   ahead of origin/main (branch "maq361")`, parking the task
   `ready_to_merge → pending_approval`.

The host worktree `/home/barceloneta/code/maquinista.maq361` was clean at
the spawn base `d579689`; `git reflog` showed only `reset: moving to HEAD`.
The retained guest transcript
`/home/barceloneta/sandbox-run/implementor-53f1a98f-e1e8-47ca-a4a4-1f5f1f1a7434-r2/transcript/`
held every edit. MAQ-367 (landed while this card was open) is the class fix
for future empty-artifact approvals; it cannot re-create this already-lost
tree, so the card's re-open arm still needs the specific artifact.

## Resolution

The approved round was replayed from its transcript onto a fresh `maq361`
from `d579689`, using unique-match assertions for every edit — no content
was invented. The replay reproduced the work the approved result described:

- `AgentStalledBeforeFirstToken` trusts the sidecar's explicit
  `first_token_stall` observation before the lifetime output watermark, so
  boot/prompt transcript noise cannot misclassify a never-started leg as
  `true_freeze`.
- Reviewer, fixer, and implementor freeze arms share a bounded per-round
  first-token-stall retry budget (`CountStallRetries`). Below the cap the
  same round is re-dispatched; at the cap `StopInfraTx` stops the task as
  `failed` with `metadata.stop_reason=infra` and an explicit no-VERDICT
  note — never `pending_approval` / Needs Human.
- Park fan-out (`ParkVerdictDiagnosis`) and doctor task cards name the
  VERDICT that parked the task, or say explicitly that none landed.
- The board mirror skips infra stops instead of mirroring them into the
  human gate.
- Tests and `arch/pipeline.md` describe the policy.

The transcript replay itself contained a duplicate definition of the three
stall-classifier helpers (the guest tried both a scripted insertion and an
edit for the same block). That would not compile, so the duplicate was
removed before committing — the guest never had a Go toolchain, which is
why its own result records “Go tests not run”.

The branch merged current `origin/main` (including MAQ-367) and the green
gate ran on the merged tree. PR #181 carries the recovered artifact; the
target task is now `review | pr_url=#181 | pr_state=open`, which closes the
doctor card's premise on the next sweep.

This heal task's own PR carries only this dossier (plan + checks).

## Why the class fix is not here

MAQ-367 is already the class-level outbox self-heal. The doctor card remains
card/notify-only; this task's job is the specific lost artifact and the
evidence trail, following `heal-maq359-stalled-maq68`. No new stall-watching
leg is added.
