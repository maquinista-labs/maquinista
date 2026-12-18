# Spec: F1 onboarding (Rev 6) — connect Linear → workspace bootstrap → first card → PR → verdict

- **Status:** Proposed — spec-first card. No implementation code in this card.
- **Task:** [MAQ-385](https://linear.app/brisaai/issue/MAQ-385/f1-onboarding-spec-rev-6-connect-linear-workspace-bootstrap) (umbrella)
- **Date:** 2026-12-18
- **Sources:** MAQ-380 Rev 6 ("connect Linear to create cards, the agent works tasks into PRs"), MAQ-377 UI affordances, ADR-0005 (pipeline state machine), ADR-0006 (`TicketProvider` seam), ADR-0016 (repo-generic registry), ADR-0017 (operator cards), ADR-0019/0020 (split UI + gateway/router), `docs/pilot-onboarding.md` (current manual F0 runbook).
- **Implementation cards:** `.specs/features/f1-onboarding/tasks.md` (ONB-01 … ONB-08).

## Problem

Rev 6 re-frames onboarding around the only setup step the product actually needs:
the user connects Linear, and the agent turns cards into PRs through the existing
review gates. Today there is no onboarding spec and no runtime connection flow.
The first-run path is an operator runbook plus deployment env:

- The bridge is enabled only by `MAQUINISTA_TICKETS_API_KEY` +
  `MAQUINISTA_TICKETS_TEAM_ID` (`internal/pipeline/config.go` /
  `arch/pipeline.md` §Env contract). There is no OAuth, no team picker, no way
  to connect a workspace from the app.
- The provider is constructed from a static key (`pipeline.NewProvider(name,
  apiKey)`, `internal/pipeline/provider.go:237`; called at
  `cmd/maquinista/cmd_start.go:581,625`), so a credential cannot be changed at
  runtime without a daemon restart and env edit.
- Board readiness is implicit. Missing Linear workflow states make the sync
  loop silently skip canonical columns (`TicketProvider.Columns`,
  `internal/pipeline/linear.go:463`); missing write rights surface only as
  repeated sync errors.
- The repo registry is deployment config (`MAQUINISTA_REPOS`,
  `internal/pipeline/repos.go:33-207`); there is no user-facing repo picker and
  no explicit "empty allowlist" failure surface.
- The first card path is unstated: which labels/priority/state make a card
  claimable, how quickly the bridge picks it up, and which surface reports the
  PR and review verdict.
- `docs/pilot-onboarding.md` is the F0 operator runbook (allowlist entries,
  manual repo binding, manual topic/agent provisioning). It is not a product
  onboarding flow and must not be re-used as one.

The spec below closes those gaps **without inventing a second ticket-provider
abstraction** and **without adding tenant isolation**. It defines the connect
flow, the durable first-run state machine, the failure modes, and the split
between the web app and the notification leg.

## Goals

1. A deployment operator can connect a Linear workspace from the web app:
   OAuth consent → choose team → validate/bootstrap the board → choose an
   allowlisted repo → bind an agent/notification destination.
2. The first card is filed through the ticket-provider seam, carries the
   required queue label/priority/repo pointer, and enters the existing intake
   state machine. No direct task insert, no second claim path.
3. The first-run screen walks the user from the first card to the opened PR and
   the reviewer verdict, using durable state and links, while the existing
   pipeline state machine owns execution after handoff.
4. Failure modes are explicit, recoverable, and never guessed around: bad token,
   missing board rights, empty/invalid repo allowlist, unhealthy bridge, parked
   task.
5. The web app is the interactive/configuration surface. The notification leg is
   a best-effort milestone mirror over the existing outbox/relay machinery, never
   a token or configuration surface.

## Non-goals / out of scope

- **Billing, pricing, plans, quotas** — F2.
- **Multi-tenant isolation** (tenant column, RLS, per-tenant credentials/DBs,
  user accounts, teams-of-users). This spec is explicitly single-deployment,
  single active Linear connection.
- **Non-Linear providers** — the seam is designed for them, but only Linear is
  implemented/validated here.
- **GitHub App install / repo credential onboarding.** Repos still come from the
  deployment allowlist (`MAQUINISTA_REPOS`). Adding a repo is an operator action;
  arbitrary repo URLs/paths are rejected in v1.
- **A new task state machine or a second claim path.** Onboarding ends when the
  existing intake claims the card.
- **A new notification dispatcher/channel.** Milestones ride `agent_outbox` →
  `relay` → `channel_deliveries` → `dispatcher`.

## Terms

| Term | Meaning |
|---|---|
| **Connection** | The deployment's durable Linear credential + workspace/team binding + selected repo + bound agent. One active connection per deployment in this slice. |
| **Onboarding session** | One durable attempt to establish (or repair) the connection and file the first card. Carries the state machine and the first-card milestones. |
| **Board bootstrap** | Validating that the chosen Linear team has the canonical workflow columns the pipeline needs. The spec does **not** auto-create workflow states. |
| **Repo allowlist** | The existing deployment `MAQUINISTA_REPOS` registry. The picker may only select an entry from it. |
| **First card** | The Linear issue filed by onboarding: `Todo`, machine queue label, real priority, optional `repo:<slug>` pointer, and the user's ask/acceptance text. |
| **Handoff** | The bridge's existing intake claim creates a `tickets_issue_map` row and task row; the pipeline state machine owns everything after that. |
| **Notification leg** | The bound agent's existing Telegram conversation / outbox delivery. Milestones only; no secrets, no provider choices. |

## Decisions

### D1 — Single active connection per deployment

`ticket_connections` has at most one row in status `active` (partial unique
index). This is the deployment's Linear connection, not a tenant. There is no
`tenant_id` and no per-user credential isolation in this slice; multi-tenant
onboarding is a later ADR.

A new connection may replace the active one only when it is the same
workspace/team (reconnect/credential rotation) or when every mapped task from
the current connection is terminal. A different workspace while work is live is
`connection_busy` and must be resolved through the existing task state machine,
not by re-parenting rows.

### D2 — The connection is the runtime source of truth; env remains the fallback

When an active connection exists, daemon startup constructs the provider from it
and uses its team ID. When none exists, the legacy env contract behaves exactly
as today (`MAQUINISTA_TICKETS_PROVIDER` / `_API_KEY` / `_TEAM_ID`). The bridge,
claim, sync, and task state machine are unchanged; only provider construction
and the team ID source move.

A connection whose credential is rejected becomes `reauth_required`; the bridge
keeps its retry/backoff contract and the web app offers reconnect. No task rows
are deleted; no board state is rewritten.

### D3 — Onboarding uses the one `TicketProvider` seam, via optional capability extensions

The onboarding service depends on:

- the existing `TicketProvider` (`internal/pipeline/provider.go:139`) for
  `Columns`/intake/sync, and
- optional extension interfaces in the same file/package, implemented by
  `linearProvider` in `internal/pipeline/linear.go`:
  - `TicketConnector` — provider auth mode, authorization URL, code exchange,
    team discovery;
  - `TicketIssueWriter` — create an issue from an `IssueDraft` with label names,
    priority, and initial state.

These are **capabilities on the existing seam**, exactly like
`OperatorQueueSource`, `CommentFetcher`, and `IssueArchivalProbe` are today
(`internal/pipeline/provider.go:173,200,229`). They are not a second provider
factory, package, plugin registry, or vendor client used by core. All Linear
transport (OAuth endpoints, GraphQL, team/issue payloads) stays in
`internal/pipeline/linear.go`; `internal/onboarding` sees only provider-neutral
interfaces and opaque credentials.

### D4 — OAuth and credentials are server-side only

The onboarding path uses Linear's OAuth authorization-code flow (with `state`;
PKCE where the provider supports it). The OAuth callback terminates at the
gateway, never at the browser or Telegram. After exchange:

