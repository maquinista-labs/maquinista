# ADR-0035: Specular pilot — push-button model checking of the scheduler-claim and outbox-delivery seams

| | |
|--|--|
| **Status** | Proposed |
| **Date** | 2026-12-28 |
| **Deciders** | Otavio (repo owner) |
| **Scope** | In: offline Specular pilot on two bounded seams (task-scheduler claim, task-outbox delivery), trace validation against real engine rows, counterexample replay tests, shadow-mode bug report. Out: hand-written TLA+ maintenance, merge-gate wiring, Specular-as-harness productization, pipeline-lifecycle module (earns its own card after the pilot), UI tier. |
| **Depends on** | ADR-0005 (pipeline phases), ADR-0008 (turn-end contract — round caps are our fairness bound), ADR-0023 (promotion / single admission writer), ADR-0026 (scheduled tasks, engine-owned cadence) |
| **Related** | ADR-0031 (objective round-completion gates — same doctrine, different layer, no ordering dependency), ADR-0021 (task-worktree guest boundary — the pilot stays host-side), ADR-0033 (chain edges), `dbtest` harness |

## Context

External evidence (blog: "Specular — Push-Button Model Checking of Real-World Systems", muratbuffalo.blogspot.com, 2026-12-21; read 2026-12-28, sent by Otavio; no arXiv entry as of this writing): Specular is an open-source agentic pipeline (≈5.5K lines of Markdown skills + 24.8K lines of Python/shell/Java tooling, runs on Codex / Claude Code / Copilot CLI) that reads a repo in any language plus its docs, tests, issues, and commit history, and then:

1. **Grounded property identification** — infers safety invariants and liveness properties, each citing repo evidence (85.9% of inferred properties cite ≥2 artifact types; code alone yields only half the bugs — full artifacts 2x the yield).
2. **Per-module reference models, sliced** — one reference model per component, projected into 1-10 scenario slices that keep one mechanism in full detail and coarsen the rest. Slices only *remove* behavior, so a slice counterexample is a real reference-model behavior; the reference model is never checked directly, only trace-validated. The paper's failure case is exactly the monolithic alternative: on NVFlare, TLC burned 149M states in 30 minutes without getting past depth 14 — zero bugs — while 136 slices found 70.
3. **Automated trace validation** — instrument the code, capture real execution traces, step TLC through them. This is the anti-reward-hacking spine: the chain is Code ⊆ Model ⊆ Allowed. Loosen the model to accept traces ⇒ TLC flags illegal states; narrow the model to dodge a counterexample ⇒ trace validation rejects it. An agent's repair is always a judgment call that must re-pass both objective checks (converges in 2-5 iterations).
4. **Executable bug replay** — every reported bug ships as a test that fails on the real code, escalated through 4 levels (public APIs → sleeps → preconditions → forced thread timing); calling private functions, crafting illegal state, and changing logic are forbidden.

