# Heal MAQ-345 — stalled pending_approval MAQ-343 (work existed only in the dead guest; recovered and landed as PR #141)

## Finding

Doctor card MAQ-345 (`operator_cards` row 467, kind
`doctor_stalled_no_artifact`, filed 10:48:27 CET 11/12 by the state-vs-artifact
sweep, MAQ-321): pipeline task `b2771314-93a1-4828-a456-1ce73780190f`
(`[MAQ-343] [pipeline] Freeze watchdog cannot tell a never-started guest from a
thinking leg: 30 min idle + respawn cap 3 parks the task needs-human with zero
work`) sat `pending_approval` with `pr_url` NULL and no live `agents` row. The
heal task (this task, `d3fc8853…`) was minted from the Linear card and claimed
by `healer-d3fc8853…`.

## Diagnosis

**The round did produce work — twice — but neither commit ever left the VM.**
The host worktree `/home/barceloneta/code/maquinista.maq343` was clean at
`7a5d62b` (= origin/main at spawn), branch `maq343` had never been pushed, and
`gh pr list --head maq343` was empty. The objects named by the agents' result
rows (`f6cc472` implementation, `e98fb92` relay alias) do not exist on the
host or on `origin`.

The chain, in order:

1. **Implementor r2** did the MAQ-343 implementation and committed it locally
   (`f6cc472`), but `git push` hit the git relay's credential-name mismatch:
   `.env` defines `MAQUINISTA_EGRESS_CRED_GH`, the relay resolves
   `MAQUINISTA_EGRESS_CRED_GITHUB` → `502 host credential unavailable`. Its own
   result row records the blocked push.
2. **Reviewer round 1** reviewed an empty tree and requested changes ("branch
   carries no implementation commit").
3. **Fixer** had no access to `f6cc472` either (the VM stage was the base
   commit), so it fixed the delivery blocker it could see — an `EnvCredentialSource`
   alias from `gh` to `github` — and committed `e98fb92` (4 files). The same
   credential gap refused its push too.
4. **Reviewer round 2** approved a stage-in base commit (`587517d`) whose tree
   was main, not the implementation; `outbox: open_pr` then failed six times
   with `gh pr create --head maq343` exit 1 (no such remote branch). The task
   parked `pending_approval` at 10:32:15.

The commits were not recoverable from the destroyed guest `disk.img`, but the
guest transcripts are retained host-side under `/home/barceloneta/sandbox-run/`:
`implementor-b2771314…-r2/transcript/*.jsonl` carries every edit that produced
`f6cc472`, and `fixer-b2771314…/transcript/*.jsonl` carries every edit that
produced `e98fb92`.

## Resolution

The card's human action is "re-open the round … or close"; the machine action
that does not lose work is to restore the artifact the round already built.
The lost edits were replayed from the transcripts onto a fresh `maq343` from
`origin/main`:

1. Replayed both transcripts' `edit`/`write` tool calls (45 tool calls, all
   matched uniquely; the one failed pipeline edit was followed by the
   implementor's successful retry, so only the retry was applied).
2. Ran `gofmt`, `go build ./...`, and the touched suites:
   `go test ./internal/egress ./internal/sandbox/gitrelay ./internal/pipeline
   ./internal/taskscheduler ./internal/doctor -count=1` — all PASS.
   Two existing circuit-breaker tests (`TestWatchdog_RespawnCapParks`,
   `TestFixerWatchdog_RespawnCapParks`, `TestRetireFrozenClaims_RespawnCapParks`)
   seeded never-streamed legs while asserting the old "stall spends budget"
   semantics; they now seed a streamed-then-silent leg so they still pin the
   true-freeze cap, while the new repeated-stall tests pin requeue-past-cap.
3. Two commits on `maq343` (implementation + relay alias), rebased onto current
   `origin/main`, pushed.
4. Opened **PR #141** with title case and the required `## What?` / `## Why?`
   body, then stamped the task with the guarded transition:
   `maquinista tasks set-pr --id b2771314… --url .../pull/141` → task
   `review | pr_url | pr_state=open`.

The doctor card's auto-resolution arm ("`pr_url` lands") is now true; the next
sweep closes row 467. The pipeline dispatches a reviewer for PR #141 on its
normal tick, so no manual state surgery or release is needed.

## arch/ impact

The MAQ-343 PR itself updates `arch/pipeline.md`, `arch/sidecar.md`,
`arch/database.md`, `arch/agent-lifecycle.md`, `arch/dashboard.md` and
`arch/sandbox.md` for the stall-budget/doctor-health/relay-alias semantics.
This heal dossier adds no further structural change.
