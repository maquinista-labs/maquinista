# Operator cards — ticket authoring (maquinista-ops)

An **operator card** is a Linear issue that asks a human to act — walk a
phase gate, make a decision, approve or merge something the machine cannot.
It is never machine-claimable. This is the in-repo source for the
maquinista-ops ticket-authoring section; ADR-0017 §1 is the decision record.

The full queue-class model (`pipeline` / `heal` / `operator`) is described in
[`arch/pipeline.md`](../arch/pipeline.md#queue-class-labels-pipeline-heal-operator-adr-0017).
The short version: every active card carries exactly one queue-class label,
and `operator` is mutually exclusive with the machine-claimable labels.

## File an operator card

> **Machine cards are not operator cards.** A `pipeline` (or `heal`) card
> placed in `Todo` must also carry a defined priority (never Linear
> "No priority"/0). Intake's validator rejects a card missing either the
> machine queue label or the priority, and the periodic watcher audit reports
> any such card already sitting in Todo.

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

## Template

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

## Checklist

- [ ] exactly one queue-class label: `operator`
- [ ] no `pipeline` / `heal` label (mutually exclusive)
- [ ] one-line ask is the first line of the body
- [ ] `blocks` relation points at the gated card(s)
- [ ] closed to `Done` / `Cancel` once the human action is resolved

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
to the Operator queue topic.
