# ADR-0025: Worker names and cross-conversation addressing — durable role aliases over ephemeral legs

- **Status:** Proposed (decision requested from the repo owner)
- **Date:** 2026-12-17
- **Deciders:** Otavio (repo owner)
- **Scope:** The address identity used by Telegram routing, A2A relay mentions, pipeline worker spawn/retire, `/agent_list` discovery, and the DB shape behind them. This ADR decides the model and its one-way doors; it deliberately ships **no** code in `internal/**`, `cmd/**`, or applied migrations. Implementation cards follow acceptance of this ADR (house law: final design before code). Extends ADR-0014's envelope v1 and ADR-0018's envelope-in-the-soul decision without changing either wire format.
- **Related:** ADR-0005 (pipeline state machine), ADR-0008 (turn-end completion), ADR-0014 (A2A envelope v1), ADR-0018 (envelope lives in the soul), `arch/routing.md`, `arch/pipeline.md`.

## Context

A pipeline worker currently exists only as an ephemeral `agents` row whose id is
derived from the task: `implementor-<taskID>`, `reviewer-<taskID>[-rN]`,
`fixer-<taskID>[-rN]`, `merger-...`. `mintAgentID` deliberately makes every
round a new id (`-r2`, `-r3`, and past the readable ladder a random tag), and
retirement ends the leg: the orphan sweep's post-turn path logs
`retired post-turn ... row ... (binding restored for the record)` and the pane
is torn down with its artifacts. Historical evidence from 17/12 00:37:14 shows
exactly that lifecycle. A name attached to the current `agents` row is therefore
**unstable by construction**: the target disappears before a second message
can arrive, and the next round is a different row.

The repo already has a partial human surface:

- Tier 1 of the routing ladder resolves **id or handle**:
  `SELECT id FROM agents WHERE id = $1 OR LOWER(handle) = LOWER($1)`
  (`internal/routing/routing.go`), and the relay has a local copy
  (`resolveAgentToken`) for `[@token: text]` mentions.
- The handle contract is `^[a-z0-9_-]{2,32}$`, with the `t-` prefix reserved
  for auto-generated topic ids (`ValidateHandle`, `SetHandle`).
- `/agent_rename <handle>` and `/agent_default @handle` give that surface to
  **persistent topic agents only**.
- Pipeline legs never receive a handle: no `SetHandle`/`ValidateHandle` call
  exists in `internal/pipeline/` or `internal/agentspawn/`.

The gap is not the lookup mechanism. It is the **identity** behind the lookup:
a worker name must survive rounds, retirement, pane destruction, and a change
of substrate, while still resolving to whichever attempt is currently able to
answer. The state machine — not a chat message — remains the only thing allowed
to create the next attempt.

The envelope constraint is also fixed: ADR-0014/0018 define
`[@agent_id: text]`, one envelope per reply except the final turn, self-mention
dropped, and the relay delivering only the inner text. Any addressing decision
must say whether a name can appear in that `agent_id` position and where the
name stops being a name.

## Decision

### D1 — A name identifies a durable `(task, role)`, never an `agents` row

Introduce `worker_aliases`: a user-facing token mapped to `task_id` + `role`
(`implementor`, `reviewer`, `fixer`, `merger`, `healer`), optionally marked as
an alias for an explicitly named identity. The alias is the stable address. An
`agents.id` is only the **current binding** of that address and changes on every
round.

Consequences that are part of the decision:

- A rename of the leg, a new `-rN` id, or a substrate change does not change
  the address.
- Multiple aliases may point at the same `(task, role)`; one is primary and
  the others are retained for compatibility after a rename.
- Aliases are **not** written to `agents.handle`. That column stays the
  namespace of persistent, human-owned topic agents, whose lifecycle is not
  round-scoped. Overloading it would make a role alias disappear exactly when
  the leg retires (see alternative A).

### D2 — Alias resolution is a delivery-time state machine, not a spawn trigger

For a token at tier 1 (human routing) or in the relay (`[@alias: text]`):

