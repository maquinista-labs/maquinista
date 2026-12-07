# Heal MAQ-280 — gen-1 zombie healer (pane @213, empty session_id)

## Finding

Doctor card MAQ-280 (`operator_cards` row 274, kind `doctor_unregistered_session`,
dedup `healer-a883d521-1b9a-46f4-90b1-c898339b33be`, opened 14:33:13 CET 07/12):
a live `agents` row with empty `session_id` — pane `maquinista:@213`, cwd
`maquinista.maq274`, role healer, zero outbox, zero errors
(internal/doctor/doctor.go `detectSQL`). The heal task (5340e889, this task)
was minted by the bridge from the Linear card and claimed 14:34:14.

## Diagnosis

The flagged row was the first generation of the 07/12 doctor storm
(STATE.md E7), and its failure chain was prompt delivery, not spawn env:

1. **No prompt ever arrived.** The row has ZERO outbox rows (checks.md C4)
   and no session file. The pre-restart daemon ran with
   `MAQUINISTA_SANDBOX_BACKEND=firecracker` on a tmux-native box; the
   sidecar `driverFor` picked the VM driver and the task prompt never
   reached the pane (STATE.md E1, internal/sidecar/manager.go:162).
2. **session_id is lazy.** pi creates its session on the first message
   (ADR-0018 §Context 2; STATE.md E7). No delivery → no session → the
   runner hook never fires → `agents.session_id` stays empty → the sweep
   (grace 3 min elapsed) files the card. The card is correct about the
   symptom, wrong about the cause: nothing was wrong with the pane's
   spawn env, and the card body's `expectedSpawn` line ("launched outside
   them") is itself misdiagnosed for healer ids — `pipelineMintRe`
   (internal/doctor/doctor.go) omits the `healer` role that MAQ-221
   mints through the sanctioned scheduler chain.
3. **The watchdog cycled the generation.** "watchdog retired frozen
   healer-a883d521-1b9a-46f4-90b1-c898339b33be — reaper requeues same
   wake" at 14:39:50 (journal, checks.md C5): r1 → dead → r2 respawned
   through `agentspawn.SpawnFresh` (sanctioned path) the same second.
4. **The 14:36:01 restart healed delivery.** The operator flipped
   `.env` to `MAQUINISTA_SANDBOX_BACKEND=tmux` (backup
   `.env.bak-20261207` still holds `firecracker`) and restarted the
   daemon; r2's prompt was delivered (first outbox row 14:40:19), session
   `01a250bb-7447-7049-8ab6-8f8cb47a7896` registered, pane @228 alive
   with 48 outbox rows since (checks.md C3).
5. **The card healed through the designed resolution.** MAQ-280
   auto-resolved at 14:41:09, `resolved_by=doctor:agent-gone` — the row
   left the live set — exactly the `resolveHealed` "gone" arm
   (internal/doctor/doctor.go). No manual state writes anywhere in the
   episode (STATE.md laws 2/7 respected).

## Remediation decision

**The finding required zero code diffs.** The state machine healed it
end-to-end: watchdog retire → claim requeue → sanctioned r2 spawn →
session registered → doctor auto-resolve + board closure. The two code
changes this storm calls for are already owned by in-flight PRs; this
branch deliberately does not touch them:

- **PR #90** (`maq274`, task a883d521 — opened by the very respawn this
  card is about): the durable, runner-aware doctor fix — hookless runners
  (pi) stop carding on the empty signature alone and consult
  `agent_inbox` delivery evidence, and `expectedSpawn` learns the
  `healer` id shape. Re-implementing any of it here would collide with an
  in-review fix for the same defect.

## Update — r5 merge-time verification (07/12 ~21:30 CET)

The branch merged `origin/main` (15 commits, merge commit 50ba7c0)
before hand-off to review, which reshapes the ownership picture above
without changing this dossier's docs-only scope:

- **The gate red C9 shipped around is gone**: PR #91 merged (de12130,
  `internal/db/migrations/049_healer_a2a_envelope.sql`) — the shared
  done gate is green on main; the PR-route rationale (§Remediation
  decision) stands as the recorded precedent, not an open necessity.
- **The `expectedSpawn` healer misdiagnosis is already fixed on main**:
  #94 (cf12bd7) teaches doctor cards the healer mint and fails loud on
  dropped pane env. The runner-aware session cards (consult
  `agent_inbox` delivery evidence for hookless runners) remain PR #90's
  in-flight surface — now CONFLICTING against moved main; its rebase
  belongs to its own review pipeline, not this dossier.
- **The E1 root-cause class is fixed on main**: #92 (3f621cc) routes
  sidecar drives by instance-handle shape (`^@\d+$` → tmux driver even
  on a firecracker-wired daemon) — the exact delivery failure that
  starved gen-1's prompt — and #97 (fcc2db4) resolves the PTY driver
  per agent. The storm's fuel is gone at the code layer too, not just
  the config layer (C6).
- **The healer release wedge r4 recorded is fixed on main**: #92 makes
  `tasks.Release` role-agnostic and extends the stuck-worker self-heal,
  nudge and orphan sweep to `role=healer` — the end-of-turn retire this
  heal completes under is the fixed seam.
- **ADR-0008 silent-success artifacts are satisfied by construction**:
  `git merge-base --is-ancestor origin/main HEAD` exits 0 on the pushed
  head, so the end-of-turn watchdog path flips this task straight to
  review without burning respawn budget if the turn-end beats the
  manual transitions (checks.md C11).

Smoke over the merged tree: `go build ./...` and
`go vet ./internal/doctor/` both exit 0 (checks.md C10 re-run).
- (2026-12-07 r5: PR #91 has since MERGED; the paragraph below is kept
  verbatim as episode evidence — see the merge-time update above.)
- **PR #91** (`maq287`, task a6b1e124): the PR #89 regression that reds
  the shared done gate (`go test ./...` fails on `main` since the
  `pipeline-healer` soul landed without its A2A envelope:
  `TestMigration046_A2AEnvelopeSeeded`, `TestMigration035_Seed`). A
  zero-diff `maquinista-done` on this task would churn the claim through
  r5/r6 against a red gate the sibling is already fixing — burning
  healer spawns to re-run a suite whose outcome no attempt can change is
  the storm's own pattern (STATE.md E7) and is what this completion route
  avoids.

What this branch ships instead: **the evidence and closure, as this
spec** (checks.md holds the command-exit proofs), so the review pipeline
— not the red shared suite — validates the heal, mirroring the
`heal-maq287-zombie-r3` precedent.
