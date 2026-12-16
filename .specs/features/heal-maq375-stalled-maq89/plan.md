# Heal MAQ-375 — stalled pending_approval MAQ-89 (dashboard cutover recovered as PR #200)

## Finding

Doctor card MAQ-375 (`operator_cards` row 587, kind
`doctor_stalled_no_artifact`, filed 2026-12-16 by the state-vs-artifact sweep,
MAQ-321): pipeline task `2aceff7d-808d-410e-818b-ae85a0223681`
(`[MAQ-89] Cutover + decommission the embedded dashboard serve path`) sat
`pending_approval` with `pr_url` NULL and no live `agents` row. The latest
freeze class was `unclassified` — no freeze observation had been recorded —
and the task had been parked since 19:54:48 CET.

## Diagnosis

The implementor round did the work, but none of it landed on the host. The
host worktree `/home/barceloneta/code/maquinista.maq89` was clean at
`ce78584` (the MAQ-88 merge, the spawn base). Branch `maq89` had **zero
commits ahead of `origin/main`**, there was no `origin/maq89` ref, and the
pre-review gate failed exactly there:

```
resolve branch tip: rev-parse origin/maq89:
  git rev-parse refs/remotes/origin/maq89: exit status 128
```

The retained guest transcript
(`/home/barceloneta/sandbox-run/implementor-2aceff7d-808d-410e-818b-ae85a0223681/`)
contains the complete edit/write/bash mutation sequence for the cutover. The
round reported success at 19:54:40 and never committed or pushed; the park
verdict at 19:54:48 was a pre-review infrastructure failure, not a code
rejection. So the artifact existed only as guest tool calls, not as a host
commit.

## Resolution

Taken through the card's re-open arm to the intended artifact (typed verbs
only; no SQL writes to `tasks`, `agents`, or `merge_queue`):

1. Replayed the guest's successful filesystem mutations onto the clean
   `maq89` worktree at `ce78584`, in transcript order. Exploratory reads and
   unavailable-toolchain probes were not replayed. One replay artifact
   (`/workspaces` in `arch/dashboard.md` being mangled by the sandbox path
   substitution) was corrected.
2. Merged current `origin/main` (`68a767d`) into `maq89`; the merge was
   clean. This brings the branch up to the base the pipeline reviews against.
3. Ran the full Go gate on the merged tree: `go test ./...` and
   `go vet ./...` → green.
4. Committed `953b3b9` (`[MAQ-89] Cutover + decommission the embedded
   dashboard serve path`), pushed branch `maq89`, and opened PR **#200** with
   title case and the required `## What?` / `## Why?` body.
5. Recorded it with `maquinista tasks set-pr` → target task
   `review | pr_url=https://github.com/maquinista-labs/maquinista/pull/200 |
   pr_state=open`.

The delivered cutover removes `internal/dashboard` (embed/supervisor/
`standalone.tgz`), `internal/tunnel`, the `maquinista dashboard` CLI, the
dashboard systemd unit, and the `SKIP_DASHBOARD`/`dashboard-check`/
`dashboard-repack` packaging pipeline. Top-level `start`/`stop`/`status`/
`logs` are orchestrator-only; Telegram `/dashboard` opens
`MAQUINISTA_DASHBOARD_URL` instead of spawning a server or tunnel. Arch and
docs now describe the stateless UI deployment, including the zero-DSN UI
tier check.

The doctor card's auto-resolution arm (`pr_url` lands / task leaves
`pending_approval`) is now true. The card remains open only until the next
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

PR #200 updates `arch/dashboard.md` (decommissioned embedded serve path),
`arch/slices.md` (UI slice delivery), `arch/deploy.md` and `arch/README.md`
(agent-only deploy/build), plus the dashboard/UI docs. This dossier adds no
structural change of its own.