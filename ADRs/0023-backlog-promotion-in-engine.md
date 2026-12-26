# ADR-0023: Backlog promotion inside the engine — capacity-triggered admission behind `MAQUINISTA_PROMOTE`

- **Status:** Accepted (2026-12-13) — **M0 implemented** (MAQ-478): `promoteBacklog` in the bridge tick behind `MAQUINISTA_PROMOTE` (default off), durable `promotions` window, engine-native capacity and heartbeat counters/alarm. **G4 implemented** (MAQ-481): the leg-path hold reads engine-native park causes, announces once per 24h, clears when the parked card leaves Needs Human, and has an explicit logged override; the external script's leg-path hold is retired/shadow-only. M1/M2 (cron shadow, then deletion) are operator follow-ups.
- **Date:** 2026-12-13
- **Deciders:** repo owner
- **Scope:** who moves a card from Backlog into the intake (workflow state `Todo` + label `pipeline`), at what cadence, and with what authority over capacity — the bridge intake loop (`internal/pipeline/bridge.go`), the `TicketProvider` seam (`provider.go`, `linear.go`), the capacity knobs (`SANDBOX_MAX_VMS`, `cmd/maquinista/vm_hibernate.go`), and the external Hermes jobs that perform the promotion today (`maq-promote-hourly`, skill `maquinista-backlog-triage`). NOT in scope: prioritization/triage judgment (stays a Hermes/LLM job), card authoring, the merge gate, sandbox admission control itself (P6), notification routing.
- **Depends on:** ADR-0005 (Linear-driven PR iteration pipeline), ADR-0006 (`TicketProvider` seam), ADR-0016 (repo-generic pipeline; the registry seam), ADR-0022 (bounded VM lifetime — the capacity invariants this reuses)
- **Amended by:** ADR-0033 — chain edges + successor-on-Done blocked guard on `promoteBacklog` and intake; p0 returns to "No priority".
- **Executes:** in-session implementation behind the flags (M0→M2 below); no Linear cards minted for this ADR.

## Context

Measured on the live board 2026-12-13 19:40Z (`origin/main` @ `a6593cd`, production binary from `3390441`-era main):

1. **16 open cards, 2 in progress, 14 in Backlog.** In progress: MAQ-353 (p1) and MAQ-85 (p2). Backlog: 12× p4, 1× p3 (MAQ-295), 1× p0 with **no `pipeline` label** (MAQ-354).
2. **6 of 8 sandbox slots are free.** `SANDBOX_MAX_VMS=8` (`.env:65`; `envVMMaxLiveSessions` in `cmd/maquinista/vm_hibernate.go:36`), live legs = 2. The board is not short on capacity — it is short on *admissible* cards.
3. **The promoter is healthy and has nothing to do.** Its dry run printed no plan and exited 0: every Backlog candidate fails `(priority or 0) not in (1, 2)` (promote.py:120). p3 does not qualify; 12 cards sit at p4; one card has no label and is invisible to both writers.
4. **The intake is not the slow part.** `RunBridge` (bridge.go:217-247) polls the intake every `MAQUINISTA_TICKETS_POLL` (default 60 s, bridge.go:63) and claims every `Todo`+`pipeline` card on the next tick. The refill latency an operator feels is the *promoter's* wall clock, not the engine's.
5. **The promotion decision lives outside the actor that knows the answer.** `maq-promote-hourly` (Hermes cron `3dc531db9420`, `every 60m`) shells `maq_promote.sh` → `promote.py --apply`, with its own state file (`~/.hermes/state/maq_promote.json`, 14 entries) holding a 24 h no-repeat window and `BURST_CAP=3` (promote.py:28). It reconstructs live legs, free slots, RAM floor and the leg-path hold **from the board and from `ps`**, over the network, from another process — precisely the facts the engine already owns (`vm_hibernate.go` live-leg accounting, sidecar liveness, session table).
6. **Two writers over one board is the defect.** A leg that finishes 30 s after the hourly tick leaves its slot idle for ~59 minutes. With 6 free slots and ~20 min legs, the hourly cadence leaves several slot-hours per hour unspent, and every policy tweak (priority floor, burst cap, readiness heuristic) has to be applied twice — once in the engine's mental model, once in the script's.
7. **Starvation is invisible.** "Intake empty because no candidate qualifies" and "intake empty because everything is running" look identical on the board. There is no counter and no alarm; the only detector today is an operator opening the app — which is where this ADR came from.