- the access/refresh token is encrypted at rest in
  `ticket_connections.credential_ciphertext` with a deployment key;
- the browser receives only an onboarding-session id and never a provider token;
- logs, audit rows, task context, and notification text never contain the token;
- reconnecting validates the new credential before swapping it in, so a failed
  reconnect does not break a working connection.

The legacy API-key path remains available through env for existing deployments;
manual key entry in the web app is not part of this slice.

### D5 — Board bootstrap validates; it does not invent the board

The chosen team must expose every canonical column the pipeline writes:
`In Progress`, `In Review`, `Changes Requested`, `Needs Human`,
`Ready to Merge`, `Done` (ADR-0006 canonical `Column` set). Missing columns are
reported with the exact names; the user fixes the Linear workflow and retries.

Required labels (`pipeline`, and `repo:<slug>` when the selected repo is not the
deployment default) are ensured by the provider at card creation using the
existing label-resolve/create pattern (`resolveLabelID`, `linear.go:500+`).
Missing **write** permission is proven by the first card write (or label
creation) and classified as `board_write_denied`; the flow never creates a junk
probe card.

### D6 — Repos come from the allowlist; empty means blocked

The repo picker lists only entries already in `MAQUINISTA_REPOS`. The selected
repo is persisted on the connection. The first card carries `repo:<slug>` only
when the selected entry is not the deployment default; the default repo stays
label-free, preserving ADR-0016 back-compat.

