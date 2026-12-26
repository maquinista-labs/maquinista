# ADR-0014: Brisar agents inside the maquinista — runner contract, envelope v1, phases and per-tenant cutover

- **Status:** Accepted — Part 1 decided with the owner 01/12/2026; **split out of ADR-0013 on 02/12/2026**, phases read validate-first (rev5: P0 is a gate, not a build).
- **Date:** 2026-12-01 (split 2026-12-02)
- **Deciders:** repo owner
- **Scope:** Brisar's multi-tenant social agents as maquinista agents — classes of integration (B1 bridge-first), envelope v1 with the Brisar mapping, runner contract (transcript source, turn semantics, fallback), UI extensions from the laze benchmark, the phase ladder, and the per-tenant migration M0–M4. NOT in scope: porting Brisar's brain or guardrails into the maquinista, migrating Brisar's social I/O, and the external-client surface itself (that is ADR-0015).
- **Type:** integration decision (ADR-0011/0012 lineage) — **part 1 of 2 of ADR-0013**; visual companion is the same PDF ("Brisar × maquinista — proposta de integração", v5, diagrams D1–D6).
- **Contract (normative, not copied):** the **ten protocol decisions** live in [ADR-0013](0013-external-clients-brisar-agents-hermes-client.md) §Decisions and bind this ADR — envelope fields, turn policy, guard triggers, `tenant_id`/`turn_cost`, and the rule that tasks live in Linear are defined there, once, for both parts.
- **Context:** [ADR-0013](0013-external-clients-brisar-agents-hermes-client.md) §Context (the chasm, the two clients) stays the shared background.
- **Substrate closed (05/12):** the Firecracker premise this ADR leans on is proven — ADR-0010 promoted to **Accepted**; the sandbox plan's P4 closed green (a–h gates 8/8, boot ~727 ms, restart survival with adopted-VM egress re-serve, and the full daemon → `agent_outbox` → Telegram cycle green in one drive shot — run-logs `2026-12-03-sandbox-p4-7.md`, `2026-12-04-sandbox-p4-adopted-egress.md`, `2026-12-05-sandbox-p4-full-cycle-drive.md`). The **P3-gate row below** ("until the P3 sandbox worktree lands…") is satisfied. **P0 — the A2A premise walk — remains the open gate** before P1 (operator card [MAQ-60](https://linear.app/brisaai/issue/MAQ-60), filed 05/12; P1 parked as [MAQ-61](https://linear.app/brisaai/issue/MAQ-61) in Backlog until P0 exits).
*(06/12: walked — see the P0 phase bullet below; gate exited, [evidence](../docs/run-logs/2026-12-06-p0-a2a-walk.md) on `main`.)*

## Brisar as a maquinista agent

### Classes of integration (and the call)

| Class | What it is | Effort | Verdict |
|---|---|---|---|
| **A — protocol endpoint** | brain as an HTTP service speaking the A2A/AG-UI envelope inside the microVM; maquinista gains a dispatcher of agents-HTTP (Bot = endpoint, the OpenBot lesson) | 5–8 d | **FINAL TARGET (P5+)** |
| **B1 — transcript-compat bridge shim** | `brisar-bridge` CLI inside the sandbox: receives the turn, calls the brain, writes a **synthetic transcript.jsonl** + thin `TranscriptSource`; monitor/relay/dashboard untouched | 2–3 d | **START HERE (P0/P1)** |
| **B2 — push-event runner** | non-interactive runner with an event stream (same class as dsh); extends `AgentRunner` | 3–5 d | **PLAN B for P0** |
| **C — relocate the brain** | port guardrails/chips/takeover into maquinista | >> 10 d | **REJECTED** — two brains per tenant breaks Brisar's single-source law (published editor) |

Why B1 first: it is the only path that delivers the **complete** integration (conversations,
mentions agent↔agent, relay to Telegram topics, dashboard visibility, transcript audit) with a
single new binary and zero changes to the maquinista's existing conveyor. A stays the target —
at class A the Brisar bridge becomes a protocol citizen and the shim retires into the transport
layer.

### Envelope v1 (A2A, Brisar mapping)

- `type=text | event | handoff | artifact`; `loop_seq` per conversation; `meta.route` for
  observability (never changes brain behavior); `meta.tenant_id` on **every** event;
  `meta.turn_policy=mention|single|pair` (see turn-taking below).
- Brisar brain reply → `type=text` in outbox → relay answers the origin channel
  (`in_reply_to`); takeover (`/fim`, marcado) ↔ **`handoff` ↔ ADR-0005 `needs_human`** — same
  event, three surfaces (TG topic, dashboard, Brisar console).
