# Outbox

Durable obligations: state transitions whose side effect must survive the
transaction that created them. A transition writes its row AND its owed
intent in one tx; a drainer executes the intents at-least-once and
idempotently. This is the house answer to "the write landed but the
consequence didn't" — crash-safe by construction, not by retry luck.

## The family

Three outbox-shaped tables, one pattern, three planes:

| Table | Plane | Producer | Drainer | Side effect |
|-------|-------|----------|---------|-------------|
| `agent_outbox` | message | agents (assistant turns) | relay (`internal/relay`) | fan-out to `channel_deliveries` + `[@mention]` inbox rows |
| `channel_deliveries` | message | relay fan-out | dispatcher (`internal/dispatcher`) | Telegram API send |
| `task_outbox` | work | `applyVerdict` (pipeline), same tx as the status transition; `internal/completion` (MAQ-303 guest `pr_create` envelopes), own tx | outbox drainer (`internal/pipeline` `RunOutboxDrain`) | open/adopt the task's PR (`open_pr`, `guest_open_pr`) |

`agent_outbox`/`channel_deliveries` carry messages between planes;
`task_outbox` carries an *obligation* the work plane owes the outside
world. Same mechanics, different payload.

## House pattern (checklist)

Every outbox in the family has all seven:

1. **Table** — `id`, producer key (`task_id`), `kind`, `status`
   (`pending`/`running`/`done`), `attempts`, `payload` JSONB,
   `created_at`/`claimed_at`/`done_at`. FK to the owning row with
   `ON DELETE CASCADE` — the obligation dies with its subject.
2. **INSERT trigger NOTIFY** — `pg_notify('<table>_new', <key>)` after
   insert (migration 004 style), so the drainer wakes on the fast path.
3. **Drainer with poll fallback** — `LISTEN` + `WaitForNotification`
   with a `PollInterval` timeout; a missed NOTIFY (reconnect, restart)
   is caught on the next tick, and the poll is also the post-restart
   catch-up.
4. **`FOR UPDATE SKIP LOCKED` claim** — `SELECT DISTINCT ON (task_id) ...
   ORDER BY task_id, created_at FOR UPDATE SKIP LOCKED` inside
   `UPDATE ... SET status='running', claimed_at=now()`: oldest-first,
   per-key single-flight, concurrent drainers skip locked rows.
5. **`attempts` column** — every failure increments and re-parks
   (`status='pending'`); the cap is the escape hatch, not a crash loop.
6. **Idempotency key** — a deterministic value the side effect can be
   checked against before it fires (`task_outbox`: the task's git branch,
   resolved via `git.CurrentBranch`; adopt an existing PR by head — or by
   the ticket key in title/body, MAQ-318 — before creating one). A retried
   intent must never double-execute.
7. **Stale-guard before the side effect** — re-read the subject row at
   claim-execution time; if the obligation is gone (subject deleted,
   state moved on, effect already recorded), complete the intent
   terminally and touch nothing.

Plus the **escape**: once `attempts` exceeds `MaxAttempts`, park the
subject (`pending_approval` + reason in `task_context`) and terminalise
the intent. A permanently failing effect degrades to a human-visible
card, never an infinite retry.

## MAQ-320: the ghost-card fix

`applyVerdict` landing a task in `ready_to_merge` used to owe its PR to a
separate leg (spawn + `gh pr create`). A spawn failure or a daemon restart
between the two left a **ghost card**: `ready_to_merge` with `pr_url
NULL`, approvals consumed against a card the merge leg never sees. The
fix is layering, not retry:

- `applyVerdict` inserts the `open_pr` intent **in the same tx** as the
  status flip (`uq_task_outbox_live` partial unique index on
  `(task_id, kind) WHERE status IN ('pending','running')` makes the
  enqueue idempotent; `applied=false` raced rows never reach it).