If the allowlist is empty, the flow enters `failed_repo` with
`repo_allowlist_empty` and a remediation message naming the operator config. It
does **not** fall back to an arbitrary path, the current directory, or a guessed
repo. An entry whose path/base/origin is unhealthy is likewise `failed_repo`;
the existing `RepoRegistry.Resolve` errors are surfaced verbatim
(`internal/pipeline/repos.go:194-207`).

### D7 — "Agent binding" is a human-facing identity, not a new worker

The binding step selects an existing persistent agent (the user's conversational
agent/topic). The connection records that agent id so milestone notifications
land in the agent's existing owner-bound conversation. The implementor,
reviewer, fixer, and merger remain ephemeral pipeline legs; binding does not
create or alter a task role and does not replace `EnsureAgent`.

If no agent exists, onboarding uses the existing spawn path; it does not invent
a new agent type. Binding failure (`agent_missing`, `agent_not_live`,
`binding_write_failed`) is retryable.

### D8 — The first card enters through the front door

Onboarding creates the card through `TicketIssueWriter` with:

- title: the user's ask (title-cased, no fake `[MAQ-n]` prefix; Linear assigns
  the identifier);
- description: ask, acceptance, optional context, and a hidden
  `<!-- maquinista-onboarding:<session-id> -->` marker for ambiguity recovery;
- state: `Todo`;
- labels: `pipeline` plus `repo:<slug>` when non-default;
- priority: a real 1–4 selected by the user (never Linear "No priority").

No task row is inserted by onboarding. The existing bridge's intake claims the
card (`IntakeIssues` → `ValidateIntakeIssue` → `ClaimIssue`, `bridge.go:461+`),
which creates `ticket_issue_map` and the task. The session watches for that
handoff; after it, the pipeline state machine is authoritative. The first-run
screen never offers a "skip the queue" action.

### D9 — Durable milestones; notifications are best-effort

`onboarding_events` is the durable ledger (`connected`, `board_ready`,
`repo_bound`, `agent_bound`, `first_card_filed`, `task_claimed`, `pr_opened`,
`verdict`, `needs_human`, `complete`). Each milestone has a unique key per
session so a retry or daemon restart cannot duplicate it.

The web app reads the session + events. The notification leg is an outbox append
to the bound agent (or the Pipeline topic when no agent is bound) through the
existing mailbox/relay path; delivery failure never rolls back the milestone.
The notification leg never becomes the source of truth.

## Flows

### F1 — Connect Linear

1. Web app → gateway `POST /onboarding/sessions` with provider `linear`.
2. Gateway creates an `onboarding_sessions` row in `authorizing`, an OAuth
   `state`, and returns the authorization URL (or redirects) produced by the
   provider's `TicketConnector`.
3. User consents in Linear. Linear redirects to the gateway callback with code +
   state.
