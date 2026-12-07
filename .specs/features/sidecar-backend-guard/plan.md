# Sidecar backend/handle mismatch guard — plan (MAQ-271)

## Goal

MAQ-271 (doctor card `doctor_unregistered_session`, reviewer
`reviewer-02594cf5-…-r86`, pane `maquinista:@205`): a live agents row with an
empty `session_id` — the runner never produced a transcript. Root cause
located on barceloneta 07/12 2026:

- Daemon ran 11:33:13→14:36:01 with `sandbox backend: firecracker`
  (journalctl, pid 83283) while the fleet is tmux-native — every live
  agents row carries a tmux window id (`@215`…`@223`).
- `sidecar.Manager.driverFor` (internal/sidecar/manager.go) selects the PTY
  driver globally by provider backend; under firecracker every sidecar —
  including agents whose `tmux_window` holds `@N` — used `vmDriver`.
- `vmDriver.Drive` → `prov.Attach(session, "@220")` → firecracker provider
  rejects it (`firecracker: bad instance id "@220"`,
  internal/sandbox/firecracker/provider.go). The inbox row burned its 5
  attempts → `status='dead'`; the pane never received its first prompt; pi
  creates its session lazily on the first message, so no transcript, no
  `agents.session_id`, no outbox, no error outside `agent_inbox.last_error`
  → the doctor saw only the downstream symptom.

The mismatch converted "first message never delivered" into a silent
multi-hour wedge. The doctor card text itself forbids auto-repair; the
structural fix is to make the drive path route by what the handle actually
is, so a misconfigured backend degrades loudly and correctly instead of
silently.

## Scope

- `internal/sidecar/manager.go`:
  - `isTmuxWindowID(handle)` — `^@\d+$`. A tmux window id can never be a
    valid firecracker instance id: `vmIDRe` (`^[A-Za-z0-9]…`) excludes `@`
    as first char, so the two handle spaces are disjoint.
  - `vmDriver` gains a `tmuxDrive PtyDriver` field (built via
    `Manager.makeTmuxDriver`); `vmDriver.Drive` delegates to it when the
    stored handle is a tmux window id, logging the mismatch loudly per
    drive.
  - `driverFor` passes the fallback driver when constructing `vmDriver`.
- `internal/sidecar/manager_test.go`: unit tests for the routing decision
  (PgContainer-backed, same harness as the existing manager tests) plus a
  table test for `isTmuxWindowID`.

## Non-goals

- No config/bucket changes: `MAQUINISTA_SANDBOX_BACKEND` resolution and the
  boot-time loud failure for an unbuildable provider are already correct
  (cmd_start.go logs `sandbox backend: …`); this feature only guards the
  drive path.
- No doctor changes: the card already auto-resolves (healed / agent-gone)
  and the watchdog+reaper already recycle the zombie healers
  (`taskscheduler: watchdog retired frozen healer-… — reaper requeues same
  wake`, journal 14:39–14:40).
- No migration, no daemon restart from this pane (soul boundary).

## Risks

- Misrouting a genuine VM: impossible by construction — firecracker
  instance ids cannot start with `@` (vmIDRe first-char class).
- Double-driving: only vmDriver gains the tmux fallback; the tmux-backend
  path is untouched.
- Log volume: one line per drive that takes the fallback path — drives are
  one per inbox message, negligible.