1. **Exact `agents.id`** match wins first, preserving every existing address.
2. **Alias** (a row with `resolves = TRUE`) and **handle** are resolved next;
   the two namespaces are mutually exclusive at write time (D3), so there is
   never a precedence guess. Non-resolving alias rows are audit only and never
   participate in delivery.
3. If the token resolves to an alias `(task, role)`:
   - **Live same-role leg exists** → enqueue an `agent_inbox` row on that
     `agents.id` immediately, exactly like today's mention delivery.
   - **No live same-role leg, task is in a state that can still produce one**
     (e.g. `review`, `changes_requested`, `ready_to_merge` with the merger role
     still schedulable) → persist the message in `worker_messages` as
     `pending`, keyed by alias + task + role. The next same-role leg spawned by
     the state machine drains the queue atomically into its `agent_inbox`
     (same transaction as the spawn, deduped by message id). This is the
     "target is temporarily dead" answer: **queue, do not wake**.
   - **No live leg and no future same-role leg** (terminal `done`/`failed`, or
     the role is no longer schedulable in the current state) → return a typed,
     user-facing error immediately. Do not queue a message that can never be
     delivered.
4. A message **never** creates a leg, burns a review round, or changes task
   state. Spawning remains the pipeline state machine's exclusive act.
   Therefore an alias delivery cannot bypass `uq_agents_task_live`, the
   watchdog, or the per-user session cap.

Queued messages have a per-alias bound and a TTL (recommended: max 50 pending
messages and 7 days; both configurable). Expiry and terminal-state cleanup make
the sender-visible outcome explicit: delivered, expired, or rejected.

### D3 — One token namespace, `t-` reserved, collisions fail loudly or suffix deterministically

`worker_aliases.alias` uses the existing handle contract
(`^[a-z0-9_-]{2,32}$`, lowercased, `t-` forbidden). The alias namespace and
`agents.handle` are one **address namespace**, and `agents.id` is part of the
same collision domain because D2 gives exact ids precedence: a write must fail
if `agents.id`, `agents.handle`, or a **resolving** `worker_aliases` row
already owns the token case-insensitively. This is enforced by a DB-level
guard (trigger or equivalent transactional check) on every write to
`agents.id`, `agents.handle`, and `worker_aliases.alias`, not only by
application code, so a later `/agent_rename` cannot silently hijack a worker
name or vice versa, and a deterministic alias can never be permanently
unreachable behind an exact-id match. Non-resolving audit alias rows (below)
keep the historical token but do not reserve the namespace; they are not
addresses.

Pipeline aliases are minted deterministically. Let `role` be the lowercase
pipeline role (the longest, `implementor`, is 11 chars) and let
`task8 = first 8 hex characters of the task UUID with hyphens removed`
(`uuid.NewString()` in `bridge.go`; `48ed8592-c251-...` → `48ed8592`). The base
is:

- `<role>-<normalized-issue-key>` when the task has an issue key and that
  candidate fits in 32 characters. Normalization lowercases, maps every char
  outside `[a-z0-9_-]` to `-`, collapses repeats, and trims `-`; `reviewer` +
  `MAQ-376` → `reviewer-maq376`.
- `<role>-<task8>` otherwise (key missing, normalizes to empty, or its
  normalized form would overflow the budget), so a keyless task mints a
  compact, valid token such as `reviewer-48ed8592` (17 chars) or
  `implementor-48ed8592` (20 chars). The rule **never truncates the candidate
  blindly**.

Collisions are resolved with a deterministic numeric suffix: the first free
candidate is `base`, then `base-2`, `base-3`, ... . A candidate is free only if
no `agents.id`, `agents.handle`, or resolving `worker_aliases.alias` owns it
case-insensitively (the same check covers a `task8` shared by two tasks). The
suffix must fit the 32-char budget; with the longest role and an 8-char task
token the candidate has 12 characters left, which the `-<n>` suffix (separator
included) may use. The separator consumes one, so the numeric part can be up
to 11 digits (up to 10^11-1 suffixes). If the suffix space is ever exhausted,
minting fails loudly — it does not truncate, hash, or fall back to a
non-deterministic form. A pre-existing human handle or agent id is never
renamed or shadowed; the collision is logged.

