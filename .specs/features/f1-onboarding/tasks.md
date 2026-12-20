# Implementation tickets — F1 onboarding (MAQ-385)

- **Parent spec:** [`spec.md`](spec.md) (Rev 6)
- **Umbrella:** [MAQ-385](https://linear.app/brisaai/issue/MAQ-385/f1-onboarding-spec-rev-6-connect-linear-workspace-bootstrap)
- **Filed:** 2026-12-18, as the authoritative implementation-card ledger for the
  spec-first card. Each card below is self-contained (scope, dependencies,
  acceptance, evidence) so it can be mirrored to Linear without re-deriving the
  design. The sandbox has no Linear credential; the spec PR review is the gate
  before the cards are worked.
- **Rule:** No card adds a second provider abstraction. Vendor specifics stay in
  `internal/pipeline/linear.go`; onboarding core uses only the `TicketProvider`
  seam plus the optional capability interfaces defined in ONB-02.

## Dependency graph

```
ONB-01 (schema + state machine)
   └── ONB-02 (provider connector + issue writer)
          ├── ONB-03 (onboarding service)
          │      ├── ONB-04 (gateway routes / OAuth callback)
          │      │      └── ONB-05 (web wizard)
          │      ├── ONB-06 (runtime connection + bridge wiring)
          │      └── ONB-07 (milestone notifications)
          └── ONB-08 (docs + end-to-end proof; depends on 04–07)
```

## ONB-01 — Persist connections, onboarding sessions, and first-run transitions

**Effort:** M (~1.5 d)
**Depends on:** spec accepted
**Files:** new `internal/db/migrations/NNN_ticket_onboarding.sql`
(next free number), `internal/db/onboarding*.go` + tests.

**Scope**

- Add `ticket_connections`, `onboarding_sessions`, `onboarding_events` exactly
  per spec §Data model. Partial unique index: one `active` connection per
  deployment.
- Add guarded transition functions for the connection lifecycle
  (`pending|active|reauth_required|revoked`) and the session state machine
  (`idle → authorizing → selecting_team → bootstrapping_board → selecting_repo →
  binding_agent → ready → filing_card → awaiting_claim → in_pipeline →
  complete/needs_human` plus `failed_*`/`abandoned`). Use `version`/expected-state
  guarded `UPDATE`s; no free-form state writes.
- Unique `(session_id, kind)` on `onboarding_events` for exactly-once
  milestones.
- Add the "one non-terminal session per deployment" constraint.
- No changes to `ticket_issue_map`/`tasks`; no tenant columns/RLS.

**Acceptance**

- Migration applies on a clean DB and is add-only/idempotent where appropriate.
- A transition can only move from its declared source state; a stale expected
  state returns a typed conflict and writes nothing.
- Retry transitions keep the same session id and already-created resources.
- `abandoned` removes/revokes staged credentials only, never an active
  connection.
- A second `active` connection insert is refused by the partial unique index; a
  second non-terminal onboarding session is refused with a typed conflict.

**Proof:** migration test + table-driven transition tests (source/guard/target,
stale version, duplicate milestone), DB-down/rollback tests following the
existing `dbtest.PgContainer` pattern.

## ONB-02 — Add connector/issue-writer capabilities to the existing provider seam

**Effort:** M (~2 d)
**Depends on:** ONB-01
**Files:** `internal/pipeline/provider.go`, `internal/pipeline/linear.go`,
`internal/pipeline/linear_test.go` (+ optional new provider-extension test),
`internal/pipeline/config.go` if a connection-backed constructor needs config.

**Scope**

- Define provider-neutral optional interfaces in the same package/file family:
  - `TicketConnector`: auth mode, authorization URL, code exchange, team
    discovery/read. Return an **opaque** `Credential` (ciphertext-ready bytes +
    provider metadata), not a vendor client.
  - `TicketIssueWriter`: `CreateIssue(ctx, teamID, IssueDraft) (IssueRef,
    error)` with title, description, priority, label names, initial state
    (`Todo`), and the hidden onboarding marker.
- Implement both on `linearProvider` in `linear.go`; reuse the existing
  `resolveLabelID` create-if-missing pattern and `issueCreate` mutation shape
  (currently exercised by `FileHealCard`, `linear.go:582+`). Add a lookup/
  reconcile probe by marker for ambiguous create outcomes if feasible within
  the existing GraphQL surface; otherwise document the conservative one-retry
  behavior in the provider and return a typed `card_create_unknown`.
- Add a connection-backed constructor in the same factory family, e.g.
  `NewProviderFromConnection(name string, c Connection) (TicketProvider,
  error)`. Keep `NewProvider(name, apiKey)` for the env fallback. No second
  factory/registry.
- Add `IssueDraft` / `IssueRef` / `TicketTeam` / `BoardInfo` types as needed.
  Do not put OAuth/GraphQL strings in core.

**Acceptance**

- `TicketConnector` and `TicketIssueWriter` are implemented only by the Linear
  provider in this card; the core onboarding service can compile against fakes.
- OAuth URL/exchange includes state; token exchange is server-side; errors map
  to typed codes (`oauth_denied`, `oauth_state_invalid`,
  `oauth_exchange_failed`, `insufficient_scope`).
- Team discovery returns ids/names without leaking tokens.
- First-card create sets Todo, `pipeline` (plus `repo:<slug>` when supplied),
  priority 1–4, and the description marker; missing labels are created on the
  team, never silently dropped.
- Ambiguous create failure is surfaced as `card_create_unknown` and can be
  reconciled by marker before a retry.
- Negative check: under `internal/pipeline/` vendor symbols (Linear API host,
  OAuth endpoints, `LinearClient`, GraphQL) match exactly `linear.go` and its
  tests; under `internal/onboarding/` none match. The factory name/provider
  string is configuration data, as in ADR-0006.

**Proof:** httptest-stubbed connector + issue-writer tests (auth URL, state
mismatch, exchange errors, team list, label creation, issue create payload,
marker reconciliation), `go test ./internal/pipeline/`, and the ADR-0006
negative-symbol grep.

## ONB-03 — Build the provider-neutral onboarding service/state machine

**Effort:** M (~2 d)
**Depends on:** ONB-02
**Files:** new `internal/onboarding/` package + tests; no vendor transport.

**Scope**

- Implement the orchestration behind the session states: start/resume session,
  validate OAuth callback handoff data, list teams, check board readiness via
  `TicketProvider.Columns`, list/validate repos via the existing
  `RepoRegistry`/`Resolve`, bind agent, create first card, wait for handoff,
  project task PR/verdict milestones.
- Encode the spec's failure codes and retry transitions. Do not guess a
  team/repo/default path; surface registry/provider errors verbatim with a
  stable code.
- Enforce first-card rules (`pipeline` label, defined priority, Todo, optional
  `repo:<slug>`, default repo label-free) and the no-direct-task-insert rule.
- Abandon/cancel revokes only staged credentials.
- Emit durable `onboarding_events` for every milestone; duplicate task events
  are idempotent.

**Acceptance**

- A fake `TicketProvider` + `TicketConnector` + `TicketIssueWriter` drives the
  full happy path through `complete` without touching Linear transport.
- Every failure row in spec §Failure modes is reachable from a unit test and
  maps to the declared state/code.
- Empty allowlist, unknown slug, unhealthy repo, missing columns, and
  board-write denial each produce the exact remediation text/code from the
  spec.
- Handoff watches the real intake result (`ticket_issue_map`/task id); it never
  inserts a task row.
- `in_pipeline` only projects existing task state; no second task state machine.
- First-run completion requires PR + verdict; a parked task goes to
  `needs_human` with the pipeline reason.

**Proof:** table-driven state-machine tests, fake-provider end-to-end test,
idempotency tests (duplicate milestones/events), timeout tests with a fake
clock, and a grep proving no vendor transport symbols in `internal/onboarding`.

## ONB-04 — Gateway onboarding API + OAuth callback

**Effort:** M (~1.5 d)
**Depends on:** ONB-03
**Files:** `internal/gateway/` (new onboarding routes/handlers + tests),
`arch/gateway.md` if the route table changes; router/UI proxy only if needed.

**Scope**

- Add the thin gateway routes behind the existing auth/audit/scope middleware:
  - `POST /onboarding/sessions` (start/resume)
  - `GET /onboarding/sessions/{id}` (session + events)
  - `GET /onboarding/connect/linear/callback` (OAuth callback)
  - team list/select, repo list/select, agent bind, first-card create/retry
    endpoints matching the state machine.
- Use the router-held `mqn_` credential path; no browser credential reaches the
  gateway. Add an onboarding scope only if reusing `dashboard:read`/
  `dashboard:act` would over-grant; otherwise reuse and document.
- Validate state/replay/expiry at the callback; encrypt/decrypt only inside the
  daemon; never echo tokens/codes. Audit session/step/outcome, not secrets.
- Return stable error codes/envelopes so the UI can render remediation without
  parsing prose.

**Acceptance**

- Unauthenticated/missing-scope requests 401/403 and are audited exactly like
  existing dashboard routes.
- OAuth callback rejects state mismatch/expiry/replay and never logs the code or
  token.
- All state changes go through ONB-01 transitions; no handler writes session
  state directly.
- The browser receives only the session id and non-secret team/repo/agent
  metadata; a test asserts no token/ciphertext in any response.
- Route tests cover each failure code.

**Proof:** gateway handler tests with fake onboarding service/provider; audit
assertions; a secret-leak test that scans response bodies/logs for the fake
token; package tests.

## ONB-05 — Web app onboarding wizard

**Effort:** M (~2 d)
**Depends on:** ONB-04
**Files:** `maquinista-ui/src/app/(dash)/onboarding/page.tsx`,
`maquinista-ui/src/components/dash/onboarding-*`, types/hooks/tests.

**Scope**

- Add `/onboarding` under the authenticated shell. Steps: Connect Linear →
  pick team → board readiness → pick repo → bind agent → first card → progress
  (card → claim → PR → verdict) with retry/reconnect.
- Poll or subscribe to the gateway session endpoint; render durable events and
  links (Linear card, task/PR, remediation docs).
- Surface exact failure codes as actionable copy: bad token/reconnect, missing
  board rights/columns, empty or invalid repo allowlist, bridge unhealthy,
  parked task.
- Never handle provider tokens; the OAuth button is a redirect to the gateway
  URL. No Linear API calls from the browser/UI tier.
- Preserve the house visual/accessibility conventions; add the route to the
  existing visual-evidence matrix only if it is a stable operator route after
  implementation.

**Acceptance**

- A new operator can walk the happy path from connect to first-card submit
  without an env edit or manual SQL.
- Bad-token, missing-board-rights, and empty-allowlist states each render the
  exact remediation and a retry action.
- After handoff, the page shows task/PR/verdict links and a needs-human reason
  when parked.
- Build/lint/type-check and Vitest pass; Playwright covers the happy path and at
  least the three required failure modes with mocked gateway responses.
- No secret is stored in browser storage or rendered in the page source.

**Proof:** `make ui-lint`, `make ui-build`, `make dashboard-web-test`, targeted
Playwright e2e with mocked onboarding endpoints; a source scan for token/local
storage usage.

## ONB-06 — Runtime connection resolution and bridge wiring

**Effort:** M (~1.5 d)
**Depends on:** ONB-01, ONB-02, ONB-03
**Files:** `cmd/maquinista/cmd_start.go`, `internal/pipeline/config.go` /
connection loader, tests.

**Scope**

- At startup, load the active `ticket_connections` row if present; construct the
  provider through the connection-backed constructor and use its team id.
  Otherwise fall back to the existing env contract exactly as today.
- Onboarding activation should make the bridge use the new connection without a
  manual env edit; define the reload/wake mechanism (restart-safe: daemon reads
  DB on startup; activation may signal the running loop or require a documented
  restart if the loop is immutable). Do not start a second bridge loop.
- Mark the connection `reauth_required` on provider auth rejection; keep the
  existing retry/backoff and never delete tasks/board state.
- Revoking/deactivating a connection stops using it; do not silently fall back
  to env when a connection was explicitly revoked.
- Preserve all existing env-only deployments (zero connection row = current
  behavior).

**Acceptance**

- With no connection row, startup and bridge behavior are byte-identical to
  today (config tests + existing suite).
- With an active connection, startup uses its provider/team and no longer
  requires `MAQUINISTA_TICKETS_API_KEY`/`_TEAM_ID`; a test proves the provider
  is constructed from the connection.
- Auth rejection marks `reauth_required` and is observable; recovery after
  reconnect works without data loss.
- No duplicate bridge/sync goroutines; connection switching while work is live
  is refused (`connection_busy`).
- A revoked connection does not cause an implicit env fallback.

**Proof:** `cmd` wiring tests with a fake/real test DB connection row, env
fallback regression test, and a bridge-startup test proving one loop per
process.

## ONB-07 — Milestone notifications over the existing outbox/relay

**Effort:** S (~1 d)
**Depends on:** ONB-01, ONB-03
**Files:** `internal/onboarding/` notifier, `internal/pipeline/notify.go` reuse
or a thin generic outbox append, tests.

**Scope**

- After a durable `onboarding_events` insert, append one outbox message to the
  bound agent's conversation (existing `agent_outbox` → relay → dispatcher).
  When no agent is bound, use the existing Pipeline topic notifier as the
  fallback.
- Milestones: connected, workspace ready, first card filed, task claimed, PR
  opened, verdict, needs-human, complete. Include deep links; no secrets.
- Exactly-once by `(session_id, kind)`; delivery is best-effort and never rolls
  back the state transition. A failed append is retried by the normal outbox/
  relay contract, not by a new dispatcher.

**Acceptance**

- Each milestone produces at most one outbox row per session across restarts and
  duplicate events.
- Notification text contains the card/PR links and no token/ciphertext/provider
  error body.
- The bound agent's owner binding receives the note through the stock path; no
  new channel/dispatcher is added.
- A delivery failure does not change the onboarding state.

**Proof:** notifier tests with a fake mailbox, duplicate-event/restart test,
payload secret scan, and an integration check that the existing relay would
claim the row.

## ONB-08 — Docs, runbook, and end-to-end first-card proof

**Effort:** M (~1.5 d)
**Depends on:** ONB-04, ONB-05, ONB-06, ONB-07
**Files:** `docs/pilot-onboarding.md` (mark F0 fallback and link the F1 flow),
new `docs/f1-onboarding.md`, `arch/pipeline.md` (§Env contract/connection
source), `arch/gateway.md` (routes), `arch/dashboard.md` (wizard), maybe
`.specs/STATE.md`; e2e script/fixture.

**Scope**

- Document the operator setup that remains: Linear OAuth app, credential
  encryption key, repo allowlist. Document the user flow and every failure
  remediation.
- Update architecture docs once the code lands (do not claim implemented
  behavior before ONB-01…07 merge).
- Add/maintain an end-to-end proof using a disposable Linear test workspace or a
  recorded fixture: connect → team pick → board check → repo bind → first card →
  claim → PR → reviewer verdict, including one bad-token and one empty-allowlist
  run.
- Explicitly verify the first card appears in `Todo`, is claimed once, and the
  PR link/verdict reach Linear through the existing sync.

**Acceptance**

- Docs contain no stale manual steps that the new flow replaces; F0 runbook
  remains accurate for the legacy/env path.
- A reviewer can follow the end-to-end proof and see the exact commands/links
  for every transition.
- Bad-token and empty-allowlist remediation are demonstrated, not just
  described.
- The proof confirms no direct task insert and no second provider abstraction.

**Proof:** dogfood run-log/evidence file with timestamps and links; `go test
./...` + `make dashboard-web-test`; doc links resolve; reviewer walkthrough.

## Filing note

The cards above are the derived implementation tickets for MAQ-385. They are
filed in this repository as the spec-first ledger (no Linear credential exists in
the sandbox). When mirroring to Linear, keep the card titles/bodies as written
and add the parent relation to MAQ-385; do not split the provider seam across
cards (ONB-02 owns it) or add a separate onboarding provider abstraction.
