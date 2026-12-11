# Heal MAQ-344 — stalled pending_approval MAQ-342 (agent-id mint exhausted at 99 legs)

## Finding

Doctor card MAQ-344 (`operator_cards` row 458, kind
`doctor_stalled_no_artifact`, filed 10:28:27 CET 11/12 by the state-vs-artifact
sweep, MAQ-321): pipeline task `d916fb55-7430-48a7-89b9-62e403b1f1ea`
(`[MAQ-342] [pipeline] Firecracker legs never get the prompt submitted: guest pi
leaves it parked in the input box, leg freezes 30 min later`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. The heal task
(455b1235, this task) was minted from the Linear card and claimed by
`healer-455b1235` (this episode).

## Diagnosis

**The task did not stall because its work was abandoned — it stalled because
the scheduler could no longer mint another leg.** The subject task has 99
`agents` rows (`implementor-d916fb55…` plus `-r2` through `-r99`), all `dead`;
the first implementor (r1) spawned at 09:19:48 and was the only one that ever
received the prompt (`agent_inbox`: one row, `processed`, 09:20:04). The task
produced zero `agent_outbox` rows.

The 98 later rows were minted inside one second at 09:24:54 by the scheduler's
retry loop. Two defects stacked:

1. **Every spawn was refused by the guest model egress seam.** The 09:23:54
   daemon restart had baked `MAQUINISTA_PI_MODEL=deepseek/deepseek-v4.1-flash-1017`
   into the guest spawn path, but that daemon image predated the bare
   `deepseek` alias rule in `guestModelRules`. Each attempt logged
   `agentspawn: … no egress rule for model provider "deepseek" …` and failed
   after inserting its `agents` row; the scheduler retried immediately, minting
   r2…r99 in the same hot loop. That egress rule is already fixed on the
   current tree (MAQ-341, `internal/agentspawn/agentspawn.go:177`).
2. **`mintAgentID` has an artificial 99-leg ceiling.** Both mint
   implementations scan `for n := 1; n < 100; n++` and then return
   `mintAgentID: exhausted retries`. At 09:24:55, after the churn left
   `implementor-d916fb55…` and `-r2`…`-r99` as dead history, every subsequent
   dispatch attempt fails instantly. The scheduler logs the same error in a
   tight loop and the task was parked `pending_approval` at 10:09:26 with the
   operator note: "leg id space exhausted (r1..r99 all exist as dead rows from
   the nemotron 429 churn) … mint deve tolerar >99 legs / reap rows mortas"
   (`task_context` row 1199).

This is the state-vs-artifact card's exact premise: `pending_approval` with no
PR artifact and no leg alive that could produce one. The card's own action is
human ("re-open the round … or close"), but the durable reason the round
cannot re-open is code: a finite id space that counts historical dead legs as
saturation.

## Remediation

Smallest safe fix, in the mint seam itself — no state surgery, no daemon
restart, no manual `UPDATE tasks`:

- Remove the artificial `n < 100` ceiling from both `mintAgentID`
  implementations (`internal/orchestrator/ensure_agent.go` and
  `internal/pipeline/dispatch.go`). The scan already terminates on the first
  free id and every DB call honours the caller's context; the only condition
  that can exhaust it is an unbounded set of ids that cannot exist. The
  historical-dead-row churn is exactly the case the scan must tolerate.
- Add DB-backed regression tests that seed the full legacy 99-leg set and
  prove the next mint is `-r100`, for both the task-scheduler path
  (`EnsureAgent`) and the pipeline path (`mintReviewerID`).
- Sync `arch/pipeline.md`'s id-mint bullet so the behaviour is recorded next to
  the transition it describes.

**Not done here (out of heal scope / operator-owned):**

- **No requeue in this episode.** The running daemon is still the 10:03 binary
  with the 99-cap; requeueing MAQ-342 now would recreate the hot loop. After
  this PR merges and the daemon is rebuilt/restarted, requeue the task through
  the sanctioned CLI escape (`maquinista requeue <task-id>`), which returns it
  to `ready`; the scheduler can then mint `-r100`.
- **Git relay credential is still unarmed.** The daemon boot log carries
  `GIT RELAY FAIL: credential "github" unresolvable: … MAQUINISTA_EGRESS_CRED_GITHUB`,
  while the box `.env` defines `MAQUINISTA_EGRESS_CRED_GH`. Until the rename is
  applied and the daemon restarted, a requeued guest implementor can build and
  commit in `/work` but cannot push; that blocker is operator-owned (same
  finding as MAQ-340 blocker 3), not repaired by this PR.
- The card stays open on purpose: MAQ-342 remains `pending_approval`, which is
  the card's job (it auto-resolves when the task leaves the state or a live leg
  picks it up). Its root cause is fixed while the deployment/requeue routing is
  explicit.

## arch/ impact

`arch/pipeline.md` id-mint bullet updated: the `-rN` suffix space is not capped
at 99 and grows past historical dead legs. No new tables, daemon goroutines, or
data flows.