Re-entry (the board re-claims an issue and `claimIssue` creates a fresh
`tasks` row in the same transaction) performs exactly these row operations for
every alias currently bound to the old task, primary and secondary alike:

1. Mark each old row `resolves = FALSE` (and bump `updated_at`). The old task
   keeps the full audit trail: token, role, primary/secondary marker, binding
   history.
2. Insert a new row with the **same** alias text, `task_id = <new task>`, the
   same role and primary/secondary marker, and `resolves = TRUE`. The partial
   unique index makes `<alias>` the live address of at most one task.
3. Move `worker_messages` still in state `pending` for the old task/role to the
   new task (same alias and content) so they drain into the new task's next
   same-role leg. Rows already `delivered`, `expired`, or `rejected` stay
   attached to the old task as history.

Both alias rows therefore exist: the old task keeps a non-resolving audit row,
and the new task owns the resolving row. `@reviewer-maq376` follows the live
card. If step 2 cannot insert (which the guard should make impossible), the
whole claim transaction aborts loudly rather than silently creating a third
interpretation.

### D4 — Names are pre-relay aliases; the persisted envelope carries canonical ids only

The wire syntax stays `[@token: text]`; a token may be an alias, an existing
handle, or an `agents.id`. The relay resolves the token before inserting into
`agent_inbox`, and the persisted lineage (`agent_inbox.agent_id`, `from_id`,
`external_msg_id`, outbox `mentions`) uses the canonical `agents.id` where a
leg exists. A name therefore **may appear in the envelope at authoring/parse
time, but never survives the relay as an identity**.

This preserves ADR-0018 exactly: the envelope format does not change, the relay
still delivers only the inner text, self-mention is dropped after resolution,
and a dead-target message is a normal text delivery to the next same-role leg
(not a new protocol event). Renaming an alias later does not rewrite history
because history is stored by canonical id plus the alias audit row.

### D5 — Discovery and control expose durable workers, not historical leg rows

`/agent_list` (and the dashboard equivalent) must show durable aliases grouped
by task, with role, task key, and derived state — `live (<agent-id>)`,
`queued (n)`, `dormant` (no current leg, future leg possible), or `terminal` —
in addition to today's live-agent list. Aliases are not listed as agents and
are **not counted toward the per-user session cap**; only live `agents` rows
count, unchanged.

Names are auto-minted on the first spawn of a role. The repo owner/operator may
rename the primary alias with a worker-name command; the replaced alias is kept
as a secondary alias pointing at the same `(task, role)` so old mentions do not
break. Alias mutation is restricted to the owner/operator surface; the pipeline
mints only the deterministic default. Aliases are never deleted while the
task exists; terminal tasks leave their resolving aliases read-only (no rename
or rebind) so a late mention receives the typed terminal error rather than an
unknown-token answer. On issue re-entry the old task's rows become
non-resolving audit rows per D3.

### D6 — Retire the leg, keep the name; never rewrite a role's history

When a leg retires (post-turn sweep, watchdog, freeze, spawn failure), the
alias binding is cleared but the alias row and its state survive. That is the
entire point of separating identity from attempt. A later same-role spawn
rebinds it. A task deletion cascades its aliases; a terminal task keeps them
read-only. Re-entry of the same issue never moves a row: it flips the old
task's rows to `resolves = FALSE` and inserts resolving copies on the new task
(D3), so the name keeps following the live card while both tasks retain
history. This makes the answer to "what happens when the name points to a dead
leg?" a designed state, not an error case discovered in production.

## Options considered