## Options considered

| Option | Verdict | Effort |
|---|---|---|
| **A. Keep promotion external, shorten the cron to 5 min** | Rejected: bounds latency, keeps the wrong observer. The script still guesses free slots, still owns a second state file, still can't see the RAM floor or the leg-path hold from the inside; a 5 min cron multiplies board reads for a decision that only changes when capacity changes. | XS |
| **B. Promotion as a bridge cycle inside the engine, capacity-triggered, behind `MAQUINISTA_PROMOTE`** | **Chosen.** The actor that knows capacity makes the admission decision, on the tick it already runs. | M |
| **C. Also move triage (priority, ordering, spec judgment) into the engine** | Rejected: prioritization is judgment over repos and specs; it must stay auditable and cheap to change without a deploy. The engine *admits by* priority — it never invents it. | L |
| **D. Idle-fill: when slots stay free with an empty intake, admit p3 too** | **Chosen**, as a second gate inside B (`MAQUINISTA_PROMOTE_IDLE_FILL`, default 30 m, 0 = off). Removes starvation without opening the p4 shelf. | S |

## Decision

### Layer 1 — the promoter becomes a bridge cycle

1. **One loop.** A pass `promoteBacklog` runs inside the existing bridge tick, immediately after `claimReady` (bridge.go:241): claim first, then refill. No second ticker, no second cadence to keep in sync.
2. **Enablement.** `MAQUINISTA_PROMOTE` truthy = on; unset/false = today's behavior exactly. `MAQUINISTA_PROMOTE_INTERVAL` (default 60 s, floor 30 s) tunes the pass without touching the intake poll. `MAQUINISTA_PROMOTE_DRY_RUN=1` logs the decision (candidates, slots, chosen ids, reason) and writes nothing.
3. **Eligibility — the current policy, ported, not re-invented.** State `Backlog`, label `pipeline`, `priority ∈ {1,2}`, spec ready (the same readiness heuristic the script applies today), and not promoted within `MAQUINISTA_PROMOTE_REPEAT_WINDOW` (default 24 h).
4. **Cost guard — a 60 s tick must be free.** The pass returns before querying Backlog whenever the intake already holds a claimable card: in steady state the extra cadence costs zero board reads, and only runs that can actually admit a card pay for a query. If a provider reports `ErrUnsupported`, the pass disables itself after the first log.
5. **Capacity from the engine's own facts.** `free = SANDBOX_MAX_VMS − live legs`, computed from the session accounting `vm_hibernate.go` already uses to evict (not `ps`, not a board read). Admit `min(free − inflight, MAQUINISTA_PROMOTE_BURST_CAP)` (default 3).
6. **Leg-path hold becomes an engine guard (G4, MAQ-481).** The script's rule — "a Needs Human p1/p2 mentions a broken leg path ⇒ hold" — is re-expressed over the engine's own park ledger (`task_context.cause` from the freeze/egress/prompt paths, `metadata.stop_reason=infra`, dispatch-liveness markers), never Linear title/body prose. It announces once per 24h, clears automatically when the parked task leaves Needs Human, and has an explicit logged override (`MAQUINISTA_PROMOTE_FORCE_LEG_PATH`). The script's own hold is retired/shadow-compare only: one writer over admission.
7. **One writer, durable state.** The 24 h window moves off Hermes's filesystem into Postgres (`promotions`: task id, from/new state, priority, reason, actor=`engine`, at), per the stateful-data policy. The script's JSON state file is retired with the cron at M2.
8. **Provider neutrality preserved.** `TicketProvider` gains `PromoteIssue(ctx, issueID, toState)`. Linear implements the state transition; a provider that cannot promote returns `ErrUnsupported`, the pass logs once and stays off. ADR-0006's seam keeps its vendor-neutral shape.

### Layer 2 — idle-fill (the anti-starvation gate)

