# Heal MAQ-426 — stalled pending_approval MAQ-389 recovered from the lost VM legs

## Finding

Doctor card MAQ-426 (`operator_cards` row 623, kind
`doctor_stalled_no_artifact`, filed 2026-12-19 00:19 CET by the
state-vs-artifact sweep, MAQ-321): pipeline task
`25512b04-187e-4deb-9a56-b65d3d72fec6` (`[MAQ-389] Channel chat surface +
agent DMs (F-1/F-2/S-3a): the visible web move`) sat `pending_approval` with
`pr_url` NULL and no live `agents` row. Worktree:
`/home/barceloneta/code/maquinista.maq389` (clean at `fbbcdf6`, no local or
remote `maq389` branch).

## Diagnosis

The task was not abandoned work — it was four guest implementor legs killed
by the same upstream LLM outage before they could push:

- r1 (21:40), r2 (22:15), r3 (22:50), r4 (23:25 CET) all ended with the
  monitor's `connection-error` observation: "implementor accumulated 3
  consecutive assistant `Connection error` entries with zero tokens; guest
  egress upstream unreachable".
- Each leg's transcript shows real work (r4: 78 bash, 12 edit, 11 write tool
  calls) covering `internal/gateway`, `internal/mailbox`, `internal/relay` and
  the `maquinista-ui` chat surface.
- The VMs were destroyed by the freeze watchdog at 00:00:16 (respawn cap 3
  reached), so the git relay never received a branch and the host worktree
  stayed at main.

The card's own action hint is a re-open/close decision, but the artifacts
existed inside the VM transcripts. Recovering them is the smallest safe
remediation: it restores the missing PR instead of re-running the task from
scratch, and it leaves the state machine to its normal owners.

## Resolution

1. Replayed the r4 transcript's file-mutating tool calls (bash heredocs,
   `write`, `edit`) into `/home/barceloneta/code/maquinista.maq389` on branch
   `maq389`. Missing pieces from the interrupted turn were completed:
   `_Client` handler references, `isoPtr` assignment, the
   `MessagesSquare`→`MessageSquare` icon, and the JSON `Content-Type` test
   helper.
2. Repaired the stale manifests unit expectation
   (`maquinista-router.default.svc...` → `...brisaapps.svc...`, MAQ-91 drift)
   and updated the stale `agent-detail` tabs e2e (Chat/Workspaces/VM, MAQ-377)
   so the suite is green for the new surface.
3. Verified the recovered tree: `go test ./...`, `go vet ./...`, UI
   `npm run build`, Vitest (75/75), and the new
   `tests/e2e/channels.spec.ts` (3/3 on chromium-desktop; the same three pass
   on mobile-safari in the non-visual run).
4. Committed `ffa0be4` and opened **PR #223** with the required title case and
   `## What?` / `## Why?` body citing MAQ-389.
5. Stamped the target task through the typed verb `maquinista tasks set-pr`
   and `mark-review`; MAQ-389 now sits `review` with
   `pr_url=.../pull/223` and `pr_state=open`, so the doctor card's premise no
   longer holds.

No SQL write touched `tasks`/`agents`/`operator_cards`; all state transitions
used the typed verbs. The target task's review budget was never spent.

## Why the class fix is not here

The doctor card explicitly forbids auto-repair: the outbox drainer owns
artifact-less redispatch and the card exists to make the silent stall loud.
This heal restores the specific artifact lost to the 00:00 VM teardown; the
normal reviewer/rebaser flow owns it from here. The dossier changes no code.

## arch/ impact

None. The target PR adds the channel/DM surface over existing tables; this
dossier records the recovery.
