# MAQ-303 — the guest completion channel on the box: vsock port 5005, e2fsck before debugfs, and the seq-collision the gate caught

- **Date:** 2026-12-09
- **Host:** barceloneta (KVM, /dev/kvm; Docker for the disposable migrated Postgres; gate run dir `~/sandbox-gate-run`)
- **Branch:** `maq303` (this worktree), proof run from the committed tree
- **Gate:** `MAQUINISTA_KVM_GATE=1 go test -run TestKVMGateCompletion -v ./internal/sandbox/firecracker` (shares the P4/E2 TestMain: TERM-safe teardown, no orphans verified)
- **Prod:** untouched — no prod daemon, DB, or asset file written (the proof derives a throwaway assets dir from the base image; the running e2e FC process under `~/sandbox-run-e2e` was left alone).

## Verdict

**MAQ-303 is closed on the box.** A REAL Firecracker VM ran the real
`maquinista-done` verb — the rootfs shim → `vsockdone` → AF_VSOCK CID 2
port 5005 → FC muxer → host listener `<uds>_5005` → `internal/completion`
→ `db.MarkDone` — and the seeded task reached `review` with the claim
released and the proof recorded, in a **36 ms** verb round trip. Exactly-once
held on the box: the same-seq retry was answered `duplicate` with no second
transition. `pr_create` queued a durable `guest_open_pr` intent. All four
gate subtests green:

```
=== RUN   TestKVMGateCompletion
    --- PASS: boot_with_completion_listener            (1.02s) — VM up in 1018ms, <uds>_5005 present
    --- PASS: guest_verb_signals_done_task_reaches_review (0.04s) — ack ok status=review; claim released; proof row
    --- PASS: guest_verb_retry_is_duplicate             (0.01s) — duplicate ack, 1 result row
    --- PASS: guest_verb_pr_create_queues_intent        (0.02s) — guest_open_pr intent pending
PASS
```

## Two live-found lessons (unit tests were green; the box taught the rest)

1. **`e2fsck -f` before debugfs injection — the journal rolls injections
   back.** The gate injects `/usr/bin/vsockdone` + the `maquinista-done`
   shim into a COPY of the base rootfs via debugfs (the ADR-0021 pre-boot
   mechanism), never touching the shared image. The first boot looked
   perfect host-side (debugfs `stat` showed mode 0755, sizes right) and
   failed in the guest with exit 126; the serial log named it:
   `ext4_lookup: inode #2192: deleted inode referenced: 26305` and
   `iget: checksum invalid`. Root cause: the base image carries
   `needs_recovery` — the guest's journal REPLAY rewound the directory
   block and inodes debugfs had written. `e2fsck -f -y` on the copy before
   injection replays and clears the journal; after that the same
   injection boots and runs. (Sibling note: MAQ-302's P5 stage-in hit the
   same physics for its stage-in injection — "rc never trusted" — this is
   the same lesson from the completion side, now pinned in the gate.)

2. **The seq defaults must be per envelope TYPE.** The natural guest
   sequence is `pr_create` (optional) then `done`. With both defaulting
   to seq=1, the second envelope hit the same (task, agent, seq) dedupe
   key and was answered `duplicate` — the pr_create queued, the done was
   swallowed and the task stayed un-completed. Unit tests never saw it:
   each test sends one envelope type against its own task. The box gate
   runs the real sequence and caught it. Fix: `vsockdone` defaults
   seq=1 for `done`, seq=2 for `pr_create` (explicit `--seq` wins); gate
   re-run green.

## Environment decisions (evidence-based deviations from the gate text)

- **Disposable migrated Postgres instead of the `maquinista_e2e` DB.**
  The gate text says "on the E2E daemon worktree". The e2e DB predates
  the current schema — no `task_outbox`, no `migrations` table (probed:
  `psql maquinista_e2e -c '\dt'`) — and is owned by the still-running
  p4e2e daemon (PID 1679609, cwd `~/code/maquinista.p4e2e`, since 05/12).
  Migrating that DB under an old binary is off-limits, so the gate runs
  against `dbtest.PgContainer` — a disposable Postgres 16 with the FULL
  current migration chain. Everything else is the real E2E environment:
  real FC, real kernel, real vsock, real muxer sockets, the daemon's
  exact sink wiring (`completion.NewHandler(pool).HandleLine`).
