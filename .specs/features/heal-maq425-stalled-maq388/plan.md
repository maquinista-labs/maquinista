# Heal MAQ-425 — stalled pending_approval MAQ-388 (branch artifact existed; PR #221 opened)

## Finding

Doctor card MAQ-425 (`operator_cards` row 622, kind
`doctor_stalled_no_artifact`, filed 2026-12-18 21:06 CET by the
state-vs-artifact sweep, MAQ-321): pipeline task
`57fe056f-e764-407e-8e21-079183d286b0`
(`[MAQ-388] A2A loop guard (F-3/S-2a): per-pair consecutive-message cap,
default 12, behind flag`) sat `pending_approval` with `pr_url` NULL and no
live `agents` row. Worktree:
`/home/barceloneta/code/maquinista.maq388`.

## Diagnosis

**The work was on the remote branch; the task had no PR because the
pre-review vet gate rejected the same tree three times.** `origin/maq388`
carried two task commits past the spawn base (`432f7df`, `43c4276`) — the
loop guard itself and the reply-reset/system-event hardening — while the
host worktree was clean at the stale spawn base `73ad6aa`.

The vet failure was deterministic and tiny:

```
internal/a2a/a2a_test.go:145:21: suspect or: cfg.Max != DefaultLoopMax || cfg.Max != 12
```

The default-config assertion compared `cfg.Max` to both the constant and its
literal in one `||`. `go vet` correctly treats that as a suspect condition
(the second comparison is redundant), so the pre-review gate never reached a
reviewer. Three failures parked the task `pending_approval`; the doctor then
filed this card because `pr_url` never materialized.

## Resolution

1. Fetched and reset the target worktree to `origin/maq388`
   (`43c4276`), then changed the assertion to the unambiguous default check:
   `if !cfg.Enabled || cfg.Max != 12`.
2. Verified locally at the fixed tree:
   `go vet ./...` is clean and
   `go test ./internal/a2a ./internal/relay ./internal/gateway` passes all
   three packages.
3. Committed `4a95789` and pushed `maq388`; opened **PR #221** (title case,
   `## What?` / `## Why?` body citing MAQ-388).
4. Recorded it with the typed verb `maquinista tasks set-pr`. The first
   gate attempt met a transient GitHub 503 (`git fetch origin`), which the
   pre-review gate correctly classified as infrastructure and parked again.
   After a successful manual `git fetch`, `maquinista tasks mark-review`
   re-opened the retry; the gate then passed on the pushed SHA
   `4a957890b017ea2ea73a80f9fbca56fb3ef0b86f` (build+vet 5.064s).
5. The target task now sits `review` with `pr_url=.../pull/221`,
   `pr_state=open`, and no live agent blocking the reviewer spawn. The
   doctor card's premise (`pending_approval` + `pr_url` NULL) no longer
   holds, so the sweep's auto-resolution arm can close row 622.

Review budget was never spent (`review_rounds=0`); no counter reset was
needed. All state transitions used typed verbs (`tasks set-pr`,
`tasks mark-review`) and `gh`/`git`; no SQL writes touched task state.

## Why the class fix is not here

The card explicitly says the doctor must not auto-repair this class: the
outbox drainer owns artifact-less redispatch, and the card exists to make
the silent stall loud. This heal restores the specific artifact and leaves
the state machine to its existing owners.

## arch/ impact

None. The target PR adds the A2A loop guard and its tests; no tables,
daemon topology, or data-flow changes beyond the documented messaging
behavior.
