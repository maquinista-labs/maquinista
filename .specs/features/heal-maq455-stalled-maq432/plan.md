# Heal MAQ-455 — stalled pending_approval MAQ-432 recovered from the guest transcript onto PR #243

## Finding

Doctor card 634 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-455, filed by the state-vs-artifact sweep) reported pipeline task
`3ac57717-4767-4273-ae4b-d1886fa50f60` — `[MAQ-432] Scheduler nativo no daemon:
absorver os crons externos de decisão (fallback em vez de caminho primário)` —
stuck in `pending_approval` with `pr_url` NULL and no live `agents` row.
Worktree: `/home/barceloneta/code/maquinista.maq432`.

The card recorded a pre-review gate infrastructure failure, not a code
rejection: `git rev-parse refs/remotes/origin/maq432` exited 128 because the
branch had never been pushed. Both implementor legs (the initial attempt and
`-r2`) reported implementation complete, but the host worktree was clean at the
spawn base `5d73696` and `origin/maq432` did not exist.

## Diagnosis

Both implementors ran as Firecracker `vm` legs (`agents.runner_type='vm'`,
`cwd=/work`). They wrote the implementation inside the guest, reported success,
and died when the VM was torn down; the host worktree never received the
commits. This is the same delivery shape as the MAQ-443 heal (MAQ-450): the
work is recoverable from the guest transcript retained host-side at
`/home/barceloneta/sandbox-run/implementor-3ac57717-4767-4273-ae4b-d1886fa50f60-r2/transcript/2026-12-21T19-38-03-980Z_01a29a1c-6d4a-74a7-ac36-6fd00048c01f.jsonl`.

The `-r2` transcript (66 assistant messages, 113 tool results) superseded the
first attempt and contains the final design:

- `internal/nativejobs` daemon recurring-job runner, per-job
  `native_job_heartbeat` rows and migration `067_native_job_heartbeat.sql`,
  panic isolation, staleness bounds and `ShouldFallback` for graceful
  external-cron degradation;
- daemon jobs `maq-decisao-humana` (ticket-comment decisions
  `approve`/`approve head`/`approve reround`/`reject [reason]` plus one
  pending-approval aging reminder per waiting episode) and `maq-vigia-stalled`
  (doctor stalled-task sweep heartbeat) wired in
  `cmd/maquinista/cmd_start.go`;
- shared guarded `pipeline.RejectRef` transition, wired through ticket
  comments, GitHub PR comment verbs, Telegram `/reject` + in-topic `reject`,
  and CLI `reject`;
- `maquinista native-jobs status [--fallback <job>]`,
  `MAQUINISTA_DECISION_POLL`, `MAQUINISTA_NATIVE_CRONS=off`, tests and `arch/`
  updates.

The guest had no Go toolchain, so none of the replayed code had ever been
compiled or tested.

## Resolution

1. Replayed every successful write-producing command/edit from the retained
   `-r2` transcript onto a clean `maq432` at the exact spawn base `5d73696`.
   The failed `python3`/`node` exploration commands and intermediate
   `approve.go` attempt were skipped; the later `git checkout -- approve.go`
   plus the final edit tool call supplied the authoritative version.
2. Ran `gofmt`, `go build ./...`, `go vet ./...` and the full
   `go test -timeout 30m ./...` on the host. Build/vet were green; the first
   compile exposed a duplicate `bareRejectRe` declaration across
   `internal/pipeline/comments.go` and `internal/pipeline/approve.go`. Kept the
   package-level declaration in `comments.go` and removed the duplicate from
   `approve.go`.
3. Merged `origin/main` (`cf4a8df` MAQ-433 gateway decision endpoints and
   `2869651` MAQ-427 egress handling) into the branch. The merge was clean;
   because main already owned `internal/pipeline/decision.go` and
   `decision_test.go`, the recovered native-loop files were kept as
   `decision_loops.go` and `decision_loops_test.go` so both feature sets
   coexist.
4. Re-ran the full suite after the merge: all Go packages green (including
   `internal/pipeline`, `internal/nativejobs`, `internal/bot`,
   `internal/gateway`, `cmd/maquinista`).
5. Committed the recovered implementation as `c6aca39` plus merge commit
   `39b803f`, pushed `origin/maq432`, and opened **PR #243** with a title-case
   title and `## What?` / `## Why?` body citing MAQ-432.
6. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 3ac57717… --url .../pull/243`. MAQ-432 now
   sits `review` with `pr_url=.../pull/243` and `pr_state=open`, so the doctor
   card's auto-resolution predicate ("`pr_url` lands") is true; the next sweep
   closes card 634. No SQL write touched `tasks`, `agents`, `operator_cards`,
   or `merge_queue`; state reads were read-only SELECTs.

## Remediation decision

This task (MAQ-455) ships the heal evidence as this dossier PR. The actual
MAQ-432 implementation travels in PR #243 so the review pipeline validates the
code on its own task. No class-level code change is added here: the
state-vs-artifact doctor already owns detection, and the delivery gate / outbox
drainer own re-dispatch for branches with no artifact. The concrete
guest-work-not-on-host failure is recorded here as evidence for that existing
delivery seam rather than patched with a one-off.

## arch/ impact

No structural change in this dossier. PR #243 updates `arch/database.md`
(`native_job_heartbeat` table), `arch/pipeline.md` (daemon-native decision
jobs and comment decisions) and `arch/orchestration.md` (native recurring
jobs and fallback contract).
