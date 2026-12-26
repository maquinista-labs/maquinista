# Ticket authoring — maquinista-ops

This is the in-repo source for the **maquinista-ops** ticket-authoring
section. It covers every active card class (machine and operator), the
target-repo pointer, registry authoring, per-repo review criteria, and where
the run-log lives. ADR-0016 is the decision record for the repo-generic
pipeline; ADR-0017 is the decision record for operator cards.

## Queue classes

Every active card on team MAQ carries exactly one **queue-class** label. The
label — not the column, not the issue type — decides who acts on it:

| Label | Queue class | Who acts | Bridge-claimable? |
|-------|-------------|----------|-------------------|
| `pipeline` | machine | implementor / reviewer / fixer / merger | yes |
| `heal` | machine | healer role at priority 7 (MAQ-221) | yes |
| `operator` | human | operator: walk a gate, decide, approve | **never** |

Machine cards (`pipeline` / `heal`) should also carry a defined priority
(never Linear "No priority"/0). Intake no longer rejects a priority-less
machine card — since MAQ-434 it self-heals the missing priority by claiming
at the default and recording an observation — but a real priority keeps the
queue ordering intentional. `operator` is mutually
exclusive with the machine labels: a card is either machine work or human
action, never both. Orthogonal metadata labels (`profile:*`, `plan-gate`,
`repo:<slug>`) do not change the queue class.

