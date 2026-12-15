# Heal MAQ-373 — stalled pending_approval MAQ-371 (callback-toast cap recovered as PR #190)

## Finding

Doctor card MAQ-373 (`operator_cards` row 580, kind
`doctor_stalled_no_artifact`, filed 2026-12-15 by the state-vs-artifact sweep,
MAQ-321): pipeline task `7366a95d-2195-47da-8080-ab5b514e3137`
(`[MAQ-371] Callback answer toast is uncapped: >200-char errors are rejected
by Telegram and the operator sees nothing`) sat `pending_approval` with
`pr_url` NULL and no live `agents` row. The task had been in that state since
18:53 CET with its newest freeze classified `first_token_stall`.

## Diagnosis

The watchdog's classification was misleading. The last implementor round,
`r105`, did the work and recorded the completion verb in the guest:

- its transcript shows the `edit` to `internal/bot/bot.go` adding the central
  180-rune cap, the new fake-Telegram test file, and the final result;
- its `maquinista-done` invocation reported the capped toast and tests as
  complete;
- the host worktree `/home/barceloneta/code/maquinista.maq371` stayed clean at
  the spawn base (`a575aa1`, later fast-forwarded to `origin/main` `c715926`),
  and branch `maq371` had **zero commits ahead of `origin/main`**.

So the round streamed and finished; the failure was in the completion/landing
path, not in the model. The reviewer approved the then-empty branch, and the
PR-opening leg refused it exactly as designed: `nothing delivered — 0 commits
ahead of origin/main (branch "maq371")`.

The fixer round then compounded the problem: it worked on unrelated MAQ-363
content and pushed commit `aa90e84` to branch `maq363` (PR #187), not to
`maq371`. That is a separate routing defect; this dossier records it but does
not repair it here. The net state was the card's exact shape: a
`pending_approval` task, no PR URL, and nothing alive producing one.

## Resolution

Taken through the card's re-open arm to the intended artifact (typed verbs
only; no SQL writes to `tasks`, `agents`, or `merge_queue`):

1. Fetched `origin/main` and reset the clean `maq371` worktree to
   `c715926`, the current merge base.
2. Reimplemented the accepted MAQ-371 contract on that base (the r105
   transcript and the task acceptance criteria are the source):
   `answerCallback` now caps every toast at 180 runes including the trailing
   `…`, logs the full untruncated text with the callback id on truncation,
   and leaves short toasts byte-identical. No call site carries its own cap.
3. Added `internal/bot/callback_test.go` with a fake Telegram API: a
   600-rune input produces exactly one `answerCallbackQuery` request whose
   `text` is ≤180 runes/≤200 chars with the ellipsis, and the full input is
   present in the journal log; `Approved`, `Rejected`, and the revise toast
   are unchanged.
4. Ran the touched Go suite: `go test ./internal/bot/...` and
   `go vet ./internal/bot/...` → green.
5. Committed as `1a00077` (`[MAQ-371] Cap callback answer toasts at 180
   runes`), pushed branch `maq371`, opened PR **#190** with title case and
   the required `## What?` / `## Why?` body, then recorded it with
   `maquinista tasks set-pr` → task `review | pr_url | pr_state=open`.
   `maquinista tasks release` reported no live implementor row and
   `tasks mark-review` confirmed the artifact state.

The doctor card's auto-resolution arm (`pr_url` lands / task leaves
`pending_approval`) is now true. The card remains open only until the next
doctor sweep observes the healed pair.

## Why the class fix is not here

The card explicitly forbids auto-repair: "the fix leg is the merger-phase
state transition (P-01); this card's whole job is to make the silent skip
loud." The doctor did not invent a competing stall-watching leg. This heal
restores the specific artifact; the broader class — a guest completion verb
whose working tree never lands as a commit, followed by a fixer running on
the wrong branch — remains for the merger-phase transition work.

## arch/ impact

No structural change: one bot function gains a guard and one test file is
added. No arch file needs an update.
