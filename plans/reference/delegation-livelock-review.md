# Reference: Delegation-induced livelock in agent harnesses (arXiv 2612.09306)

> Reviewed 09/12/2026 against maquinista `origin/main` @ `1e45c6a`.
> Companion paper: "Livelock in the Agent Harness: Delegation-Induced Liveness
> Failure in LLM Systems" — Mohammad Hasan, Aciful Khan, Hadi Rashid,
> Md Motasim Billa, Shafkat Islam, Mariofanna Milanova (cs.CR + cs.AI,
> submitted 2026-12-06; code + gold-standard trial data public). Read this
> before touching termination, round-cap, or watchdog logic in
> `internal/pipeline/dispatch.go`.
>
> **Status**: research note, **not an ADR**. It records a threat/defense
> analysis and an adoption verdict. If promoted to `ADRs/` it takes the next
> free number (0022 candidate as of 09/12 — verify both `ADRs/` listings at
> promotion time per the ADR numbering law; siblings merge ADRs
> concurrently).

## What the paper shows

An agent harness that gates termination on a threshold reported by an
external delegation channel can be trapped in a **livelock**: the agent keeps
working, every response looks valid, and the exit condition never fires until
the budget burns. The attacker needs no model access, no system prompt, and
no instruction injection — only control of one channel's confidence score.

Formal frame: agent A = (H, π, C, D). The completion criterion reads
confidence and nothing else, C(v_k) = c_k, terminate iff c_k ≥ τ (τ = 0.90).
C is stateless: "these systems evaluate completion per-response without
checking whether the sequence of responses is converging." The adversarial
channel holds every response schema-valid with c_k ∈ [0.83, 0.89] (ϵ_A = 0.07)
— "a compromised delegation endpoint is indistinguishable from a slow or
uncertain benign one under any per-response content check."

Measured effects (five open models × two channels, N = 3196 benign / 3063
adversarial episodes, B = 5):

- Pooled liveness-failure rate 4.60% → 41.79%.
- **Controller enforcement is the dominant driver**: AILD (their
  attack-minus-benign metric) jumps ~65 points at the enforcement boundary
  (9.83% → 74.85% at neutral framing, 16.78% → 83.45% at conservative
  framing); risk framing adds only 7–9 points. Enforced termination — the
  epistemically rigorous configuration — is the most attackable one.
- Under enforcement, every observed normal exit came from the agent NOT
  consulting the adversarial channel (routing elsewhere, or answering
  without retrieving). "The attack requires the agent to delegate to the
  adversarial channel."

Defenses, ranked by their results:

- **Budget cap** (B′ < B): "bounds resource consumption but does not restore
  epistemic resolution"; results call it "ineffective on both channels" and
  it worsens several cells. Exits by exhaustion, not convergence.
- **Early abort** (stagnation rule, w=2, δ=0.02): consistently reduces AILD,
  but exits on "a stagnation guess".
- **D-MTD** (their proposal) stacks three controller-level mechanisms:
  (1) **channel rotation** — no immediate reuse, so an attacker owning one
  channel in a pool of |𝒟| controls 1/|𝒟| of steps; (2) **threshold
  perturbation** — τ_t ~ U(τ−ϵ_D, τ+ϵ_D), honestly reported as "a minor
  contributor" against ϵ_A = 0.07; (3) the same stagnation rule. Result:
  0.0% AILD at enforced regimes on the URL channel for all four
  defense-evaluated models; on RAG it ties early abort on AILD (0.0–17.5%
  residual) but restores **task success** (77.4% vs 61.6% correct exits),
  because rotation changes the evidence the agent answers from. Cost: ≈9
  points of benign RAG task success, absent on URL.

Honest tails (their limitations): two fixed task instances per channel under
greedy decoding; non-adaptive attacker; the adversarial URL endpoint's path
contains the word "attacker" and endpoint choice was never logged; D-MTD's
three components never ablated separately; "strong empirical liveness
restoration but not a formal guarantee"; one of six models (Qwen3-4B) never
engaged the adversarial endpoint and is reported separately.