- Chips/CTA/links **stay OUT of the envelope** (house law: links never travel in brain text;
  Brisar's porteiros stamp them at the edge).
- **Turn-taking (decided 01/12):** channel (`kind='channel'`) wakes an agent only by explicit
  @mention — no mention, no wake, linear thread; task (`kind='task'`) has a **single responder**
  (the assignee) — other members observe and replies don't fan out; a direct A2A pair is counted
  ping-pong. The policy lives in the envelope (`turn_policy`) so every runner honors the same rule.
- **Loop guard — three typed triggers (decided 01/12; a bare counter doesn't cover the loop
  modes):** `counter` (pair seq ≥ `loop_max`, default 12, `MAQUINISTA_A2A_LOOP_MAX`),
  `no-mention` (agent-to-agent reply without a fresh mention / pair alternating with no human),
  `replay` (duplicate `external_msg_id` or repeated `in_reply_to` chain). Each trip emits a
  system event **naming the reason**, silences the pair, escalates handoff — port of the laze
  benchmark's guard into `internal/a2a` (explicitly requested by ADR-0012). Broadcast from the
  owner's fleet = `conversations kind='broadcast'`, one envelope, fanout by members.
- **Tenant & cost (from P2, decided 01/12):** every event carries `tenant_id`; projection
  `turn_cost(conversation_id, msg_id, usd, tokens_in, tokens_out)` attributes spend per turn;
  dashboard aggregates per tenant; the per-tenant cap lands at P5b. Without this there is no
  billing and no fleet brake. **Stamp (2026-12-26, ADR-0009 Rev 7):** the metering/billing half
  is postponed — until core lanes land, per-tenant protection is the wall-clock/runtime cap
  only; `turn_cost` stays a protocol field, no ledger or cost dashboard gets built.
- Idempotency at the door: `origin_channel='brisar'`, `external_msg_id=<tenant msg id>`.
  New version published → `type=event` recycles the agent's pane (persona change = new session;
  30 s brain cache in the bridge).

### Runner contract (B1)