4. Gateway validates state/expiry, exchanges the code server-side, encrypts the
   credential, and stores a `pending` connection. On failure the session moves
   to `failed_auth` (`oauth_denied`, `oauth_state_invalid`,
   `oauth_exchange_failed`, `insufficient_scope`).
5. The browser returns to `/onboarding?session=<id>`; the session id is the only
   value in the URL.

### F2 — Workspace bootstrap (team pick + board readiness)

1. Session moves to `selecting_team`; the web app lists teams from
   `TicketConnector.ListTeams`.
2. The user picks one team. The gateway persists team id/name and asks the
   provider for `Columns` on that team.
3. If all canonical columns exist, the session moves to `bootstrapping_board` →
   `selecting_repo`. If not, it stays in `failed_board` with
   `board_missing_states` and the exact missing column names.
4. No workflow state is auto-created or renamed. No fallback to another team.

### F3 — Repo allowlist + agent binding

1. Session lists `MAQUINISTA_REPOS` entries (slug, path summary, gate profile).
   The deployment default is marked as such.
2. User selects a repo. The gateway resolves it through the existing registry
   and volatility-checks path/`origin`/base; failure → `failed_repo`
   (`repo_allowlist_empty`, `repo_unknown`, `repo_unhealthy`).
3. Session moves to `binding_agent`; user selects an existing agent (or the
   existing spawn flow creates one).
4. On success the connection becomes `active` in one transaction with the
   selected repo/agent. On failure → `failed_binding`; the pending connection is
   not activated.

### F4 — First card → handoff

1. Session is `ready`; the web app shows a first-card editor with ask,
   acceptance, repo, and priority. The user files it.
2. Session moves to `filing_card`; gateway calls `TicketIssueWriter.CreateIssue`.
   On success it records issue id/key/url and emits `first_card_filed`.
3. Session moves to `awaiting_claim`. The existing bridge polls/claims; on
   claim the session records the task id and moves to `in_pipeline`.
4. If the card is not claimed within `2 × MAQUINISTA_TICKETS_POLL + grace`, the
   session surfaces `failed_claim` with bridge heartbeat, card label/priority,
   and the card link. It does **not** insert a task by hand. The user can recheck
   after fixing the bridge/card; re-filing is blocked while the marked card
   exists.

### F5 — PR and verdict

1. `in_pipeline` is a projection of the existing task state; the web app shows
   the task row, worktree/agent progress, and links.
2. When `tasks.pr_url` is set, the session emits `pr_opened` and shows the PR.
   The Linear sync posts the PR link comment through `AddIssueLink`, as today.
3. When the reviewer verdict is recorded (approved or changes requested), the
   session emits `verdict` and reaches `complete`. The first-run walkthrough is
   done at the review gate; the normal fixer/merge queue continues.
4. If the task parks (`pending_approval`/`failed`) or no PR/verdict arrives
   within the configured bound, the session moves to `needs_human` with the
   exact pipeline reason and the existing approval surfaces. Recovery is a
   normal pipeline transition; onboarding never patches task rows.

## First-run state machine

### Connection lifecycle

| State | Meaning | Allowed next |
|---|---|---|
| `unconfigured` | No active connection; env fallback may still run the bridge. | `pending` (start onboarding) |
| `pending` | Credential exchanged but not yet activated (team/repo/agent incomplete). | `active`, `revoked` (cancel/expiry) |
| `active` | Provider/team/repo/agent bound; bridge may use it. | `reauth_required`, `revoked`, `pending` (reconnect same workspace) |
| `reauth_required` | Provider rejected the credential (401/403/expired refresh). | `pending`/`active` after reconnect, `revoked` |
| `revoked` | Connection removed by the operator/user. | `pending` (new connection) |

### Onboarding session states

