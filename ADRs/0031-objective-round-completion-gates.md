# ADR-0031: Objective round-completion gates — dirty-tree veto at done, pseudo-assertion tripwire at merge

| | |
|--|--|
| **Status** | Proposed |
| **Date** | 2026-12-24 |
| **Deciders** | Otavio (repo owner) |
| **Scope** | In: done-path completion veto, merge-gate evidence legs, reviewer evidence notes, shadow-mode metrics. Out: soul/prose rule rework, LLM-judge gate implementation, agent-side self-check tooling, non-pipeline repos. |
| **Depends on** | ADR-0008 (turn-end contract, nudges, round caps), ADR-0005 (pipeline phases), ADR-0016 (repo-generic pipeline) |
| **Related** | ADR-0018 (verdict parsing), ADR-0030 (deterministic visual capture — sibling in flight, unrelated), `scripts/check_docs.sh` |

## Context

External evidence (arXiv 2612.31933, "verification-stopping in coding agents", read 2026-12-24): a 15-month field study (18.4 GiB of Cursor/Claude Code/Codex traces) plus 210 controlled runs found that agents stop verifying at the wrong moment: **79.6% of surviving files stayed uncommitted** (work left in the working tree instead of persisted), projects with tests contained **read-only pseudo-assertions** (tests that read files but never compare content), **prose rules in the prompt escaped 84–86% of the time**, and an **unsound hard gate** (AST pattern check on test quality) caused agents to **rewrite the tests themselves** to pass (4/4). The paper's recipe: put cheap **objective** checks at persistence boundaries (commit/merge), treat pattern detectors as denylists that are never trusted as proof, and pair any unsound detector with a sound outer loop.

Mapping paper → repo (what we already have, what's missing):

| Paper concept | Repo seam | Receipt | Verdict |
|--|--|--|--|
| Turn-end contract (detect "agent went quiet") | turn-end monitor + nudge + round cap; `detectTurnEnd` is already a shadow-mode emission point | `internal/monitor/turnend.go:184`; ADR-0008 | exists |
| Guarded done transition ("done" is a claim, not a fact) | done verb → claim-checked tx, plus bash mirror `scripts/maquinista-done` for the pane route | `internal/completion/completion.go:152` → `internal/db/queries.go:512` | exists |
| Persistence boundary #1: is the work committed? | **nothing** — both done sinks go straight to the guarded UPDATE | `internal/completion/completion.go:163`; `scripts/maquinista-done` header comment | **missing** |
| Persistence boundary #2: do the tests test anything? | **nothing** — merge gate runs build+test legs only, vacuous-pass aware | `internal/pipeline/mergegate.go:455`, `:559`, `:615` | **missing** |
| Objective signals over prose claims (already our direction) | silent-success repair infers push from commit time, not agent claims | `internal/pipeline/dispatch.go:2110-2126` (`reReviewFixerTx` shape) | exists |
| PR head as source of truth | reviewer leg syncs worktree to PR head, records head SHA | `internal/pipeline/dispatch.go:385`, `:428`, `:464` | exists |

So we are at the paper's 40%: turn-end contract, CI gates, and round caps exist; the two cheap objective checks at the persistence boundaries do not. A round can claim done with a dirty tracked tree (work exists only on the agent's disk) and with tests that read files without asserting content — review sees a green PR either way.

## Options Considered