- Registry: `runner_type='brisar-bridge'`, one agent per tenant persona (`agent_id` maps
  `account_id` ig/wa). CLI: `brisar-bridge --serve` reads the prompt from argv/stdin, calls the
  tenant brain (published snapshot via Brisar's API, 20-msg window), prints the reply, exit 0.
- `TranscriptSource` bridge writes synthetic system/user/assistant per turn — monitor and outbox
  extraction work unmodified.
- Sandbox: `MAQUINISTA_SANDBOX=firecracker|tmux` (ADR-0010 seam). Firecracker: guest with **NO
  NIC** — all egress via the **credential proxy on the host (vsock 5001)**, default-deny +
  allowlist (tenant LLM + Brisar API). **Tenant tokens are never baked into the image** — read
  from the proxy at boot. tmux fallback for P0.
- **Text-only brain (hard consequence of the NIC-less guest — decided 01/12):** inside the guest
  the brain performs **no side effect** — no DM send, no button press, no publish. Effects stay in
  Brisar, executed by Brisar's own infra from the text + `meta.route`. That boundary is what makes
  the isolation real: if the brain needed the network to act, default-deny would break it; since
  it only produces text, the allowlist stays minimal (tenant LLM + snapshot read).
- Secrets doctrine (ADR-0011): the gateway resolves, decides against policy, audits the
  *request* not the value; secrets never enter the transcript.

### UI extensions (laze shape, ADR-0012)

`kind='channel'` + `channel_members` (agent members with durable context), SSE into the
dashboard, Brisar console gets its tenant filtered view; artifacts: **P2 ships the pointer**
(`type='artifact'` with `name`/`sha256`/`url`; dashboard link-preview) — the full pipeline
(upload to R2 through Brisar's existing boto3 seam, preview card, managed SHA-256 manifest) is
**P5a** (decided 01/12: pointer ≠ pipeline); Vault policies per agent; onboarding token+CLI per
tenant — the same lzl_-style onboarding ADR-0012 receipts showed.

### Phases (approved 01/12 — mirrors PDF §8; supersedes the earlier draft numbering; **rev5 02/12 reads them validate-first**)

**How a phase is executed (validate-first — rule added 02/12/2026).** A phase in this ADR is a
**gate over truths**, not a build list. Running a phase means walking its checklist against what
already runs and recording evidence; code is written **only for the gap**, and only up to the
phase's budget — if the gap is bigger than the budget, the phase is re-planned, never silently
grown. A phase is done when its rows are green *with evidence*, not when code merged. When the
phase is **already running live** — as this one is, in the Telegram topic *Maquinista revamp*,
with run-logs in `docs/run-logs/` (`2026-11-30-sandbox-p0.md` and `2026-12-01-sandbox-p3.md` are
the model: probe, verdict, stop-if-red) — the job is to **collect the evidence and close the
rows**, not to re-implement the path. The one build always allowed inside a gate:
**instrumentation that makes a truth observable.**

- **P0 — premise gate (validation only, no build; ~½ day of walking, revised 02/12):** the A2A
  path already exists in the tree (`internal/relay` fanout + mention parsing, `internal/a2a`,
  `agent_inbox`/`agent_outbox`, dashboard reads `agent_outbox` directly). P0 writes **no feature**:
  it runs the rehearsal **in the live topic** and closes the six rows below; verdict + evidence go
  to `docs/run-logs/<date>-p0-a2a-premise.md`, linked from here. **Walked on prod 06/12/2026 —
  gate exited: mechanics PASS, protocol autonomy FAIL at T2** (the relay routes inner text only
  and the pi soul carried no envelope protocol); remediation designed and merged the same day in
  [ADR-0018](0018-a2a-envelope-in-the-soul.md) (R-01a doctor [#78], R-01b envelope-in-soul
  [#77]). Evidence: [run-log](../docs/run-logs/2026-12-06-p0-a2a-walk.md) — the full-scale rows
  (≥ 6 alternating turns, latency CSV on n ≥ 6, 6-turn codename survival) complete on the
  post-R-01b re-run, folded into P1's first live exercise. Guard fires are **not** a P0
  row: the three-trigger guard is built at P2 and does not exist yet — P0 validates only what it
  claims.

| # | Truth that must exist | Where it is observed | If red |
|---|----------------------|----------------------|--------|
| 1 | two agents hold **one conversation**, ≥ 6 turns, with no hand-written DB row | the topic + `conversations`/`agent_inbox` | not a rehearsal — small patch to the path and re-run; never build a fixture |
| 2 | every turn shows **who spoke** and under which turn policy | dashboard + transcript | attribution is P1/P2 input, not a P0 patch |
| 3 | every turn reaches `agent_outbox` and the channel, 100 % delivered, no duplicate | `agent_outbox` + `channel_deliveries` | the conveyor is not real — first gap of P1 |
| 4 | per-turn latency measured (p50/p95) in the run-log | run-log CSV, same shape as the sandbox bench | instrument it — the allowed build |
| 5 | the **single-pass-brain premise** is confirmed or falsified, naming the turn where context/memory broke | run-log notes | feeds P1/P2 scope: what the brain actually needs |
| 6 | the rehearsal is **re-runnable from the topic in one step**, no manual SQL | the topic's own commands | it is a demo, not a gate — record it as such and stop |

P0 exits when the six rows carry a verdict. A red row that needs more than a patch means the
premise fails and the phase order is re-planned — that is what a gate is for.

- **P1 — bridge runner (2–3 d):** `brisar-bridge` + `BridgeRunner` + `TranscriptSource`; real
  Brisar agents in Telegram/dashboard; tmux fallback.
- **P2 — envelope + guard + budget (1–2 d, parallel to P1):** envelope v1 with typed renderer;
  three-trigger guard + system event + handoff; `tenant_id` + `turn_cost`; artifact pointer;
  turn-taking policy in the envelope.
- **P3 — brain microVM (GATE, 2–3 d):** guest image + vsock credential proxy + allowlist;
  text-only brain (effects in Brisar). **Gate (decided 01/12):** until the P3 sandbox worktree
  lands, the unisolated brain (tmux) runs **internal tenants only** — external tenants wait for
  the microVM.
- **P4 — web channels + webhook (3–4 d):** web dispatcher + SSE + Slack-shaped chat +
  memberships; Hermes webhook receiver (signed push) — **only now**, with the channel, not in v1.
- **P4.5 — per-tenant cutover (M0–M4, 2–3 d):** mirror → internal dual-run → external canary →
  flip by binding → decommission the pane after 7 clean days. Gates: text parity ≥ 95%,
  delivery 100%, p95 ≤ legacy + 1 s, rollback < 5 min. See *Migration* below.
- **P5a — full artifacts (1–2 d):** R2 upload + preview + managed SHA-256; pointer mode ends.
- **P5b — vault/scopes/cap (1–2 d):** per-agent scopes naming the rule on refusal; per-tenant
  cap; proxy audit (request, never value).
- **P5c — onboarding + classe A (3–5 d):** `mqn_` onboarding CLI for Brisar tenants;
  bridge `--http` mode (agents-HTTP dispatcher).

## Migration — when an agent actually moves (M0–M4)

The cutover is **not a date in the plan, it is a per-tenant switch** — and it only unlocks when
four doors are true. Until then every Brisar agent stays in its tmux pane. Answer to "is this
part of the plan?": it wasn't explicit in v3; it is now (phase P4.5, decision 9).

| Door | Truth that must exist | Phase | If missing |
|------|----------------------|-------|------------|
| Conveyor | turn enters `agent_inbox`, leaves `agent_outbox`, brain called by `brisar-bridge`, synthetic transcript published | P1 | the agent goes mute |
| Decide/act boundary | DM, chips, stamp, buttons, publishing run in the **Brisar process** from the returned text; nothing inside the brain | P1 (Brisar refactor) | a brain in a NIC-less guest cannot act; the reply lands without its effect |
| Observability | `tenant_id` + `turn_cost` per turn, guard visible on the dashboard | P2 | blind cutover: no cost, error or loop per tenant |
| Isolation | Firecracker guest + credential proxy + allowlist, with a network-cut rehearsal | P3 | decision 5: external tenant cannot move; the rehearsal is what proves the brain is text-only |

Door two is the underestimated one — it is not infra, it is a Brisar refactor. While the brain
needs a socket to answer, moving it into an egress-denied guest breaks the service.

**The ladder.** Each rung carries one proof before the next:

- **M0 — mirror (shadow).** The same stimulus hits both paths: the legacy pane answers *and
  delivers*; the new path runs the whole turn and delivers nothing (ghost text). Nothing changes
  for the lead by construction. Evidence: 30–50 replayed real turns, normalised text diff,
  latency, cost.
- **M1 — internal dual-run.** One internal tenant answers from the new path; the legacy pane
  stays warm in standby. Catches what the mirror cannot: stuck queue, retry, lost NOTIFY.
- **M2 — external canary.** **One** external tenant, chosen by the ops owner (not the flagship tenant first), 48 h
  under the gates. First moment a real lead receives a guest-produced reply.
- **M3 — flip by tenant.** The switch is a binding line
  (`MAQUINISTA_ROUTE_<tenant>=maquinista|legacy`), not a deploy. Rollback = change the word,
  reload the binding: target < 5 min, rehearsed and timed before M2.
- **M4 — decommission the pane.** After 7 days with no fallback fired, that tenant's pane becomes
  debug only (same `brisar-bridge`, `tmux` backend). The old path is never deleted — it is the
  house's permanent plan B.

**Gates (invisible is measured, not believed):**

| Proof | How | Pass only if |
|-------|-----|--------------|
| Text parity | 50 real turns replayed on both paths, normalised diff | ≥ 95% identical; the rest explained by temperature, never by missing context |
| Delivery | `agent_outbox` rows vs channel ACK over 48 h | 100%, zero dropped, zero duplicated (idempotency on `origin_channel` + `external_msg_id`) |
| Latency | p95 of the full turn (inbox → ACK) vs legacy at the same hour | ≤ legacy + 1 s |
| Context | 10-turn thread that **crosses** the cutover mid-conversation | zero context loss (history comes from Brisar each turn, never from the guest) |
| Economy | cost per turn + guard fires | inside the tenant cap; guard fires only in tests, never in the canary |
| Rollback | timed rehearsal back to legacy | < 5 min, one command, no deploy, no message stuck in the queue |

**Six invariants of invisibility.** Identity (same account, same `agent_id`, same published
persona — the guest reads the editor snapshot, there is no second copy). Address (same @, same
channel). History (brain is stateless; history arrives per call; no guest-local memory to
migrate — that is why the flip can happen mid-conversation). Effects (Brisar still sends; equal
text + equal `meta.route` = equal experience). Timing (relay already delivers at turn end; no
new streaming). Failure (every path has a way back — bridge down ⇒ pane takes over, proxy denies
⇒ refusal names the rule, guest won't boot ⇒ queue holds via `SKIP LOCKED` + retry; nothing is
lost because the record is the table, never the notification).

**When not to cut over.** Tenant with a flow mid-review in the editor (freeze until published —
a moving snapshot hides copy regressions behind a runtime change); campaign week / tenant peak
(canary runs in a warm window); P3 sandbox not landed (external tenant stays put — decision 5;
internal may run M1 on `tmux`). Dual-run doubles that tenant's cost for the canary window — it is
migration budget with an end date, kept as a separate cap line so it doesn't pollute the P2
economy metric.
