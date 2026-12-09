# Tmux session fnmatch checks

Profile: light

## Intent

`SessionExists` must answer "does a session with this EXACT name exist"
— not "does any session whose name fnmatches exist". The fnmatch hit
production on barceloneta 07/12: `TMUX_SESSION_NAME=maquinista`
silently matched the e2e harness session `maquinista-e2e`, so
`EnsureSession` never created the real session, every spawned pane
landed inside the foreign session (agents rows recorded `maquinista`,
panes lived in `maquinista-e2e` — doctor cards show `pane
maquinista:@204` for panes that never existed there), and
`orchestrator stop`'s guard `SessionExists → KillSession` would kill the
foreign session and every pane in it, across deployments (heal card
MAQ-270 family; task 56bc2239 context has the live probes).

Fix: exact-name comparison in `SessionExists` (via
`list-sessions -F '#{session_name}'`); `KillSession` targets `=<name>`
(tmux disable-fnmatch prefix) so a destructive op cannot glob. tmux
prefers the exact match for `-t <name>` once it exists, so
`EnsureSession`/`NewWindow`/`SendKeys` need no other change.

1 defect · 3 checks in 1 slice · 0 one-way doors · 0 open

## Checks

**C1** - WHEN only a prefix-superset session exists (`maquinista-e2e`
and no `maquinista`), THEN `SessionExists("maquinista")` is false while
`SessionExists("maquinista-e2e")` is true, and `EnsureSession` creates a
session whose name is exactly the requested one.
Proof: `go test ./internal/tmux/ -run TestSessionExistsExactName -v`
(drives the real tmux binary against uniquely-named probe sessions —
same pattern as the existing `TestEnsureSessionAndListWindows`).

**C2** - WHEN the exact-name session exists alongside a prefix-superset
sibling, THEN `SessionExists` is true for the exact name, false for a
non-existent prefix sibling (`maquinista-x`), and `NewWindow -t
<exactname>` lands the window in the exact session (tmux exact-preferred
resolution, the placement guarantee the whole fix rides on).
Proof: `go test ./internal/tmux/ -run TestSessionExactTargeting -v`.

**C3** - WHEN `KillSession` is called with a name that only
prefix-matches a live session, THEN the live session survives (the `=`
exact prefix must make the kill a harmless no-op) and a true kill still
removes the exact session.
Proof: `go test ./internal/tmux/ -run TestKillSessionExactOnly -v`.

**C4** - The repo builds and the tmux + agentspawn suites show no NEW
failures at HEAD.
Proof: `go build ./... && go test ./internal/tmux/ ./internal/agentspawn/ -count=1`.

## Coverage

| Set (size) | Member -> proof | Unproven |
| --- | --- | --- |
| existence (2) | prefix-only false / exact true C1 -> TestSessionExistsExactName | - |
| creation (1) | EnsureSession mints exact name C1 -> TestSessionExactTargeting | - |
| targeting (1) | `-t exact` lands in exact session C2 -> TestSessionExactTargeting | - |
| destruction (2) | prefix kill no-op C3 -> TestKillSessionExactOnly · exact kill removes C3 -> TestKillSessionExactOnly | - |

- No check claims more than the single case its proof exercises.

## Swept

- failure modes: missing tmux binary → C1 (list-sessions error reads as
  "not exists", preserving the old has-session failure semantics)
- idempotency: EnsureSession repeatedly → single session, exact name (C1)
- concurrency: probes use unique names; no shared state
- observability: none added (no behavior change when names are unique —
  the common single-deployment case)
- state transitions: n/a (no DB, no queue)

## Out of scope

- Changing `-t` targeting strings in the ~15 call sites (exact-preferred
  resolution once the true session exists makes them correct; verified
  live in C2).
- The orchestrator-stop kill guard's phase structure (already guarded by
  SessionExists; exactness there follows from C1).
- Per-attempt doctor dedup, watchdog lag, pi provider flakiness,
  hardcoded `'maquinista'` in non-production spawn paths — recorded as
  task-context observations on 56bc2239 (07/12), each a separate finding.

## Handoff

Single slice, ~20 KB across 2 files — one builder, no split.