| State | What is true | Transition on success | Failure target(s) |
|---|---|---|---|
| `idle` | Session row created, nothing started. | `authorizing` | `abandoned` |
| `authorizing` | OAuth state issued. | `selecting_team` | `failed_auth` |
| `selecting_team` | Credential exchanged, team list available. | `bootstrapping_board` | `failed_board` |
| `bootstrapping_board` | Team chosen; canonical columns being checked. | `selecting_repo` | `failed_board` |
| `selecting_repo` | Repo allowlist available. | `binding_agent` | `failed_repo` |
| `binding_agent` | Repo resolved; agent selection writing. | `ready` | `failed_binding` |
| `ready` | Connection activatable; first card editable. | `filing_card` | `failed_card` |
| `filing_card` | Provider issue write in flight. | `awaiting_claim` | `failed_card` |
| `awaiting_claim` | Card exists; waiting for bridge claim. | `in_pipeline` | `failed_claim` |
| `in_pipeline` | Task row exists; pipeline owns execution. | `complete` (first PR + verdict) | `needs_human` |
| `complete` | First PR + reviewer verdict observed. | — | — |
| `needs_human` | Pipeline/connection needs an operator action. | back to `in_pipeline`, or `selecting_*` for connection repair | `abandoned` |
| `failed_*` | Named failure with a remediation code. | retry the failed step | `abandoned` |
| `abandoned` | User/operator cancelled; staged credential revoked/deleted. | — | — |

Rules:

- Every transition is a guarded, versioned `UPDATE`; no free-form state writes.
- Retries are explicit transitions (`failed_auth → authorizing`,
  `failed_board → bootstrapping_board`, `failed_card → ready`, etc.) and keep
  the session id, audit trail, and already-created provider resources.
- `complete` is idempotent; duplicate task events do not transition again.
- At most one non-terminal onboarding session per deployment; a second start
  resumes the existing session or returns a conflict. This is deliberately
  narrower than multi-tenant onboarding.
- `abandoned` revokes the staged/pending credential; an already active
  connection is unaffected unless the user explicitly reconnects/revokes it.

## Failure modes

| Code | Trigger | State | User/operator remedy | Never do |
|---|---|---|---|---|
| `oauth_denied` | User cancels Linear consent | `failed_auth` | Retry connect | Retain partial credential |
| `oauth_state_invalid` / `oauth_expired` | State mismatch/replay/expiry | `failed_auth` | Retry connect from scratch | Accept callback anyway |
| `oauth_exchange_failed` | Token endpoint/network/5xx | `failed_auth` | Retry; check OAuth app config | Log the code/token |
| `insufficient_scope` / `token_revoked` | 401/403, missing scope, revoked token | `failed_auth` or connection `reauth_required` | Reconnect / grant scopes | Fall back to another workspace/key |
| `team_unreadable` / `no_teams` | OAuth app cannot see a team | `failed_board` | Grant workspace access / pick another team | Guess a team id |
| `board_missing_states` | Canonical columns missing | `failed_board` | Add/rename workflow states in Linear, re-probe | Auto-create/rename states |
| `board_write_denied` | Label/issue write rejected | `failed_card` | Grant create/update rights, retry | Create a probe junk card |
| `repo_allowlist_empty` | `MAQUINISTA_REPOS` has no entries | `failed_repo` | Operator adds a registry entry, retry | Use cwd/arbitrary path |
| `repo_unknown` | Selected slug not in registry | `failed_repo` | Fix/refresh registry, retry | Silently fall back to default repo |
| `repo_unhealthy` | Missing path, no `origin`, bad base | `failed_repo` | Fix the clone/registry, retry | Create worktree against a bad repo |
| `agent_missing` / `agent_not_live` | Bound agent absent/retired | `failed_binding` | Select another agent or respawn via existing path | Mint a new agent type |
| `card_validation` | Missing title/priority/ask | stays `ready` | Fix the form | File a priority-less card |
| `card_create_unknown` | Transport failure with unknown write outcome | `failed_card` (reconciling) | Reconcile by marker before retry | Blind-retry and duplicate the card |
| `claim_timeout` | No `ticket_issue_map` row after bounded wait | `failed_claim` | Check bridge heartbeat + card labels/priority; fix and recheck | Insert a task row manually |
| `task_parked` | Pipeline lands `pending_approval`/`failed` | `needs_human` | Use existing approval/requeue transitions | Patch task status by hand |
| `pr_timeout` / `verdict_timeout` | No PR/verdict within bound | `needs_human` | Inspect task/PR, use pipeline recovery | Recreate the task |
| `connection_busy` | Switching workspace while mapped tasks are live | `failed_auth`/refused | Finish/close live tasks first | Re-parent tickets/tasks |