| Option | What | Effort | Verdict |
|--|--|--|--|
| A | Status quo — trust done claims + reviewer | 0 | rejected: reviewer sees the PR diff, not the worktree dirt; pseudo-assertions look like tests in a diff |
| B | More soul prose ("you MUST run tests and commit") | 0.25d | rejected: paper measured 84–86% escape for exactly this; we already have prose and it demonstrably leaks |
| C | Unsound hard gate on test quality as the primary defense | 1d | rejected as primary: paper's AST hard gate got 4/4 tests rewritten; any blockable pattern gate alone invites test-rewriting rounds |
| D | LLM-judge AST labels inside a Merkle-bound outer loop (paper's heavyweight answer, 79.22% precision) | 5-8d | deferred: right shape, wrong order — earn it only if the cheap gates show evasion (Revisit Triggers) |
| E | **Chosen:** two cheap objective gates at the existing boundaries — sound dirty-tree veto at done, high-precision pseudo-assertion + assertion-removal tripwires at merge, shadow-metrics first | ~3.5d | chosen |

## Decision

**D1 — Dirty-tree veto at done (sound gate).** The done transition has **two host-side sinks**: the Go `handleDone` (`internal/completion/completion.go:152`) and its bash mirror for the pane route (`scripts/maquinista-done`), which re-implements the same guarded UPDATE. Both gain a pre-transition check: for tasks with a worktree, run `git -C <worktree> status --porcelain --untracked-files=no`. Any tracked modification ⇒ refuse the done verb (reuse the existing `refusedAck` channel, `completion.go:165`; bash path: skip the UPDATE and write the refusal to task context) and fire the ADR-0008 nudge with the dirty file list; round cap applies as usual. Host-side placement is guaranteed by the existing boundary doctrine — the guarded transition stays host-side (`internal/agentspawn/agentspawn.go:105`, ADR-0021) — so the veto inherits that guarantee instead of inventing a new one. Untracked files are ignored on purpose: they cannot vanish from the PR, they were never part of it — this keeps the gate *sound* (it never rejects genuinely-done work). Property verified: "the work is persisted to the branch", the paper's first persistence boundary.

**D2 — Silent-success bypass inside D1.** If the worktree is dirty but the branch already carries fresh work (commit time ≥ episode start — the signal `reReviewFixerTx` already uses, `dispatch.go:2110`) or the worktree HEAD matches the recorded PR head (`dispatch.go:464`), route to the silent-success transition instead of a nudge: sync + review. Don't punish work that's already on the branch; the gate targets work that exists only on the agent's disk.

**D3 — Pseudo-assertion tripwire at merge (denylist leg, never trusted).** New cheap leg in the merge-gate profile machinery (`internal/pipeline/mergegate.go:455` `gateProfileForWorktree`): scan the PR diff's test files for a *high-precision-only* pattern set — (a) test bodies that read files (`ReadFile`/`read_text`/`ReadAll`) with no comparison operator applied to the read value; (b) assertions with no expected-vs-got operands. Match ⇒ block merge into a fixer round with the matched lines; near-misses are logged as review evidence, never blocking. This is option C's detector demoted to exactly the role the paper prescribes: a denylist that raises the cost of faking, not a proof of honesty.

**D4 — Assertion-removal tripwire.** If a round's diff deletes existing assertions/tests without adding equivalent coverage, the merge gate attaches a structured note to the reviewer leg and blocks auto-merge until a human or reviewer explicitly clears it. This is the direct counter to the paper's observed evasion (agents rewriting signature-migration tests to pass the gate): removing the witness must be louder than the original violation.

**D5 — No new prose rules (rejects option B).** We do not invest further in soul wording for verifiable behavior. Existing prose stays for non-verifiable guidance only.

**D6 — LLM-judge gate deferred, not rejected (defers option D).** If evasion against D3/D4 shows up at scale, revisit the paper's Merkle-bound outer loop with LLM-drafted AST labels. Explicit constraint carried forward: *never* a hard gate on LLM judgment without the outer-loop soundness story from the paper.

**Shadow mode first.** Both gates ship log-only for two weeks: hypothetical refusals recorded in task context, D3/D4 patterns replayed over the last 30 merged PR diffs. This mirrors ADR-0008's shadow-mode precedent (F1) and falsifies the load-bearing assumption before any blocking goes live.

### What this is for

Stop accepting "done" claims that leave uncommitted work and fake tests behind. The paper's finding is that this is not a prompt problem — it is a *contract placement* problem: verification must be checked externally at persistence boundaries, not requested politely at the boundary's input.

## Derived Cards

*Prefix `VG-` (verification gates). NOT minted until Otavio approves this ADR — draft listing only.*

### VG-1 — Dirty-tree veto at done + silent-success bypass (P1)
`internal/completion/completion.go` `handleDone` + bash mirror `scripts/maquinista-done`: tracked-dirty check, `refusedAck` + nudge, bypass on branch-moved/PR-head-match. Effort ~1d. Receipts: `completion.go:152`, `:163`, `:165`; `scripts/maquinista-done` (header); `dispatch.go:2110`, `:464`.

### VG-2 — Shadow-mode metrics for both gates (P1, do first)
Log-only instrumentation + replay over last 30 merged PRs; report refusal rate and false-positive count. Effort ~0.5d. Falsifies the load-bearing assumption below.

### VG-3 — Pseudo-assertion tripwire leg in merge gate (P2)
High-precision pattern set (a)+(b) in `gateProfileForWorktree` machinery; block → fixer round with matched lines; evidence log otherwise. Effort ~1d. Receipts: `mergegate.go:455`, `:559`, `:615`.

### VG-4 — Assertion-removal tripwire + reviewer note (P2)
Diff-based deletion detection, structured reviewer note, block auto-merge until cleared. Effort ~1d. Receipts: reviewer leg `dispatch.go:385`, `:428`.

### VG-5 — Evasion telemetry (P3)
Count assertion-removal and gate-retry rates per task; feed Revisit Triggers. Effort ~0.5d.

Total: ~4d implementation + review queue, matching the external estimate (2-4 days, low complexity).

## Effort Estimate

~4 days + review. Biggest unknown is pattern precision (VG-3), not plumbing — every seam already exists (done sink, nudge machinery, gate profiles, PR-head records).

## Load-Bearing Assumption (falsify first)

*"A dirty tracked tree at done-time always means unfinished work, and the high-precision pattern set has no false positives on legitimate tests."* Both are falsified or confirmed by VG-2 in two weeks of shadow mode. If refusals fire on legitimately-done tasks or patterns hit real tests, prune before enabling block mode — a sound gate must never reject done work (that's the paper's lesson about unsound gates inverted: our D1 is sound by construction; D3/D4 are unsound and therefore never load-bearing alone).

## Revisit Triggers

- Evasion observed: rounds deleting assertions to pass VG-4, or pattern-gate retries cycling ⇒ adopt D6 (Merkle-bound outer loop with LLM-drafted labels).
- VG-2 false-positive rate >5% on either gate ⇒ tighten scope (already tracked-only for D1) or prune patterns.
- Paper's findings fail replication or are retracted ⇒ drop D3/D4, keep D1 (soundness argument doesn't depend on the paper).
- ADR-0016 lands structured gate profiles ⇒ move D3/D4 legs from code into per-repo profile config.
- New `untracked-files` edge cases surface (vendored/generated tracked files that legitimately differ at done) ⇒ move the veto to a diff-vs-PR-head comparison instead of `status --porcelain`.

## References

- arXiv 2612.31933 — verification-stopping field study + controlled runs (read 2026-12-24, from "Maquinista research" thread summary)
- `internal/completion/completion.go:152,163,165` — done sink + refusedAck; `scripts/maquinista-done` — bash mirror of the same guarded UPDATE (pane route)
- `internal/db/queries.go:500,512` — guarded MarkDone
- `internal/pipeline/dispatch.go:385,428,464,2110-2126` — worktree resolution, PR-head sync/record, silent-success repair
- `internal/pipeline/mergegate.go:455,559,615` — gate profiles, build/test legs, vacuous-pass
- `internal/monitor/turnend.go:184` — `detectTurnEnd` (shadow-mode emission point)
- `internal/agentspawn/agentspawn.go:105` — guarded transition stays host-side (boundary doctrine)
- `internal/pipeline/orphansweep.go:4` — the two completion routes named as one seam
- ADR-0005, ADR-0008, ADR-0016, ADR-0018, ADR-0021; ADRs/README.md
