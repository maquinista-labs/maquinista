# Heal MAQ-287 — zombie healer r3 (pane @220, empty session_id)

## Finding

Doctor card MAQ-287 (`operator_cards` dedup `healer-7171fe9b-5c21-45c6-8293-22889eb10122-r3`,
opened 14:41:04 CET 07/12): a live `agents` row with empty `session_id` —
pane `maquinista:@220`, cwd `maquinista.maq269`, role healer, zero outbox,
zero errors (internal/doctor/doctor.go:130-141 `detectSQL`). The heal task
(a6b1e124, this task) claimed it at 14:42:05.

## Diagnosis

The zombie was the third generation of a self-referential cascade, and the
cascade's root was never spawn-env injection — it was **prompt delivery**
(STATE.md E1, resolved by the operator before this heal started):

1. **No prompt ever arrived.** `agent_inbox` has ZERO rows for
   `healer-7171fe9b…`, `…-r2`, `…-r3` (query in checks.md C4) and
   `agent_outbox` zero rows for all three. The pre-restart daemon ran with
   `MAQUINISTA_SANDBOX_BACKEND=firecracker` on a tmux-native box; the
   sidecar `driverFor` picked the vm driver, `Attach("@N")` failed, and the
   task prompt never reached the pane (STATE.md E1 chain,
   internal/sidecar/manager.go:162).
2. **session_id is lazy.** pi creates its session file on the first
   message (ADR-0018 §Context 2; STATE.md E7). No delivery → no session
   file → the runner hook never fires → `agents.session_id` stays NULL →
   the doctor's sweep (grace window elapsed) files a card. The card is
   correct about the symptom, not about the cause: nothing was wrong with
   the pane's spawn env.
3. **The watchdog cycled three generations.** Frozen at +10.5 min each
   ("no outbox activity past the 10m0s spawn grace" — `task_context`
   observations at 14:24:44, 14:35:30, 14:45:39): r1 → r2 → r3 → r4.
   Each dead row auto-resolved its own doctor card (`doctor:agent-gone`:
   MAQ-269 @203, MAQ-272 @206, MAQ-276 @209, MAQ-287 @220) and each
   respawn minted the next generation — the storm was the heal queue
   feeding on its own broken spawn cohort (18 healer tasks, all claimed,
   0 done — STATE.md tick 3).
4. **The 14:36:01 restart healed delivery.** r4 spawned 14:45:39 under the
   fixed daemon: its prompt was enqueued 14:45:54.794 and processed
   14:45:55.304 (0.5 s), session `01a250c0-c5d3-7487-b6f5-e918d4e41410`
   registered, 12 outbox rows since. Card MAQ-287 auto-resolved 14:46:04
   (`doctor:agent-gone` — the row left the live set), exactly the designed
   resolution path (internal/doctor/doctor.go resolveHealed, "gone" arm).

## Remediation decision

**The finding itself required zero diffs**: the state machine healed it
end-to-end (watchdog retire → claim requeue → sanctioned r4 spawn → doctor
auto-resolve + board closure). No manual SQL was run against the live
state — every write in this episode is a guarded transition made by a
pipeline component (STATE.md law 2/7 respected). What this branch ships
instead:

1. **The evidence and closure, as this spec.**
2. **Two blocking regressions the same deploy (PR #89) shipped**, fixed
   here because they wall off the completion contract of every heal task
   in this cohort — `scripts/maquinista-done` runs `go test ./...`, which
   was red on main since #89 landed:
   - Migration 048 seeded `pipeline-healer` without `a2a_envelope` — the
     only catalog row violating ADR-0018 D1 ("protocol has to be born
     with the agent", 046_a2a_envelope_soul.sql header; AC1 is
     TestMigration046_A2AEnvelopeSeeded iterating ALL templates). Fix:
     append-only migration 049 backfills template + instantiated healer
     souls with 046's canonical section, guarded empty-marker (idempotent,
     same re-issue semantics as 046).
   - TestMigration035_Seed pinned `pipeline-%` count at 5 and
     TestPipelineDispatchExtras had no healer entry — stale expectations
     vs. 048's legitimate 6th template. Fix: catalog list + reasoning map
     gain `pipeline-healer`; the assertions (contract fields non-empty,
     `is_default=false`, runner/reasoning extras) now cover the healer.

### Scope boundary (flagged, not fixed here)

The storm's durable doctor fix stays with the operator's loop (STATE.md
E7 next step: grace for young panes / skip `role='healer'`; E5: the
deterministic tier — doctor respawn-before-filing with an attempts
counter). Touching internal/doctor/doctor.go here would be scope
expansion beyond one finding; the observation is recorded for it instead.