## Surfaces

| Surface | Responsibility | Explicitly not |
|---|---|---|
| **Web app (`maquinista-ui`)** | Wizard at `/onboarding`: connect/reconnect button, OAuth redirect handoff, team picker, board-readiness diff, repo picker, agent binding, first-card editor, durable progress timeline, PR/verdict links, retry/remediation. | Holding provider tokens, calling Linear directly, or bypassing the gateway. |
| **Gateway (`internal/gateway`)** | Onboarding REST routes, OAuth callback/state validation, session/state transitions, credential encryption, audit, scope enforcement (`dashboard:read`/`dashboard:act` or new `onboarding:*`), thin provider-seam calls. | Business logic in the browser/UI; vendor transport outside `linear.go`. |
| **Notification leg (Telegram via existing outbox → relay → dispatcher)** | Concise milestone notes: connected, workspace ready, first card filed, task claimed, PR opened, verdict, needs-human. Deep links to the web app/task. | OAuth, team/repo selection, token entry, approval verbs beyond the existing pipeline commands. |
| **Linear board** | Shows the first card in `Todo`, then the normal column moves; receives the PR-link comment through the existing sync. | Onboarding-specific labels/states or a parallel board. |

## Explicit mapping onto `TicketProvider` (acceptance criterion 3)

| Concern | Existing seam | Onboarding usage |
|---|---|---|
| Intake / claim / board mirror | `TicketProvider` (`IntakeIssues`, `Columns`, `SetIssueColumn`, `AddIssueLink`) | **Unchanged.** After handoff, the same bridge and state machine run. |
| Team discovery / OAuth | *not present today* | New optional `TicketConnector` capability on the same seam; implemented only in `linear.go`. |
| First-card creation | `Issue` is read-only today; `FileHealCard` is a Linear-specific heal-only method | New optional `TicketIssueWriter` capability on the same seam; implemented only in `linear.go`; onboarding core never builds a Linear request. |
| Board readiness | `Columns` already returns canonical → provider IDs | Onboarding checks the canonical set via `Columns`; missing columns fail the bootstrap. |
| Provider construction | `NewProvider(name, apiKey)` | Add a connection-backed constructor in the same factory family (e.g. `NewProviderFromConnection`); keep `NewProvider` for env fallback. No second factory/registry. |
| Vendor isolation | ADR-0006 negative checks | Vendor symbols (`api.linear.app`, OAuth endpoints, `LinearClient`, GraphQL) remain exclusively in `linear.go` + its tests. `internal/onboarding` may mention only provider-neutral types. |

**Rejected alternatives:**

- A separate `internal/onboarding/linear` client or a second provider interface
  hierarchy — duplicates ADR-0006 and puts vendor transport in core.
- A generic "integration/connection" abstraction independent of
  `TicketProvider` — the seam already exists; onboarding is a capability layer on
  it, not a new plugin system.
- OAuth in the UI/browser — leaks tokens to the client and breaks the
  stateless-UI rule (`maquinista-ui` holds no DB credential; ADR-0019/0020).
- Creating the task/queue row directly from onboarding — bypasses the
  single-owner claim and the state machine.

## Data model (implementation shape, not applied in this card)

New migration (next free `NNN_*.sql`; never edit shipped migrations):

- `ticket_connections`
  - `id UUID PK`, `provider TEXT NOT NULL` (default `linear`),
    `workspace_id`, `workspace_name`, `team_id`, `team_name`,
    `credential_ciphertext BYTEA NOT NULL`, `credential_key_id TEXT NOT NULL`,
    `scopes TEXT[]`, `status TEXT` (`pending|active|reauth_required|revoked`),
    `repo_slug TEXT`, `agent_id TEXT`, timestamps, `last_verified_at`.
  - Partial unique index: at most one `active` row per deployment.