## The maquinista mapping

The review loop is a delegation channel with a stateless, enforced,
schema-valid completion criterion — the paper's γ=1 configuration — with no
adversary, but the same degradation signature. Receipts from `origin/main` @
`1e45c6a`:

| Paper concept | Maquinista seam | Receipt | Verdict |
|---|---|---|---|
| Completion criterion C(v_k)=c_k, stateless, schema-valid-or-reject | Verdict regex parses nothing but the final `VERDICT:` line | `internal/pipeline/dispatch.go:82-83` | structural twin |
| γ=1 enforcement (rejects any exit below threshold) | "TERMINAL ACTION — the round ends ONLY on verdict delivery" | `internal/pipeline/dispatch.go:648-662` | we are γ=1 by design |
| Adversarial channel: valid-looking, never converges | Malformed-verdict reviewer: reply never ends with a well-formed verdict; harness waits | `internal/pipeline/dispatch.go:764` ("waiting for a well-formed one") | no-adversary twin: degradation alone produces the signature |
| Budget cap B′ (measured ineffective at restoring progress) | `MAQUINISTA_REVIEW_ROUNDS_MAX` default 3, atomic CASE → `pending_approval` | `internal/pipeline/dispatch.go:180`, `dispatch.go:860` | present — and better than the paper's: exhaustion lands in a terminal human state, not a silent exit |
| Early abort / stagnation termination | Watchdog parks agents with zero outbox freshness | `internal/pipeline/dispatch.go:284` (MAQ-31) | already live |
| D-MTD channel rotation | Fresh rounds mint the same reviewer role and model; the knob exists but no policy uses it | `internal/agentspawn/agentspawn.go:68-71,286-287` (`ModelOverride` → `MAQUINISTA_PI_MODEL`); re-open path `internal/pipeline/reround.go` (MAQ-319) | knob present, rotation absent |
| D-MTD threshold perturbation | Binary verdict — no confidence channel exists | — | no honest analog; criteria relaxation rejected (see Options) |
| AILD: task-success vs liveness separation | No metric distinguishes round-cap exhaustion from a genuine `request_changes` verdict | `tasks.review_rounds` + status only | **gap → Option B** |
| CI-churn budget cap (merge attempts) | `MAQUINISTA_MERGE_ATTEMPTS_MAX` default 5 | `internal/pipeline/merge.go:105,116` | same class, same bound |

## Options Considered

| Option | What | Effort | Why / why not |
|---|---|---|---|
| A. Document and accept the risk | This note only, no code | 0 | Rejected as the whole answer: the paper's central result is that enforced termination without a liveness defense is the worst cell, and we currently cannot measure our exposure |
| B. AILD-style observability (adopt) | Persist a review-loop exit reason (verdict delivered / round-cap exhausted / watchdog parked) at the state transition, plus a falsifier query over recent tasks | ~0.5 day | Zero behavior change; falsifies the load-bearing assumption before any defense work; the transition site already knows which branch fired |
| C. Reviewer rotation on stagnation (park) | On round-cap exhaustion, one extra round re-dispatched with a different model via the existing `ModelOverride` before falling to `pending_approval` | ~1 day | The paper's only defense that reached 0.0% AILD; parked until B shows the failure mode is real; `reround.go` is the natural hook |
| D. Full D-MTD (reviewer pool + criteria perturbation) (reject) | Pool of reviewers with per-round randomized acceptance-criteria relaxation | multi-day | Rejected: no adversary in our threat model, and criteria relaxation trades review rigor for liveness — the paper's own defense works because their attacker doesn't corrupt answers, but for us relaxing the gate to force termination is us degrading it |

## Decision