- **Rootfs injection instead of a full mkrootfs rebuild.** Production
  images get the verb from the updated `scripts/mkrootfs.sh` (`make
  guest-binaries` + mkrootfs). The proof injects into a copy of
  today's rootfs so the gate runs against the assets as they exist.
  Both paths bake the same two files; mkrootfs enforces the static-binary
  rule.

## The proof chain, one line per hop

1. `p.Spawn("gate", <agentID>, "/work", "sh -i", …)` — real FC boot
   (1018 ms to exec-probe green; the provider served the completion
   listener BEFORE the runner PTY attached).
2. `/home/barceloneta/sandbox-gate-run/<agentID>/vmux.sock_5005` —
   the guest-initiated naming, same contract as the egress probe of
   02/12, now proven for port 5005.
3. Exec channel (port 5001): `/usr/bin/maquinista-done <task> "<proof>"`
   inside the guest — shim → `vsockdone` → AF_VSOCK CID 2:5005.
4. Host listener: one 64 KiB-capped line read, sink = the orchestrator's
   `completion.Handler`, one ack line back, close.
5. `db.MarkDone` (the guarded transition, claim checked against
   `@<agentID>` — the scheduler's spelling): task `claimed → review`,
   `claimed_by` released, `task_context` result row carries the proof.
6. Retry with the same seq: `duplicate:true`, one result row —
   exactly-once on the box, not just in unit tests.
7. `--pr-create`: ack ok, one `guest_open_pr` intent row `pending` in
   `task_outbox` (payload carrying the envelope title) — the drainer
   owns the host-side `gh pr create` from here.

## What shipped with this PR (code map)

- `protocol.PortDone` (5005) + `DoneEnvelope`/`DoneAck` + `ParseDoneEnvelope`
  (caps, validation) — `internal/sandbox/firecracker/protocol`, unit-pinned.
- Host listener per VM (spawn + adoption re-serve, egress lifecycle
  mirror) — `internal/sandbox/firecracker/completion.go`, socket tests.
- The guarded transitions — `internal/completion` (ledger + `db.MarkDone`
  + guarded PR record + `pr_create` enqueue), DB-backed unit tests.
- `db.MarkDone` is now THE guarded done path: claim check first (both
  claimed_by spellings), side effects only on a fired guard, plus
  `db.RecordGuestPRURL` (only-if-empty, no status flip) and
  `db.EnqueueOutboxIntentPayload`.
- `guest_open_pr` drainer kind — `internal/pipeline/outbox.go`
  (stale-guard: task exists + pr empty; record WITHOUT status flip — a
  claimed task surfacing as `review` would mint a premature reviewer).
- The guest verb — `cmd/vsockdone` (static, AF_VSOCK CID 2 dial) + the
  `maquinista-done` shim baked by `scripts/mkrootfs.sh`; `make
  guest-binaries` builds both statics.
- Wiring — `cmd/maquinista/cmd_start.go` injects the handler into the
  provider (`p.Completion`), mirroring the egress factory.
- Docs — ADR-0008 amended (Status + dated Context correction); ADR-0021
  unblock-condition 2 marked landed; `arch/sandbox.md`,
  `arch/agent-lifecycle.md`, `arch/outbox.md`, `arch/database.md` synced.

## Related state on the box

- The sibling MAQ-302/P5 task (worktree `maquinista.p5gate`) was running
  its own proofs concurrently — its `maquinista-done` go-test phase
  explained container churn during this task's unit runs (one pipeline
  package sweep timed out on the BASE commit too; the outbox subset and
  every other touched package were green on re-run).
- The pre-existing firecracker process under `~/sandbox-run-e2e/e2e-pi`
  belongs to the idle p4e2e daemon; untouched.