| Option | Stable name? | Dead-target answer | Namespace / collisions | Session cap | Envelope |
|---|---|---|---|---|---|
| **A — role handle on each `agents` row**, reassigned every round | Only if every spawn/retire atomically moves `agents.handle`; a crash between retire and spawn leaves the name dead; one live row per task means roles cannot co-exist in the namespace | Immediate "no such agent" or a handle pointing at a dead row | Reuses `agents.handle`, so it collides directly with human handles; must clear the handle on every retire or the unique index leaks names | No extra rows; only live legs count | Names are canonical ids at the wire, but a handle is attempt-scoped |
| **B — `worker_aliases` durable table** (recommended) | Yes: name is `(task, role)`, independent of round | Queue in `worker_messages`; deliver to next same-role leg; terminal → typed error; never spawn on message | New table + one enforced namespace shared with handles; `t-` reserved in both | No new live sessions; no spawn-on-message, so cap behavior unchanged | Alias resolved pre-relay; persisted envelope stays canonical |
| **C — address grammar `@task/role`** in the mention parser | Yes, but only the fixed task+role form | Parser can resolve to a task, but still needs the same live/queue/error state machine | Avoids a DB alias table but adds `/` to the grammar, which no parser accepts today; still can't express arbitrary names or secondary aliases | No change | Changes the envelope token grammar and every consumer of `ParseMentions`/`ParseMention`; high compatibility cost |
| **D — legs stay anonymous; address the card** (`@pipeline ask MAQ-376 ...`) | Yes for the card, not for a worker | The pipeline decides which role answers; no direct dead-leg semantics | No token collision at all | No change | No envelope change, but introduces a second command grammar and a role-selection case machine inside the pipeline |

### One-way door per option

- **A:** puts pipeline names into `agents.handle`, merging two lifecycles in a
  unique-indexed column that humans also own. Undoing it later means migrating
  handle data and untangling historical agent rows — the most expensive door
  here.
- **B:** makes the alias namespace and its resolution precedence an API. Once
  aliases appear in messages and history, changing what a token means is a
  breaking migration, not a config change. The schema itself is additive.
- **C:** changes the `[@...]` mention grammar, which is inherited by the
  envelope, transcripts, external clients, and every parser. That is a
  protocol-version door, not a routing tweak.
- **D:** creates a second command grammar (`@pipeline ...`) that users will
  script against. It does not change the envelope, but the card-verb syntax
  becomes a lasting human interface once published.

### Why the alternatives are rejected as the primary model

- **A rejected.** It makes the name an attribute of the attempt, which is the
  exact instability the card is trying to remove. It also fights
  `uq_agents_task_live`: only one live agent per task can own a handle at a
  time, so reviewer/fixer/merger identity cannot be expressed simultaneously,
  and every retire path would need a handle-clearing step — a new failure mode
  in exactly the code that already has several retire paths.
- **C rejected.** It changes the mention grammar (`ParseMention` and
  `ParseMentions` both reject `/` today), so it is a one-way door on the
  envelope and on every transcript/consumer. It also does not give workers
  arbitrary names, secondary aliases, or a place to record the durable identity;
  the same task+role resolution and dead-target state machine would still be
  needed.
- **D rejected as the primary model, retained as a possible convenience
  surface.** Card-level addressing is stable but role-blind: it cannot answer
  "deliver to the reviewer" and forces the pipeline to grow a role-selection
  case machine — contrary to the house rule that transitions live in the state
  machine, not in ad-hoc routing. It also does not satisfy the request to give
  a worker a name that another agent can mention. Nothing in this ADR prevents
  adding card verbs later as a UI on top of the same alias identity.

## Consequences

- **Names survive rounds, retirement, and substrate changes.** A reviewer name
  keeps working across `-r2`, `-r3`, and a sandbox move; the binding moves, the
  identity does not.
- **A dead target is a first-class state.** Messages queue for the next
  same-role leg, expire on terminal states, and never spawn a leg or burn a
  round. The sender gets an explicit `queued`, `delivered`, `expired`, or
  `rejected` outcome.
- **The mention grammar and ADR-0018 envelope stay intact.** No new syntax, no
  protocol version bump; the relay canonicalizes aliases before persistence.