If slots remain free after Layer 1 and the claimable intake has been empty for `MAQUINISTA_PROMOTE_IDLE_FILL` (default 30 m), admit the oldest **p3** with `pipeline` + ready spec. p4, p0 and unlabeled cards never idle-fill: the p4 shelf is deliberate, and a free slot must not promote a speculative card into an idle week.

### Layer 3 — starvation becomes a fact, not an observation

The pass records counters on the heartbeat: `candidates`, `promoted`, `free_slots`, `hold_reason` ∈ {`no_candidates`, `leg_path_hold`, `repeat_window`, `no_capacity`}. The dashboard liveness page renders them next to the bridge heartbeat. If `no_candidates && free_slots > 0` persists for `MAQUINISTA_PROMOTE_ALARM` (default 2 h), the notify path fires once — the alarm this setup does not have today.

### Layer 4 — external jobs demoted to backstop

- **`maq-promote-hourly`** (Hermes cron `3dc531db9420`, `every 60m`): paused at M1, deleted at M2. `promote.py` survives as a read-only tool (`--dry-run`, board views), never as a writer.
- **`maq-backlog-daily`** (cron `5c2cc324e16b`, 09:00 UTC): stays — prioritization is its job. Its contract tightens: it must leave at least one `p1/p2` in Backlog whenever free slots are reported, and it must label+prioritize any card open > 24 h without the `pipeline` label (the MAQ-354 class).
- **No new LLM passes.** More frequent triage is the wrong lever; an engine that does not *depend* on a p2 existing is the right one.

### Cadence summary (the answer to "make it run more often")

| Job | Today | After |
|---|---|---|
| Intake claim | 60 s (`MAQUINISTA_TICKETS_POLL`) | unchanged — already the right shape |
| Promotion | wall clock, hourly, offset from everything | **capacity-triggered, every tick** (60 s), clamped by free slots and burst cap |
| Triage / priority | daily 09:00 UTC | unchanged, plus the "leave a p2" + "label stale cards" contract |
| Starvation alarm | none | heartbeat counters + one notification after 2 h |

### Rollout

- **M0** (this ADR): flags land default-off. Behavior identical; only the counters are new.
- **M1**: `MAQUINISTA_PROMOTE=on` with `maq-promote-hourly` paused; the script runs `--dry-run` only, shadowed against the engine's decisions for 24 h before the cron is deleted.
- **M2**: cron deleted, state file retired, idle-fill enabled (`MAQUINISTA_PROMOTE_IDLE_FILL=30m`).
- **Rollback**: unset `MAQUINISTA_PROMOTE` → the engine stops promoting; re-enable the cron any time before M2.

## Consequences

**Positive:** refill latency drops from "up to 60 min" to one intake tick; one writer over the board; the 24 h window lives in the database beside the rest of the run state; starvation gains a counter and an alarm; the p3 pool stops being dead weight while slots idle.

**Negative / risks:** the pass sits in a critical loop — a promoter bug can flood the intake. Mitigations: burst cap, interval floor, dry-run flag, and the free-slot clamp computed from the engine's own accounting rather than a guess. The engine gains board-*write* authority where today it only reads intake, so every transition must be logged with `actor=engine` and its reason — audit is a requirement here, not a nicety. `TicketProvider` grows a method; the interface stays small by degrading to `ErrUnsupported`.

**Revisit triggers:** p3 pool empty for 3 consecutive days (idle-fill has nothing to fill ⇒ raise the priority contract with triage, not the cap); any idle-fill promotion rejected by the gate for spec reasons (readiness heuristic too loose); Linear rate limits at the floor interval.

## Addendum — shelf contracts and daily triage (G9, MAQ-484)

The shelves are explicit: p1/p2 intake and gated p3 idle-fill are admitted;
p4 is deliberately closed; p0 is "not triaged yet" and never admitted. Until
ADR-0033's implementation (MAQ-480) is live, a chain successor may be held at
p0 as the transitional manual hold, with a real priority assigned when its
predecessor is Done. Every card gets exactly one queue-class label and a real
priority (or a dated `maquinista-backlog-triage` not-runnable comment) within
24 h of creation. The
standing contract, including the idle-fill pointer and the target-state shelf
list, lives in
[`arch/pipeline.md` §Shelf contracts and daily triage](../arch/pipeline.md#shelf-contracts-and-daily-triage-g9).
