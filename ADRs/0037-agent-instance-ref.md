# ADR-0037: Backend-agnostic agent instance handle (`agents.instance_ref`)

| | |
|--|--|
| **Status** | Accepted (2026-12-30, MAQ-521) |
| **Date** | 2026-12-30 |
| **Deciders** | Otavio (repo owner), implementor |
| **Scope** | In: canonical `agents.instance_ref` handle, spawn/reconcile/respawn writes, migration backfill, generic kill/drive consumers, neutral dashboard copy. Out: dropping `tmux_window`/`session_id`, new backends, interrupt/kill semantics, respawn-breaker tuning. |
| **Depends on** | ADR-0010 (sandbox seam), ADR-0032 (leg-end capture at respawn/stop), MAQ-335 (Destroyer), MAQ-463 (respawn breaker) |
| **Related** | `arch/sandbox.md`, `arch/sidecar.md`, `arch/dashboard.md`, `arch/database.md`, `arch/pipeline.md`, `arch/agent-lifecycle.md` |

## Context

Agent actions are substrate-generic at runtime: interrupt is a control row,
kill is `stop_requested` + the Destroyer seam, and respawn tears the old leg
down through `KillLeg` before reconcile boots a fresh one. The data model was
not: `agents.tmux_window` carried both tmux pane ids (`@N`) and Firecracker
instance ids. Every generic reader therefore had to know that a column named
for one substrate might contain another backend's handle.

The concrete debt was the dashboard respawn path (MAQ-463): it read
`tmux_window` as the provider handle for VM rows too, and its UPDATE cleared
only the tmux-named columns. A future backend could not carry its own handle
shape without another column or another branch.

## Decision

1. **Canonical column.** `agents.instance_ref` is the backend-agnostic handle,
   formatted `"<backend>:<instance id>"` (`tmux:@216`,
   `firecracker:reviewer-t1-r3`). Empty means "no live instance".
2. **Provider-seam writes.** The spawn seams (`agentspawn.SpawnFresh` tmux and
   VM branches, `spawnFreshVM`) and reconcile's `respawnAgent` write the ref
   from `prov.Backend()` + `inst.ID()`. `tmux_window` remains the tmux-specific
   binding for tmux consumers; VM rows leave it empty. `session_id` remains
   the runner resume token.
3. **Generic readers use the ref.** Dashboard respawn/delete, reconcile
   liveness/adoption, the sidecar drive path, pipeline retire/freeze/egress
   kill arms, and the sandbox/fleet dashboard views resolve `instance_ref`.
   They dispatch on the ref's backend (or keep the legacy bare-handle shape
   fallback) and never read `tmux_window` as a provider handle.
4. **Kill/destroy still goes through the seam.** `dashRespawn` passes the ref
   to `KillLeg`; the cmd layer resolves it to tmux `kill-window` or the
   provider `Destroyer` by backend. The action handler has no per-backend
   branch.
5. **Migration.** `079_agent_instance_ref.sql` adds the column, backfills
   existing rows from `tmux_window` (tmux `@N` shape vs `runner_type='vm'`),
   and installs an INSERT-only compatibility trigger so legacy writers that
   still set only `tmux_window` produce a usable ref. Provider spawn paths
   always write the canonical value explicitly.
6. **Copy.** Dashboard actions describe a backend-neutral transition
   ("discards the live instance; reconcile starts a fresh one"), not a fresh
   tmux pane.

## Consequences

- Respawn on tmux behaves exactly as before: the pane is killed and reconcile
  starts a fresh one.
- Respawn on Firecracker destroys by the ref's instance id first; reconcile
  spawns fresh on the same backend without hitting "instance already running"
  and without touching the MAQ-463 breaker.
- Adding a backend now means providing a Provider/Destroyer and writing its
  ref at spawn; generic action code does not grow branches.
- `tmux_window`/`session_id` still exist for tmux-specific consumers and
  runner resume state. Dropping them is a separate migration card.
- The compatibility trigger is INSERT-only, matching the bridge's purpose.
  In-tree writers that UPDATE `tmux_window` either clear it or also write
  `instance_ref` explicitly (the provider spawn seams); an out-of-tree
  UPDATE-only writer of a non-empty `tmux_window` would not be derived and
  is explicitly out of scope for this migration.

## References

- MAQ-521 (this card), MAQ-463 (respawn teardown/breaker), MAQ-335
  (Destroyer), MAQ-288 (mixed-fleet drive dispatch)
- ADR-0032 (leg-end capture before substrate teardown)