- **Names are an API once shipped.** Users will paste `@reviewer-maq376` into
  Telegram, agents will emit it in envelopes, and history will reference it.
  Renaming is therefore additive (old aliases retained), and the namespace
  collision rules must be enforced from day one.
- **New storage and a new delivery drain path.** `worker_aliases` plus
  `worker_messages` (or equivalent) and an atomic spawn-time drain add a small
  amount of machinery to the pipeline. This is the cost of not letting a chat
  message drive the state machine.
- **Discovery grows.** `/agent_list` gains durable workers; the live-agent list
  remains the session-cap surface. Operators get one place to see why a name is
  not answering.
- **No effect on the session cap today.** Because aliases do not spawn and do
  not create `agents` rows until the state machine already mints a leg, the
  per-user cap continues to count exactly what it counts now.

## One-way doors

Once merged to `main`, the following are expensive to reverse:

1. **The alias token namespace and its collision rule.** `@reviewer-maq376` in
   a Telegram message, an envelope, a transcript, or a run-log is a lasting
   reference. Changing alias-vs-handle precedence later is a breaking
   migration, not a config flip.
2. **The mention/envelope grammar.** If a future change admits `/` or another
   address form into `[@...]`, every parser, historical transcript, and
   external client inherits it. This ADR explicitly does **not** change it.
3. **Durable identity being `(task, role)`.** Once queued `worker_messages` and
   historical aliases exist, redefining an alias to mean a specific round or a
   specific `agents.id` rewrites the meaning of stored messages. Keep round
   selection at delivery.
4. **Keeping `agents.handle` as the persistent-agent namespace.** Writing
   pipeline aliases into `agents.handle` would entangle the two lifecycles and
   make rollback require a handle-data migration; do not do it.
5. **The `t-` reservation.** It must remain reserved in both namespaces; a
   later auto-id shape that collides with a user name is not cheap to unwind.
6. **Persisted lineage stays canonical.** If names are ever stored as
   `agent_id` in `agent_inbox`/`agent_outbox`, every evidence join and every
   consumer must learn to resolve history; keep the canonical-id boundary at
   the relay.

## Decisões necessárias do Otavio

1. **Modelo de identidade: B (alias durável `(task, role)`) vs A (handle na
   perna) vs D (endereçar o card).** Recomendação: **B**. Custo de errar: com A
   o nome morre a cada round e mensagens caem em perna morta por construção;
   com D não existe endereço por papel e o pipeline ganha um case machine de
   seleção de papel. Custo de B: uma tabela nova e um dreno de fila no spawn.
2. **Semântica de alvo morto: enfileirar para a próxima perna do mesmo papel vs
   acordar uma perna nova vs erro imediato.** Recomendação: **enfileirar;
   erro imediato só em estado terminal; nunca spawnar por mensagem**. Custo de
   errar: acordar perna por mensagem viola o state machine e o cap; erro
   imediato transforma qualquer round em andamento numa falha visível ao
   usuário; fila sem TTL vira lixo silencioso.
3. **Namespace e colisão: namespace único compartilhado com `agents.handle` e
   `agents.id`, `t-` reservado, alias automático `<role>-<issue-key>` (ou
   `<role>-<task8>` sem chave) com sufixo determinístico e transferência no
   re-entry do card via `resolves = FALSE` na task antiga + linha resolvente na
   nova.** Recomendação:
   **exatamente isso**. Custo de errar: precedência ambígua permite que um
   `/agent_rename` posterior sequestre um nome de worker, ou que um alias
   histórico aponte para a task errada depois de um re-entry.
4. **Fronteira do envelope: nome só antes do relay; `agent_id` persistido é
   sempre canônico; formato `[@agent_id: text]` intocado.** Recomendação:
   **sim**. Custo de errar: se o nome viajar no envelope persistido, renomear
   passa a reescrever história e todo consumidor (dashboard, evidência, MCP)
   precisa de um resolvedor.