Adopt **B** now; park **C** behind the falsifier; reject **D**. The round cap
stays as is — the paper proves a budget cap cannot restore progress, but ours
does something theirs doesn't: exhaustion lands in `pending_approval`, a
terminal human-reviewable state, so the pipeline is a *bounded* livelock.
The watchdog already provides the stagnation rule. What this paper adds:

1. The measurement split AILD teaches — separate "reviewer made progress
   demands" from "reviewer never converged" — which our state machine
   records today only implicitly (via which CASE branch fired).
2. The rotation lever, already half-built (`ModelOverride` + `reround.go`),
   to arm only if the falsifier shows real stagnation volume.
3. The design law, which maquinista already obeys structurally: liveness is
   a property of the harness state machine, not of the model's willingness
   to stop — termination lives in `dispatch.go`, and the model's only exit
   is the verdict the harness chooses to parse.

## If promoted — task checklist (DL- prefix, mint only on Otavio's ok)

- [ ] **DL-00** (falsifier, gate for everything else): query `tasks` over the last 30 days and classify review-loop exits: verdict delivered (approve / request_changes / needs_human), round-cap exhaustion (`pending_approval` with `review_rounds >= max`), watchdog park. Volume of the last two classes decides whether C ever gets built.
- [ ] **DL-01**: persist the exit reason at the guarded UPDATE (`dispatch.go:860` already knows which branch fired) — new column via the migration ADD law, no backfill rewriting.
- [ ] **DL-02** (gated on DL-00): rotation policy — one extra round with `ModelOverride` ≠ default on stagnation before `pending_approval`, hooked in `reround.go`.
- [ ] **DL-03**: doctor check adjacent to MAQ-321 — alert when the round-cap-exhaustion rate crosses a threshold.

## Effort Estimate

| Item | Effort |
|---|---|
| DL-00 falsifier query | 0.25 day |
| DL-01 exit-reason persistence | 0.5 day |
| DL-02 rotation (gated on falsifier) | 1 day |
| DL-03 doctor check | 0.25 day |
| **Total (B now)** | **~0.75 day**; full chain 2 days |

**Load-bearing assumption to falsify first**: that reviewer-channel livelock
(malformed-verdict rounds, watchdog parks, round-cap exhaustions) occurs at
meaningful volume in production, rather than being a paper-only threat. If
DL-00 shows verdicts dominate and stagnation is noise, C and D stay dead and
this note remains the record.

## Revisit Triggers

- Multi-reviewer / arbiter flows land (ADR-0005 arbiter) — the rotation pool becomes real and cheap.
- External untrusted tools (MCP) enter the review path — the paper's actual adversary arrives.
- Multi-tenant SaaS (`plans/active/productization-saas.md`) puts tenant tasks on shared reviewers — adversarial-tenant scenario.
- Any model-reported confidence enters an acceptance path — threshold perturbation becomes meaningful.

## References

- Paper: <https://arxiv.org/abs/2612.09306> (abs page read 09/12/2026; full HTML read 09/12/2026, all quotes probed against fetched text).
- Code + trial data: <https://github.com/Elin-research-Lab/Livelock-in-the-Agent-Harness-Delegation-Induced-Liveness-Failure-in-LLM-System> (not cloned; cited from the paper's Data Availability line).
- maquinista receipts: `internal/pipeline/dispatch.go:82,180,284,648-662,764,860`; `internal/pipeline/merge.go:105,116`; `internal/pipeline/reround.go` (MAQ-319); `internal/agentspawn/agentspawn.go:68-71,286-287` — all verified against `origin/main` @ `1e45c6a` on 09/12/2026.
- Adjacent in-flight work: PR #109 (MAQ-321 doctor checks for silent skips — same stagnation-visibility goal from the operations side); MAQ-319 reround (#108, merged) — the re-open path a rotation policy would hook.
- Related house reading: `wiki/Readings/2026/2026-12 December.md` entry 2026-12-09 (Chlipala verifier-centric trust, PObserve runtime monitoring — the two house entries this paper bridges).
