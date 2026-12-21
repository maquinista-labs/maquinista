# Heal MAQ-450 — stalled pending_approval MAQ-443 recovered from the guest transcript onto PR #240

## Finding

Doctor card 632 (`operator_cards`, kind `doctor_stalled_no_artifact`, issue
MAQ-450, filed by the state-vs-artifact sweep) reported pipeline task
`80aa0485-006e-4e24-a63f-f52a97ae17be` — `[MAQ-443] VM chat history:
persist-before-advance + boot reconciliation so history can never be silently
lost` — stuck in `pending_approval` with `pr_url` NULL and no live `agents`
row. Worktree: `/home/barceloneta/code/maquinista.maq443`.

The card recorded a pre-review gate infrastructure failure (not a code
rejection): `rev-parse origin/maq443` exited 128 because the branch had never
been pushed. The implementor's result row claimed the implementation was
complete, but the host worktree was clean at the spawn base `67a311c` and no
PR existed.

## Diagnosis

The MAQ-443 implementor ran as a Firecracker `vm` leg, wrote the changes in
the guest `/work`, reported success, and died when the VM was torn down. The
host worktree never received the commits, so the pre-review gate correctly
found no branch tip. This is the same delivery shape as the MAQ-343 heal: the
work is recoverable from the guest transcript retained host-side at
`/home/barceloneta/sandbox-run/implementor-80aa0485-006e-4e24-a63f-f52a97ae17be/transcript/`.

The transcript contained 128 bash tool calls. The write-producing calls
created migration `066_monitor_persisted_messages.sql`, the monitor ledger /
deferred-commit changes, `vm_reconcile.go`, the regression tests and the arch
updates. No commit object survived in the guest disk image, so the edits were
replayed from those commands rather than recovered as a commit.

Two points needed review while replaying:

1. The implementor could not run Go in the guest ("guest image has no Go
   toolchain"), so its tests had never executed. On the host, the replay
   exposed an incorrect test assumption: `OutboxSink` batches all entries of
   one poll into a single `agent_outbox` row, while the new tests asserted
   one row per assistant message. The assertions now pin the real contract:
   one batched row, three ledger entries, and no duplicate on a second poll
   (plus the legacy-tail adoption case). The implementation itself was not
   changed for this.
2. The monitor already has a boot reconciliation call wired from
   `Monitor.Run`; the recovered code runs it once via `reconcileOnce`, also
   when a test calls `poll()` directly.

## Resolution

1. Replayed every write-producing command from the retained transcript onto
   a clean `maq443` at `67a311c` (the exact spawn base).
2. Ran `gofmt` on the touched files, then `go build ./...`,
   `go vet ./internal/monitor/... ./cmd/maquinista/...`, and the full
   `go test ./...` suite on the host. All green after the test-contract fix.
3. Committed the recovered implementation as `b3e1ef2`, pushed
   `origin/maq443`, and opened **PR #240** with the required title case and
   `## What?` / `## Why?` body citing MAQ-443.
4. Stamped the subject task through the typed verb
   `maquinista tasks set-pr --id 80aa0485… --url .../pull/240`. MAQ-443 is now
   `review | pr_url=.../pull/240 | pr_state=open`.
5. The doctor card's auto-resolution arm ("`pr_url` lands") is now true; the
   next sweep resolves card 632. No SQL write touched `tasks`, `agents`,
   `operator_cards`, or `merge_queue`.

## Remediation decision

This task (MAQ-450) ships the heal evidence as this dossier PR. The actual
MAQ-443 implementation travels in PR #240 so the review pipeline validates
the code on its own task. No class-level code change is added here; the
state-vs-artifact doctor already owns detection, and the delivery gate /
outbox drainer own re-dispatch for branches with no artifact. The concrete
guest-work-not-on-host failure is recorded here as evidence for the existing
delivery seam rather than patched with a one-off.

## arch/ impact

No structural change in this dossier. PR #240 updates `arch/runners.md`,
`arch/sandbox.md` and `arch/database.md` for the persist-before-advance
watermark, boot reconciliation and the `monitor_persisted_messages` ledger.