Results: 1,350 bugs across 89 projects in 9 languages, zero false positives; median counterexample 9 steps, p90 30; median bug age 3.2 years. Controlled eval: 194 bugs vs 106 for the same agent without TLA+ (the model checker finds the 88 the agent can't enumerate), $11.86/bug average with the conformance loop at 36.2% of cost and model generation only 6.2%. Production: Google (Spanner, Bigtable, Colossus), Apache Ozone (379 confirmed community-found bugs), Asterinas (61 bugs / 31 hours vs 4 person-months for 20 the manual way). The paper's own eval used GPT-6 Astra as primary agent and GLM-5.3 for replay.

Why this repo is a target, not a curiosity:

- **Maquinista is already state-machine-first** — and every guard is today an *unproven invariant*. The at-most-one-claimant rule is a `FOR UPDATE SKIP LOCKED` + unique-index pair (`internal/taskscheduler/taskscheduler.go:4`, `:444`, `:621`); at-most-once delivery is a claim + UNIQUE constraint (`internal/db/outbox.go:92`, `:119`; `internal/db/migrations/051_task_outbox.sql:13`; `internal/mailbox/mailbox.go:336`; fanout dedupe `internal/relay/relay.go:118-123`). Guarded done is a claim-checked SQL transition (`internal/db/queries.go:501-516`, reached host-side only — `internal/completion/completion.go:163,170`, `internal/agentspawn/agentspawn.go:105`). These are exactly the safety invariants Specular's step 1 would infer — and exactly the kind tests never exercise under adversarial interleavings.
- **Our real incident classes are interleavings, the paper's blind-spot category**: notify lost between LISTEN reconnects while the ticker poll sleeps (`internal/listener/listener.go:80-84`, backoff `:124`; dual path `internal/orchestrator/orchestrator.go:29,54`); a fixer committing while a reviewer leg syncs a stale PR head (`internal/pipeline/dispatch.go:447,489` reviewer, `:1824,1847` fixer); the pre-bind race at tier-3 spawn (`cmd/maquinista/spawn_topic_agent.go:200`); promotion admitting concurrently with the single admission writer (`internal/pipeline/bridge.go:517`).
- **The monolithic-model trap maps 1:1**: a task's full lifecycle (intake → promote → claim → build → review → re-review fixer → merge → done) is 20+ transitions — one big model would stall like NVFlare at depth 14. Per-module slicing is mandatory, and it is what Specular does by construction.
- **Doctrine alignment with ADR-0031**: we already decided objective gates over LLM judgment, unsound detectors never load-bearing, shadow-mode first. Specular is that same doctrine at model-checking granularity — every artifact the agent produces is pinned by an objective check, and the reported bug count is only as credible as the zero-false-positive replay bar. A tool whose headline metric is *zero false positives* is the rare external recommendation that matches our "a falsifiable gate is worse than none" rule instead of fighting it.
- **Fairness is already encoded, just not formalized**: round caps + watchdog backstop (ADR-0008) are precisely the bounded-fault/bounded-workload setup Specular's liveness slices want (timers unbounded, faults and workload bounded, fairness taken from the scheduling code).
- **Non-code artifacts**: we are rich (ADRs/, run-logs, Linear, AGENTS.md) — the paper says that doubles bug yield versus code-only.

Paper concept → repo seam map (receipts @ `aee1f9f`, 2026-12-28):

| Paper concept | Repo seam | Receipt | Verdict |
|--|--|--|--|
| Module: claim exclusivity (at most one live claimant per task) | task scheduler claim loop | `internal/taskscheduler/taskscheduler.go:4,444,621` | invariant asserted, unproven |
| Module: at-most-once delivery + claim + attempts | task outbox | `internal/db/outbox.go:92,119`; `migrations/051_task_outbox.sql:13`; `internal/mailbox/mailbox.go:336`; `internal/inboxecho/dispatch.go:86` | invariant asserted, unproven |
| Module: fanout dedupe | relay channel deliveries | `internal/relay/relay.go:118-123` (UNIQUE `(outbox_id, channel, user_id, thread_id)`) | invariant asserted, unproven |
| Module: PR-head monotonicity + guarded done | pipeline dispatch → completion | `internal/pipeline/dispatch.go:447,489,1824,1847,2209`; `internal/completion/completion.go:163,170`; `internal/db/queries.go:501-516`; `internal/agentspawn/agentspawn.go:105` | deferred to SP-2 (pilot earns it) |
| Liveness: notify-lost eventually caught by poll | listener reconnect backoff + orchestrator ticker | `internal/listener/listener.go:80-84,124`; `internal/orchestrator/orchestrator.go:29,54` | dual path exists, liveness unproven |
| Liveness: every claimed task terminates or parks | round caps + watchdog (ADR-0008), turn-end detection | `internal/monitor/turnend.go:184`; ADR-0008 | fairness source for slices |
| Promotion liveness (idle-fill admits p3) | promotion tick | `internal/pipeline/bridge.go:517`; ADR-0023/0033 | later card |
| Trace source | real task/outbox rows | read-only dump from the barceloneta engine DB | no fixture-only validation |

## Options Considered

| Option | What | Effort | Verdict |
|--|--|--|--|
| A | Status quo — happy-path tests + review + ADR-0031 gates | 0 | rejected: ADR-0031 gates check *artifacts at boundaries* (dirty tree, fake assertions); none of them explores interleavings across claim loops, notify/poll paths, and PR-head syncs. Tests hit expected paths — the paper's whole opening argument, and our run-log history agrees. |
| B | Hand-write TLA+/TLC models of the seams ourselves, spec-first | 2-4w | rejected: this is the paper's losing baseline — hand models drift as code evolves, need expert effort, and sit in the abstraction trap (too coarse misses the bugs, too fine stalls TLC). We would own model maintenance forever for two seams. |
| C | **Specular pilot: offline run on two bounded seams, shadow report, replay tests** | ~3-4d | chosen |
| D | Pilot straight on the full pipeline-lifecycle module (dispatch→review→fixer→done) | ~2w | rejected as first move: the biggest module with the longest startup path — precisely the NVFlare stall shape. Earn the pipeline module (SP-2) after the probe proves the toolchain on small seams. |
| E | Wire Specular's incremental CI mode into merge-gate profiles as a required leg | 5d+ | deferred (SP-4): only meaningful once the pilot shows non-vacuous properties and stable replays; a blocking leg on an unproven harness is exactly the ADR-0031 anti-pattern. |
| F | Productize Specular as a maquinista harness integration (model-check *other* repos as engine tasks) | 2w+ | deferred (SP-5): the carrot after C succeeds — same instinct as ADR-0009's product thinking, premature before the tool proves itself on our own code. |

## Decision

**D1 — Pilot is offline and bounded to two seams.** Run Specular against this repo with two modules only: (1) the task-scheduler claim (`internal/taskscheduler` — at-most-one claimant), and (2) task-outbox delivery (`internal/db/outbox.go` + migration 051 + mailbox/inboxecho claims — at-most-once delivery, dedupe, attempts exhaustion). Safety slices: claim exclusivity, delivery dedupe, UNIQUE-collapse behavior. One liveness slice per module: every claimed intent eventually delivers or exhausts attempts; notify-lost is eventually caught by the ticker poll — timers/retries unbounded, faults and workload bounded, fairness read from the scheduler/ticker code. Trace validation runs against a **read-only dump of real task/outbox rows** from the barceloneta engine DB — never against a hand-built fixture alone (the paper's 15%-FP lesson lives exactly there).

**D2 — Backend agents are house-routed; replay uses GLM.** Specular drives an agent CLI it already supports (Codex / Claude Code / Copilot CLI) with model calls routed through the house OpenRouter account; the replay leg runs on house GLM, matching the paper's own configuration (GLM-5.3 replay). This is a host-side tool invocation, not a code-work offload — the AGENTS.md worker policy is untouched.

**D3 — Nothing blocks CI.** No merge-gate leg, no required check (SP-4 deferred). Pilot outputs: reference models + slices + trace-validation harness + failing replay tests + a bug list with file:line receipts, delivered as a shadow report — ADR-0031's VG-2 pattern, applied to a new layer.

**D4 — The guest boundary holds.** The Specular run never becomes a task guest: it reads the repo and a Postgres dump as host-side tooling (same tier as `scripts/check_docs.sh`), gets no channel credentials, and spawns no pipeline agents. Replay tests it produces enter the repo as ordinary tests through the normal pipeline (dogfood: our own builder/fixer/reviewer rounds fix what the model checker finds).

**D5 — No hand-written models (rejects option B).** If the pilot succeeds, the models live with the trace harness in a sibling directory, regenerated on demand by Specular, never maintained by hand. If a model needs a manual edit to pass trace validation, that is a Specular bug report, not a maintenance task we accept.

**D6 — Pipeline module and everything else stay gated on the probe.** SP-2 (dispatch→review→fixer→done), SP-4 (CI leg), SP-5 (harness productization) exist as draft cards but mint and run only after SP-0/SP-1 clear the kill criteria below.

### What this is for

Prove or kill, at pilot cost, the claim that push-button model checking finds real interleaving bugs in the seams where we *already suspect* the bodies are buried (claim exclusivity, at-most-once delivery, notify/poll duality) — before spending anything on integration. Secondary: validate the zero-false-positive discipline on our stack; if it holds, the trace-validation harness becomes a candidate objective leg for the merge gate later (SP-4), extending ADR-0031's doctrine from artifact boundaries to behavior.

## Derived Cards

*Prefix `SP-` (Specular pilot). NOT minted until Otavio approves this ADR — draft listing only.*

### SP-0 — Probe: Specular on the task-scheduler claim seam (P1, do first, ~1d)
Install Specular; run module identification + property inference + slices + trace validation on `internal/taskscheduler` only. Success bar: ≥1 counterexample replayed as a deterministic failing test against current main, zero false positives. Falsifies the load-bearing assumption. Effort ~1d.

### SP-1 — Outbox-delivery module: safety + liveness slices (P1, ~1.5d)
Reference model + slices for claim exclusivity, dedupe, attempts exhaustion; liveness slice for notify-lost→poll-catch-up. Trace-validate against the barceloneta row dump. Effort ~1.5d.

### SP-2 — Pipeline-lifecycle module (P2, gated on SP-0/SP-1, ~2-3d)
PR-head monotonicity (fixer never builds on a stale head after sync), round-cap reachability (every task terminal or parked), guarded-done reachability. Effort ~2-3d.

### SP-3 — Replay tests land in CI + bug fixes via the pipeline (P2, ~1d)
Dogfood loop: counterexample tests committed, bugs filed and fixed as regular maquinista tasks. Effort ~1d.

### SP-4 — CI incremental mode + merge-gate objective leg (P3, deferred, ~1d+)
Only after SP-2 holds for two weeks without model drift; shadow-mode first per ADR-0031.

### SP-5 — Harness productization: model-checking as engine tasks (P3, deferred)
Option F — Specular jobs on *other* repos as maquinista tasks. Revisit with ADR-0009 framing.

Total pilot (SP-0+SP-1+SP-3): ~3-4 days, matching the paper's per-project effort profile (Asterinas: 31 hours including 37K lines).

## Effort Estimate

~3-4 days + review for the pilot. The biggest unknown is Go trace-instrumentation quality on our stack (tmux/PTY-mediated execution, Postgres-as-coordination-medium) — SP-0 probes exactly this in one day — not plumbing. Token cost expectation from the paper: $11.86/bug average, $204-475 per project; two seams ≈ $200-600 on house models. Against the manual baseline (4 person-months for 20 bugs at Asterinas), pocket change.

## Load-Bearing Assumption (falsify first)

*"Specular's agent can trace-instrument maquinista's Go code on our stack and replay counterexamples deterministically, and the inferred invariants for the scheduler-claim and outbox-delivery seams are non-vacuous."* SP-0 + SP-1 falsify or confirm this in ~2 days. Kill criteria: replay nondeterministic across 3+ retries; slices needing constant hand-repair (more than the paper's 2-5 converging iterations per bug); **any** false positive on current main — the zero-FP bar is the entire deal, one FP on real code kills option C and demotes Specular to reference reading.

## Revisit Triggers

- SP-0 replay fails on the Go/tmux stack ⇒ one retry on the pure-SQL seam (outbox claim via the `dbtest` harness, no PTY in the loop) before abandoning C.
- Token cost per bug > 3x the paper average on house models ⇒ shrink slices or upgrade the backend agent before continuing, not after.
- Specular ships unbounded TLAPS proofs (the blog's "what now" section) ⇒ reopen D5: an inductive invariant for at-most-one-claimant would graduate the scheduler seam from bounded checking to proof.
- Pilot holds two weeks without model drift ⇒ SP-2, then the SP-4 CI-leg decision with ADR-0031's shadow-mode-first discipline.
- ADR-0016 gate profiles land as config ⇒ SP-4's leg becomes a per-repo profile entry instead of code.
- The paper's results fail replication on our stack (FPs, vacuous properties) ⇒ archive models, keep any real replay tests, close this ADR; ADR-0031 gates stand alone.

## References

- Blog: Specular — Push-Button Model Checking of Real-World Systems, muratbuffalo.blogspot.com, 2026-12-21 (read 2026-12-28, sent by Otavio; no arXiv entry as of this writing)
- Receipts @ `aee1f9f` (2026-12-28): `internal/taskscheduler/taskscheduler.go:4,444,621`; `internal/db/outbox.go:92,119`; `internal/db/migrations/051_task_outbox.sql:13`; `internal/mailbox/mailbox.go:336`; `internal/inboxecho/dispatch.go:86`; `internal/relay/relay.go:118-123`; `internal/pipeline/dispatch.go:447,489,1824,1847,2209`; `internal/pipeline/bridge.go:517`; `internal/completion/completion.go:163,170`; `internal/db/queries.go:501-516`; `internal/pipeline/mergegate.go:499,594,615`; `internal/monitor/turnend.go:184`; `internal/agentspawn/agentspawn.go:105`; `internal/listener/listener.go:80-84,124`; `internal/orchestrator/orchestrator.go:29,54`; `cmd/maquinista/spawn_topic_agent.go:200`
- ADR-0005, ADR-0008, ADR-0016, ADR-0021, ADR-0023, ADR-0026, ADR-0031, ADR-0033; ADRs/README.md