- `onboarding_sessions`
  - `id UUID PK`, `connection_id UUID NULL`, `state TEXT NOT NULL`,
    `version INT NOT NULL DEFAULT 0`, `error_code TEXT`, `error_detail TEXT`,
    `oauth_state_hash TEXT`, `oauth_expires_at`, non-secret `state_data JSONB`,
    `team_id`, `team_name`, `repo_slug`, `agent_id`, `first_issue_id`,
    `first_issue_key`, `first_issue_url`, `first_task_id`, `first_pr_url`,
    `first_verdict`, timestamps.
- `onboarding_events`
  - `id BIGSERIAL`, `session_id UUID REFERENCES onboarding_sessions ON DELETE
    CASCADE`, `kind TEXT NOT NULL`, `payload JSONB`, `created_at`;
    `UNIQUE (session_id, kind)` for milestone exactly-once.
- No `tenant_id`, no RLS, no change to `ticket_issue_map`/`tasks` for v1. A
  workspace switch is guarded by checking non-terminal mapped tasks, not by
  re-parenting.

## Security and audit

- OAuth `state` is random, single-use, stored hashed, and expires; the callback
  rejects replays/mismatches.
- Provider credentials are encrypted at rest with a deployment key and never
  returned by any API. Decryption happens only in the daemon/provider process.
- Gateway audit records session id, step, outcome, and provider/team ids — never
  codes or tokens (ADR-0011 secrets doctrine, same as gateway auditing).
- The notification leg carries no credential, no OAuth code, and no full
  provider error body if it could contain secrets.
- Cancelling/abandoning revokes/deletes staged credentials; revoking a live
  connection marks it `revoked` and the bridge stops using it (env fallback is
  not silently activated when a connection is revoked).

## Acceptance criteria mapping

1. **Spec reviewed and committed** — this file, plus the implementation-card
   ledger in `tasks.md`, is the reviewable deliverable. Status stays `Proposed`
   until accepted; no code is included.
2. **Implementation tickets derived and filed** — `tasks.md` carries ONB-01 …
   ONB-08 as self-contained tickets (scope, dependencies, acceptance, proof).
   They are filed under the MAQ-385 umbrella in this spec-first repository; the
   sandbox has no Linear credentials, so Linear mirroring is a mechanical copy of
   the same title/body, not a re-derivation.
3. **Explicit mapping onto the `TicketProvider` seam** — see the mapping table
   above: one seam, optional capability extensions, vendor transport only in
   `linear.go`, no second provider abstraction.

## Assumptions / open questions

- **Linear OAuth app**: the deployment has a Linear OAuth application (client id/
  secret/callback) available. Spikes in ONB-02 verify scopes, token lifetime,
  refresh behavior, and team discovery against a test workspace.
- **OAuth availability**: if Linear OAuth cannot expose the required team/issue
  scopes for a deployment, the connection may use a provider-supported API key
  through the same connection record; the state machine and surfaces do not
  change. This is a fallback, not a second onboarding abstraction.
- **First-run success**: onboarding completes at the first PR + reviewer verdict
  (approved or changes requested). Merge is the normal pipeline's job and is not
  an onboarding gate.
- **Repo onboarding**: GitHub App install/repo credential provisioning is a
  later card. Until then, an empty allowlist is a legitimate blocked state with
  an operator remedy, not something onboarding guesses around.
- **Single-user UI**: the web app may currently have one operator session
  (ADR-0019/0020); multi-user accounts are F1 tenant work and out of scope here.

## Revisit triggers

- Multi-tenant onboarding lands → add tenant/RLS scoping, per-tenant connections,
  and repo credential onboarding; revisit the partial unique active index and
  the connection-busy guard.
- A second ticket provider lands → add the optional connector/writer
  implementations for it; core onboarding must remain unchanged.
- Linear OAuth scopes/lifetime change → re-verify ONB-02 and the reconnect flow.
- The repo registry becomes a DB/API surface → replace the picker's config read
  with that resolver; keep the empty/unknown/unhealthy failure semantics.
- First-card creation gains provider idempotency keys → drop the marker
  reconciliation path in favor of the native key.