5. **Descoberta e renomeação: auto-mint no primeiro spawn + rename pelo
   owner/operator mantendo o alias antigo como secundário; `/agent_list` mostra
   workers duráveis e estado.** Recomendação: **sim**. Custo de errar: sem
   rename explícito o nome é só derivado e pode não servir ao operador; sem
   alias secundário, renomear quebra menções já publicadas; sem descoberta o
   nome existe mas ninguém sabe se está vivo ou enfileirado.
6. **Limites e retenção: 50 mensagens pendentes por alias, TTL de 7 dias,
   expiração em estado terminal, aliases mantidos para auditoria até o delete
   da task, mutação só pelo owner/operator.** Recomendação: **esses defaults,
   configuráveis**. Custo de errar: fila ilimitada esconde falha de spawn;
   expirar aliases cedo demais apaga a trilha de auditoria; retenção eterna
   polui a descoberta.

## Acceptance criteria for the implementation cards

The feature is done only when all of these are true:

1. **Migration.** `worker_aliases` stores `alias` (lowercased, `t-` forbidden,
   2–32 chars), `task_id` (FK), `role` (constrained to the pipeline role set),
   primary/secondary marker, a `resolves` flag, and audit timestamps. A partial
   unique index enforces case-insensitive uniqueness of `alias` **among rows
   with `resolves = TRUE`**; non-resolving audit rows may share the text.
   `worker_messages` stores sender, content, alias/task/role, delivery state,
   attempts, and expiry. The DB guard enforces case-insensitive
   cross-namespace uniqueness across `agents.id`, `agents.handle`, and
   resolving `worker_aliases.alias` in every write direction (new alias, new
   handle, minted id). Migration is additive and re-runnable per house rules.
2. **Tier 1 resolution.** A single resolver is used by Telegram routing and by
   the relay: exact `agents.id` first, then a token that is either an alias or
   a handle with no ambiguity. `[@alias: text]` is accepted by
   `ParseMentions`/`ParseMention` without grammar changes; self-mention is
   dropped after canonicalization; unknown tokens retain today's benign
   behavior.
3. **Leg lifecycle.** On a same-role spawn, the alias rebinds to the new
   `agents.id` and pending `worker_messages` drain into that leg's
   `agent_inbox` in the same transaction, exactly once. On retire (freeze,
   watchdog, orphan sweep, post-turn), the alias persists with no live binding.
   No path writes an alias into `agents.handle`.
4. **Dead-leg test.** A message sent to an alias whose leg has retired:
   - is queued while the task can still produce the role;
   - is delivered to the next spawned same-role leg exactly once;
   - is rejected immediately, with no queued row, when the task is terminal;
   - never creates an agent, changes task status, or increments review rounds.
5. **Session cap test.** Alias traffic and queued messages do not change
   `CountLiveAgentsForUser`/`CheckSessionCap` behavior; only live `agents` rows
   count, and no message path spawns outside the existing guard.
6. **Discovery test.** `/agent_list` (or the approved worker-list surface)
   shows alias, task, role, and derived state (`live`, `queued`, `dormant`,
   `terminal`); historical dead leg ids are not presented as current workers.
7. **Envelope compatibility test.** The ADR-0018 envelope tests still pass
   unchanged. A name appears only in the authored token; `agent_inbox.agent_id`
   and outbox lineage store canonical ids; relaying an alias delivers inner
   text only.
8. **Collision/re-entry tests.** A human handle cannot be created over a
   resolving alias or an existing `agents.id` (and an alias/id cannot shadow a
   handle); an auto-mint collision suffixes deterministically without
   shadowing, and a keyless alias is always a valid `^[a-z0-9_-]{2,32}$` token
   (`<role>-<task8>`); an issue re-entry marks every old-task alias
   `resolves = FALSE`, inserts a resolving copy on the new task with the same
   token, role, and primary marker, and moves only `pending`
   `worker_messages` — the old task keeps non-resolving audit rows that the
   resolver ignores.
9. **Observability.** Every resolution records alias, task, role, disposition
   (live id / queued / expired / rejected), and a query exists for auditing
   pending and expired worker messages. Queue bounds and TTL are enforced and
   observable.