The full queue-class model and the watcher invariants live in
[`arch/pipeline.md`](../arch/pipeline.md#queue-class-labels-pipeline-heal-operator-adr-0017).
The shelf policy — which priorities admission may drain, p0's post-G2 meaning,
and the 24 h label+priority daily-triage contract (including the
`maquinista-backlog-triage` skill's not-runnable comment) — lives in
[`arch/pipeline.md` §Shelf contracts and daily triage](../arch/pipeline.md#shelf-contracts-and-daily-triage-g9).

## File a machine card

1. **Team / state.** File in team MAQ. Put it in `Todo` when the work is
   ready to be claimed.
2. **Label.** Add exactly one machine queue-class label: `pipeline` (normal
   implementation work) or `heal` (doctor/heal work). Never add `operator`.
3. **Priority.** Set a real priority (1–4, never "No priority"/0). Intake
   self-heals a missing priority by claiming at the default and recording an
   observation, so the card is not stranded — but the default is a hygiene
   fallback, not a substitute for intentional ordering.
4. **Repo pointer.** For a ticket targeting the deployment repo
   (maquinista), add no repo label — zero-friction, back-compatible. For a
   foreign repo, add one `repo:<slug>` label naming an entry in
   `MAQUINISTA_REPOS` (see below).
5. **Title.** Keep the normal `[MAQ-NN]` prefix and sentence/title case.
6. **Body.** State the concrete ask and acceptance criteria. The pipeline's
   implementor and reviewer read the ticket directly; prose workarounds for
   "which repo" are neither needed nor honoured — the label is the pointer.

## Target repo: the `repo:<slug>` label

ADR-0016 makes the target repo task data, not deployment config:

- **No label** → the deployment repo (`MAQUINISTA_TICKETS_REPO`, defaulting
  to the orchestrator's git root). This is the common case and is identical
  to pre-ADR behavior.
- **`repo:<slug>`** → the registry entry named `slug` in `MAQUINISTA_REPOS`.
  The slug is arbitrary operator-chosen text; it does not have to equal the
  GitHub repo name (though that is the obvious convention).
- **Missing/malformed/unknown slug** → the claim is **refused**, never
  guessed: the task lands `pending_approval` with one precise observation
  naming the slug. Add/fix the registry entry, then
  `maquinista requeue <task-id>` — for a worktree-less refused claim the
  requeue re-reads the registry, provisions the worktree, and only then
  returns the task to `ready`.

The worktree follows the house sibling convention per repo:
`<repoBase>.<slug>` (e.g. `~/code/maquinista.maq13`,
`~/code/arapuka.maq62`), branch `<slug>` (`maq62`), based on the registry
entry's `base` (default `origin/main`). The implementor therefore starts in
the right repo's worktree; no prose "clone outside maquinista" instruction
is needed.

## Registry authoring: `MAQUINISTA_REPOS`

The registry maps slug → `{path, base, gate, workspace_tmp_dir}`. It is
deployment config (inline JSON in the env value, or `@/path/to/file`):

```json
{
  "arapuka": {
    "path": "~/code/arapuka",
    "base": "origin/main",
    "gate": "none"
  }
}
```

Inline form (fixed at daemon start — edit then restart):

```sh
MAQUINISTA_REPOS='{"arapuka":{"path":"~/code/arapuka","gate":"none"}}'
```

File form (re-read per attempt — an edit lands without a restart):

```sh
MAQUINISTA_REPOS=@/etc/maquinista/repos.json
```

Fields:

- `path` (required) — the repo root sibling worktrees are provisioned from.
  It must be an existing git clone/checkout with an `origin` remote; a
  symlinked checkout is canonicalized before matching. `~/` expands.
- `base` (default `origin/main`) — the branch new task worktrees branch
  from. A configured base is authoritative: if it does not resolve, the
  claim fails loudly rather than silently choosing another branch.
- `gate` (default `go`; only `go` or `none`) — the merge-gate profile.
  `go` runs the build + touched-package test legs byte-identically to
  maquinista's own gate. `none` is the **explicit, loud** opt-out for a
  non-Go repo: it skips the Go-shaped legs, logs at claim and merge, and
  writes a task observation at claim so the opt-out is a visible per-task
  fact. It is per-repo operator config, never a global kill switch.
- `workspace_tmp_dir` (optional) — where this repo's throwaway gate clone
  and merge-up worktree land; empty falls back to
  `MAQUINISTA_WORKSPACE_TMP_DIR` → `os.TempDir()`.

Authoring recipe for a new foreign repo:

1. Clone the repo on the host where the orchestrator runs, with the bot's
   `gh` identity able to read it and push branches / open PRs. Keep the
   clone's `origin` pointing at the real remote.
2. Fetch the base branch (`git -C <path> fetch origin`), so `origin/main`
   exists.
3. Add the registry entry. Use `gate:"none"` for a non-Go repo (the only
   current alternative to the Go-shaped gate, and it is deliberate/loud).
   Prefer the `@file` form when operators will edit the registry without a
   daemon restart.
4. Restart the daemon if the registry is inline. (`@file` edits are picked
   up on the next read.)
5. File the ticket with `repo:<slug>` in `Todo`, a machine queue-class label,
   and a priority. The claim provisions the foreign sibling worktree.
6. If the slug is wrong, fix the registry and `maquinista requeue <task-id>`
   — do not hand-provision or SQL-patch the task.

## Per-repo review criteria: `MAQUINISTA.md`

The reviewer loads `MAQUINISTA.md` from the **task worktree root** (the
target repo's root) on every review round and injects it as **binding**
criteria. It is the per-repo way to add review rules the pipeline soul does
not know about.

- **Where:** `MAQUINISTA.md` at the foreign repo's root. Commit it to the
  repo's base branch so every task worktree starts with it. A branch that
  modifies the file is reviewed against its own proposal.
- **Size:** trimmed and capped at 4000 characters (a longer file is injected
  truncated with a visible marker). Keep it short and testable.
- **No file:** the common case — the review prompt simply ships without a
  criteria section. This is not an error.
- **Content:** imperative, checkable rules. Include any human-approval
  requirement explicitly (e.g. "changes touching `DOMAIN.md` require a
  visible human approval, otherwise escalate") — the reviewer treats such a
  criterion as a gate on its verdict.

Example for a Python foreign repo:

```markdown
# MAQUINISTA.md — repository review criteria

- Python changes must keep `pytest -q` green; no new network calls in unit
  tests, use fixtures/mocks.
- Any change touching `ops/` or a production deployment script requires a
  visible human approval on the PR; otherwise `VERDICT: needs_human`.
- Never weaken a threshold or delete a test to make a gate pass.
```

## Run-log placement

The run-log is pipeline process evidence stored in Postgres
(`task_run_logs`), captured exactly once by the guarded done transition.
It is **not** a ticket, and for foreign work it is **not** a maquinista PR.

- **Foreign task (the target repo is not maquinista):** ZERO maquinista PRs.
  The only deliverable PR lives in the target repo; the maquinista side is
  the `task_run_logs` row plus links (the row's `pr_url` points at the
  foreign PR). If a human merges the foreign PR, run
  `maquinista tasks mark-merged <task-id>`; that flips the task done and
  captures the row. Do not recreate the old "run-log-only PR" pattern
  (MAQ-62 / PR #68).
- **Native task (the target repo is maquinista):** the row is the source of
  truth; the deliverable code change keeps its normal code PR. Capture happens
  at the guarded done transition, then export the archive file with
  `maquinista runlog export <task-id>`, which writes
  `docs/run-logs/<date>-<issue>-<slug>.md` from the row
  (`--out`/`--force` available). The file is **generated** — never hand-edit
  it, and do not invent a separate run-log PR ceremony. Row and file cannot
  drift because the export writes the row's `body` verbatim.
- **Read paths:** `maquinista runlog list` / `show <task-id>` /
  `export <task-id>`; the reviewer's next prompt automatically receives a
  prior run-log row as context when a task re-enters review.
- **Archive policy:** existing `docs/run-logs/` files are a frozen archive.
  No backfill; new foreign work adds no file there.

## Operator cards

> **Machine cards are not operator cards.** A `pipeline` (or `heal`) card
> placed in `Todo` should also carry a defined priority (never Linear
> "No priority"/0). Intake self-heals a missing priority by claiming at the
> default (MAQ-434); a card with no machine queue label is still rejected,
> and the periodic watcher audit reports any such card already sitting in
> Todo.

An **operator card** is a Linear issue that asks a human to act — walk a
phase gate, make a decision, approve or merge something the machine cannot.
It is never machine-claimable.

1. **Team / state.** File in team MAQ and put it in `Todo` when the human
   action is ready to be picked up. It may sit there indefinitely — intake
   only ever claims `Todo + pipeline` or `Todo + heal`, so an operator card
   is invisible to the machine by design (ADR-0017).
2. **Label.** Add exactly one queue-class label: `operator`. Remove
   `pipeline` and `heal` if the card was copied from machine work. Never
   use an unlabeled card with a body disclaimer.
3. **Title.** Keep the normal `[MAQ-NN]` prefix and sentence/title case;
   name the human action, not the implementation.
4. **Body.** Make the **one-line ask the first line**, then the context
   needed to act. Keep the ask explicit and actionable.
5. **Relation.** Add a `blocks` relation from the operator card to every
   card whose progress depends on the human action (normally the gate/work
   card it gates). On the board the operator card is then the visible
   blocker; the gated card becomes free to proceed when the operator card is
   closed.
6. **Close it.** After the action, move the card to `Done` (or `Cancel` if
   obsolete) and leave a one-line outcome. The OC-2 watcher reads the state
   change as the closure event; an operator card left in `Todo` reads as an
   unpaid human debt.

**Where to look:** the dashboard **Operator** page (`/operator`) lists the
active operator cards oldest first — ID, title, Linear link, age, and the
last watcher event — from the local mirror. Its empty state, **"no human
action pending"**, means the machine is waiting on nobody. It is a read-only
view; close cards on the board.

### Operator card template

```markdown
Title: [MAQ-NN] <Human action>

Labels: operator
State:  Todo

**Ask:** <one line — the exact decision or action wanted>

**Why now:** <what it unblocks; link the gated card>

**Context:** <evidence, commands, runbook links>

**Done when:** <observable outcome>

Relation: blocks MAQ-XX (the gated card)
```

Example ask: `Run the P0 premise gate for the sandbox cutover and record
GO / NO-GO in this card.`

### Operator checklist

- [ ] exactly one queue-class label: `operator`
- [ ] no `pipeline` / `heal` label (mutually exclusive)
- [ ] one-line ask is the first line of the body
- [ ] `blocks` relation points at the gated card(s)
- [ ] closed to `Done` / `Cancel` once the human action is resolved

## Worked example: a foreign-repo ticket (arapuka)

Target: `otaviocarvalho/arapuka` (Python), a follow-up task that must not
produce a maquinista code PR.

**Registry** (`/etc/maquinista/repos.json`, referenced as
`MAQUINISTA_REPOS=@/etc/maquinista/repos.json`):

```json
{
  "arapuka": {
    "path": "~/code/arapuka",
    "base": "origin/main",
    "gate": "none"
  }
}
```

**Ticket** (Linear, team MAQ):

```markdown
Title: [MAQ-142] Add retry budget to the qwen4 parity gate runner

Labels: pipeline, repo:arapuka
Priority: High
State: Todo

**Ask:** Add a bounded retry (3 attempts, exponential backoff) around the
P4 evidence read in `ops/qwen4/parity_gate.py`; keep the verdict schema
unchanged.

**Acceptance:** `python3 -m pytest ops/qwen4/tests -q` green; a missing
artifact still yields NO-GO, never an unhandled traceback.
```

**What the pipeline does:**

1. Claim resolves `repo:arapuka` from the registry and provisions
   `~/code/arapuka.maq142` (branch `maq142`, based on `origin/main`), then
   claims the task `ready`.
2. The implementor works in that worktree and opens the deliverable PR in
   `otaviocarvalho/arapuka`. The reviewer loads arapuka's `MAQUINISTA.md`
   (if present) as binding criteria, plus the ticket.
3. The merge queue compares the worktree's `origin` with the PR's repo
   (R-05 guard); a match is required before rebase/CI/merge. `gate:"none"`
   means the Go build/test legs are explicitly skipped and logged; the
   independent review is the gate for this repo.
4. On done, exactly one `task_run_logs` row is captured with
   `repo_slug="otaviocarvalho/arapuka"` and `pr_url` pointing at the
   arapuka PR. There is no maquinista PR and no run-log file to export.
   If a human must merge the target PR, close the loop with
   `maquinista tasks mark-merged <task-id>` so the row lands.

## Audit — the anomaly invariant

An active card with **none** of `pipeline`, `heal`, `operator` is untyped:
invisible to intake and invisible to the operator queue. Audit the board
with the Linear filter

```
state is Todo AND labels none of (pipeline, heal, operator)
```

Expected result: **empty**. MAQ-60 was the historical counterexample — it
was retro-tagged `operator` and is the first live operator card. Re-run the
audit after filing or migrating cards; since OC-2 the anomaly guard makes
this check automatic — an untyped Todo card past the grace window is posted
to the Operator queue topic. The same audit flags a machine-labelled Todo
card with no priority that remains unclaimed; intake self-heals the missing
priority (MAQ-434), so persistence is a stall signal rather than a normal
rejection.