- `RunOutboxDrain` claims and executes: stale-guard → resolve branch →
  delivery gate (MAQ-350: `CheckDelivery` fetches origin and requires
  `origin/main..<branch>` plus the three-dot diff to be non-empty; an
  empty artifact fails the intent BEFORE adopt/create, so the drainer
  cannot record a URL for work that never left the guest) — since
  MAQ-367 an empty artifact is a **re-dispatch**, not a retry: the
  approval was a verdict on a tree that does not exist, so the drainer
  flips `ready_to_merge → ready` (clearing the claim/PR state) and
  completes the intent, letting the task scheduler mint a fresh
  implementor. Three such re-dispatches on one task exhaust the budget
  and park `pending_approval` instead of looping →
  adopt-first (`gh pr list --head`) → key match (`gh pr list` filtered on
  the bracketed `[MAQ-n]` carrier in title/body, MAQ-318) → else create
  (`gh pr create --head`, title normalized to sentence case and prefixed
  with `[MAQ-n]` when the task title lacks it, so the created PR is itself
  key-matchable; the body is rendered from the repo's
  `.github/pull_request_template.md` with `## What?` / `## Why?` and the key
  cited — MAQ-363) → record
  `pr_url`/`pr_state` with `SetPRUrl`'s exact guarded, state-aware
  semantics — a task already in `ready_to_merge` keeps that status
  (MAQ-325 made the template state-aware — PR #117, on main. Until
  MAQ-326 this drainer replica still took the review flip, framed as
  MAQ-320's "PR-exists → re-review" — a rationale that never applied
  here: the stale-guard completes any intent whose task is not
  `ready_to_merge`, so every PR the drainer records belongs to a task
  already approved. MAQ-326 — finding B — closes the divergence,
  restoring full parity: guarded UPDATE, exactly-once notify, AND status
  semantics. The replica is duplicated because `internal/tools/tasks`
  imports `internal/pipeline`; importing back would be a cycle, so both
  copies MUST move together) → complete.
  The key match exists because head-branch equality alone misses PRs a
  role opened from its own branch name (the MAQ-293 incident: the
  healer's `maq293-orphan-sweep` against task branch `maq293` was
  invisible, so the merge queue never saw it); a key-lookup gh failure
  is logged and skipped, never fatal — the create fallback must still
  run for branches that legitimately have no PR. Since MAQ-485 every
  adopted/created URL is parsed before recording: a non-positive PR number
  (`/pull/0`) fails the intent loudly instead of poisoning the task row.
- **`guest_open_pr` (MAQ-303)** — the second kind, sanctioned by §How to
  extend #1: the VM completion channel's `pr_create` envelope enqueues it
  (internal/completion, own tx, payload = envelope title/body via
  `db.GuestPROptions`). The drainer branch differs from `open_pr` in
  exactly two ways: the stale-guard gates only on the task existing and
  pr_url empty (the requesting guest agent still HOLDS the claim — any
  status is legitimate), and the record leg is `db.RecordGuestPRURL` —
  guarded, only-if-empty, **no status flip** (a claimed task surfacing as
  `review` would let the dispatch pass mint a reviewer against a working
  implementor; the agent's `done` envelope completes the task). The same
  record guard rejects a non-positive pull number (MAQ-485), and the done
  envelope validates its PR before `MarkDone` so a corrected retry can land.
- `ReadyToMergeWithoutIntent` is the invariant probe: any
  `ready_to_merge` task without a live `open_pr` intent is a ghost.
  Since MAQ-326 it is also enforced: the dispatch loop's
  `readyIntentBackfillPass` mints the missing intent for any ghost
  (tasks that landed under a pre-MAQ-320 binary), so the standard drain
  discharges the obligation instead of the state waiting for a human.
- A pre-existing NOPR stint — approved, no PR, no delivered branch —
  heals through the same path: backfill (when needed) mints the intent,
  the drainer's delivery gate refuses it, and `redispatchUndelivered`
  returns the task to `ready`. That is the MAQ-367 self-heal: a
  first-token stall / lost guest tree is infrastructure, not a merge
  verdict.

## When to extend

Add an outbox when **a state transition's side effect must outlive its
tx** — i.e. the consequence can be lost to a crash between the write and
the effect, and replay must be safe.

Do NOT add one when:

- the fanout is already covered — message-plane delivery is
  `agent_outbox`/`channel_deliveries`; don't reinvent it per-producer;
- it's a one-shot CRUD write with no consequence that can be lost —
  an outbox row for a write that has no owed effect is ceremony.

## How to extend

1. **New kind on `task_outbox`** (same producer/consumer domain): reuse
   the claim/complete/fail legs in `internal/db/outbox.go` and add a
   branch in `runIntent` (`internal/pipeline/outbox.go`). The stale-guard,
   attempts cap, escape, and single-flight come for free.
2. **New table + trigger + drainer** only when the producer or consumer
   domain differs (e.g. a second work-plane obligation family). Copy the
   seven-point checklist above; mirror `internal/relay` for the loop and
   migration 004 for the trigger.
3. Architecture-zero rules — never violate these when extending:
   - **per-task single-flight** — one live intent per (task, kind);
     claims are `DISTINCT ON (task_id)` + `SKIP LOCKED`;
   - **deterministic idempotency key** — the side effect is checked
     against a value derivable from the subject, never a random token;
   - **stale-guard before side effect** — the subject row is re-read at
     execution time; moved-on subjects complete the intent untouched;
   - **terminal after max attempts** — the escape parks the subject and
     done's the intent; no infinite retry;
   - **never edit existing migrations** — new schema is a new numbered
     file (`051_task_outbox.sql` was the last at write time).
4. **Update `arch/` in the same PR** — this file, plus rows in
   `arch/database.md` (NOTIFY channels + key tables) for any new channel
   or table.

## TODO

- [ ] `merge_queue` re-drive after a parked escape (currently the task
  waits for a human; a re-approve re-enqueues via `uq_task_outbox_live`)
- [ ] metrics: intent age at claim, attempts distribution, escape rate