# Soul and Identity

## What a soul is

A soul is the persistent identity of an agent: its name, role, goal,
core truths, boundaries, A2A envelope discipline, and vibe. It is
rendered into the system prompt that bootstraps the runner on every
fresh start.

The soul is DB-only. No prompt files on disk. The runner receives it via
shell substitution at launch time:

```sh
claude --system-prompt "$(maquinista soul render <agent-id>)"
```

This means editing the soul in the DB takes effect on the next spawn or
restart — no file sync required.

## Tables

```
soul_templates     — reusable blueprints; shown in dashboard "New Agent" picker
agent_souls        — one row per agent, cloned from a template at spawn time
```

`agent_souls` fields mirror `soul_templates` plus `agent_id` FK. After
cloning, the agent's soul is independent of the template — template
changes do not propagate to existing agents.

### VM sizing hints (MAQ-292)

`soul_templates.vcpus` / `soul_templates.mem_mib` and their
`agent_souls` counterparts are optional Firecracker shape hints. `0`
means "use the sandbox backend default" (currently 2 vCPU / 512 MiB),
so existing rows keep their historical behavior with no backfill. A
light agent can set `1` / `256` and a heavy agent `4` / `1024` without
changing the fleet default; the clone-at-spawn path carries the pair
like the rest of the identity. Operators set a template with
`maquinista soul template set-vm <id> <vcpus> <mem_mib>` (0 = backend
default), per-agent via `soul import`, and `soul import` / `export`
round-trip it through `## VM vcpus` / `## VM mem_mib`. Spawn and reconcile hand the
pair to the optional `sandbox.SizedProvider` capability
(`firecracker.Provider.SpawnSized`); a backend without it (tmux)
ignores the hint and uses the plain `Spawn` contract. The dashboard's
spawn clone carries the same columns, so a light template also boots
light when the agent is created from the UI.

## A2A envelope section (ADR-0018 D1)

Every soul carries a fixed `a2a_envelope` section (one envelope per
reply except the final turn, self-mention dropped, chain dies on a
missing envelope). It is seeded by migration 046 across the template
catalog and backfilled onto existing `agent_souls` rows — the protocol
is born with the agent, never injected by the relay/transport (the
relay delivers only the inner mention text). Editing the rules is a
soul-template change re-issued to live agents (re-seed), never a relay
change. Clones inherit it verbatim (`CreateFromTemplate`, subagent
spawn); `soul import` preserves it when the imported markdown predates
the section.

## Soul rendering

`maquinista soul render <agent-id>` queries `agent_souls`, interpolates
the fields into a system prompt string, and prints to stdout. The shell
captures this at launch time.

Rendering also injects **memory blocks** (see below).

## Memory blocks

`agent_memory` rows are short key/value entries attached to an agent:
persona notes, project context, recurring preferences. They are appended
to the rendered soul so the agent has them in its system prompt on every
startup.

`memory.SeedDefaultBlocks` populates a standard set of blocks at spawn
time (e.g. "you are agent X", project cwd, etc.).

## Identity across restarts

On resume (`--resume <session_id>`), the runner reloads its own
conversation history. Soul injection is **skipped** — the history already
contains the original system prompt. This avoids a doubled or
contradictory identity.

On fresh start (no session_id), soul is injected fresh. If the soul was
edited since the last run, the new identity takes effect.

## Templates

`soul_templates` are operator-managed. The dashboard "New Agent" form
shows the list. A template has the same fields as `agent_souls` plus an
`id` and `name` for display.

Built-in templates (seeded by migration 028): coordinator, planner, coder.
Custom templates can be added via `maquinista soul template` CLI or directly
in the DB. No agent rows are pre-created from these templates; agents are
spawned on demand.

## TODO

- [ ] Document advanced template fields (plans/active/soul-template-advanced.md)
- [ ] Document soul edit flow (maquinista soul edit)
- [ ] Memory block types and priority ordering
- [ ] Soul versioning / history
