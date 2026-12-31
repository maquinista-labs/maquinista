# Database

## Role

Postgres is the single source of truth for all persistent state. There
are no JSON files in the hot path (the legacy `state.json` and
`session_map.json` are retired). All coordination between the bot,
dashboard, relay, dispatcher, and scheduler flows through DB rows and
`NOTIFY` channels.

## Migration system

Migrations live in `internal/db/migrations/` as numbered SQL files
(`001_*.sql` … `NNN_*.sql`). `db.RunMigrations` applies them in order
using a `schema_migrations` table for tracking. Idempotent: already-
applied migrations are skipped.

`maquinista migrate` is the CLI command. Migrations run automatically at
daemon startup.

## NOTIFY channels

| Channel | Fired by | Consumed by |
|---------|----------|-------------|
| `agent_inbox_new` | INSERT trigger on `agent_inbox` | mailbox consumer, sidecars |
| `agent_outbox_new` | INSERT trigger on `agent_outbox` | relay |
| `channel_delivery_new` | INSERT trigger on `channel_deliveries` | dispatcher |
| `task_outbox_new` | INSERT trigger on `task_outbox` | outbox drainer (`internal/pipeline` `RunOutboxDrain`) |
| `task_events` | various task status changes | orchestrator, origin projector |

All consumers use `LISTEN` + a poll fallback (10 s) so a missed `NOTIFY`
(e.g. during reconnect) is caught on the next tick.

## Key tables

| Table | Purpose |
|-------|---------|
| `agents` | One row per agent; status, instance_ref (canonical backend-agnostic provider handle `"<backend>:<id>"`, MAQ-521), tmux_window (tmux-specific pane binding only), runner_type, workspace, last_transcript_at (liveness, MAQ-9), last_turn_end_at + turn_end_nudged (ADR-0008 completion contract), owner_user_id (MAQ-383 canonical agent→owner edge, sticky across unbind/demotion), respawn_failures + respawn_failed_at (MAQ-463 consecutive-failure breaker), last_task_id (migration 075 + agents_snapshot_last_task_id trigger snapshot the task whenever a release clears task_id, so ADR-0032 capture keeps the leg association). Migration 064 seeds the persistent `coordinator` intake agent (ADR-0027 Option A) as a normal role='user' row; `stopped` is user intent, `provisioning` is the explicit reconcile boot state |
| `users` | Membership identities (MAQ-383): Telegram users, the `owner` fallback, and dashboard operators (`dashboard:<username>` linked to `operator_credentials`). The `membership_agent_owner` trigger keeps `agents.owner_user_id` synced from owner bindings |
| `agent_turn_costs` | Per-turn token usage from runner usage events (monitor `CaptureTurn`); usd_cents frozen at insert time from the runner-reported price (pi `usage.cost`) when present and non-zero, else from `model_rates` (all-zero cost on a token-bearing turn is treated as unknown pricing, not free) |
| `model_rates` | USD-cents per million tokens per model, versioned by `effective_from`; `v_model_rates_current` exposes the latest row per model |
| `cost_ledger` | MAQ-47 cost-per-task ledger (ADR-0009 F0): trigger-maintained session×model rollup of `agent_turn_costs` + turn-end events, with `user_id`/`task_id` snapshotted at turn time so totals survive agent deletion (both raw tables cascade-delete with agents). Read via `maquinista ledger --by session\|task\|user`. No billing |
| `agent_souls` | Per-agent identity / system prompt fields; optional `vcpus` / `mem_mib` are the per-agent VM shape (0 = backend default, MAQ-292) |
| `soul_templates` | Reusable soul blueprints (same optional VM sizing hints) |
| `agent_memory` | Key/value memory blocks appended to soul render |
| `agent_inbox` | Inbound messages to agents. Nullable `channel_id` (migration 059) stamps a web-channel destination; dashboard channel sends set it, while Telegram, per-agent DMs and non-channel A2A writers leave it NULL |
| `agent_outbox` | Outbound responses from agents. Nullable `channel_id` inherits the `in_reply_to` inbox stamp through `mailbox.AppendOutbox`; relay/dispatcher keep delivering Telegram via `channel_deliveries`, while the web channel timeline reads stamped rows directly |
| `monitor_persisted_messages` | MAQ-443 replay ledger for the VM monitor: `(source_key, message_id)` recorded in the same transaction as the `agent_outbox` row it was rendered into. The VM watermark advances only after that commit; boot reconciliation resets a lagging mirror and the ledger makes the re-read idempotent |
| `transcripts` | ADR-0032 full runner session JSONL persisted at leg end / stop / freeze / archive (migration 074): `agent_id`, nullable `task_id` (captured from `agents.task_id`, or from `last_task_id` after a done/failure release), `runner`, `round`, `path`, `byte_size`, `sha256`, `content bytea`, `captured_at`, `capture_reason` (`leg-end`/`stop`/`freeze`/`archive`). Unique `(agent_id, path, sha256)` makes re-capture a no-op; no FKs so the post-mortem record outlives ephemeral agent/task rows. Capture is host-side only and gated by `MAQUINISTA_TRANSCRIPT_PERSIST` (default off). Compaction/retention/size caps are out of scope (later ADR); `byte_size` makes that decision measurable |
| `channel_deliveries` | Per-channel delivery rows fanned out by relay |
| `channels` | First-class web chat object (ADR-0012 F-1/F-2/S-3a): slug, name, `kind` (`channel`/`dm`), description, optional `archived_at`. The dashboard `/channels` and `/channels/[slug]` routes read it; Telegram topics keep routing separately and no rows are backfilled |
| `channel_members` | Membership universe for `channels` (ADR-0012 F-1/F-5): `(channel_id, member_kind, member_id)` where kind is `user` or `agent`, plus `role` (`owner`/`member`). `member_id` is namespaced TEXT; F-5 `users` supplies the identity rows, and the primary key makes re-join an upsert |
| `topic_agent_bindings` | Telegram (user, thread) → agent routing. Owner bindings also sync `agents.owner_user_id` (MAQ-383); they are no longer the only user→agent link |
| `agent_workspaces` | Per-agent git worktrees / workspace records |
| `artifacts` | Agent-published self-contained HTML bundles (MAQ-382 / ADR-0012 S-1a, migration 060): inline `bundle` for the viewer-first sandboxed dashboard panel, `(agent_id, slug)` stable update key, durable UUID id, `hosted_slug`/`url_stub` for the disabled-by-default hosting seam. `agent_id` is text with no FK so bundles outlive ephemeral agents |
| `conversations` | Multi-turn conversation threads (A2A + human) |
| `tasks` | Orchestrator task graph. `status_since` (migration 051) is the wall clock of the last status change — trigger `tasks_status_since` bumps it only on a real transition (no-op writes to the same value don't); the time-in-state signal the doctor's state-vs-artifact checks (MAQ-321) threshold on. Rows pre-dating the migration start their clock at the migration instant (conservative: stuck tasks wait one grace before carding). `spawn_failures` + `spawn_backoff_until` (migration 055, MAQ-339) are the scheduler's spawn ladder: the claim pass skips a `ready` task until its window closes, and 5 consecutive failures park the task instead of churning. `parked_mergeup_heals` (migration 058, MAQ-364) counts successful explicit approve-head rematerializations of a parked branch — observable per task in `maquinista show` / task JSON. `origin_channel` / `origin_chat_id` / `origin_thread_id` / `origin_inbox_id` + durable `owner_agent_id` (migration 063, ADR-0027) link a chat-born task to its asking thread; `owner_agent_id` is explicitly assigned and never inferred from `claimed_by`. `uq_tasks_origin_inbox` (migration 065) is a partial unique index on non-NULL `origin_inbox_id`, making one-task-per-ask durable across inbox redelivery; both intake surfaces (`maquinista add`, `maquinista tasks create`) treat its conflict as an idempotent lookup of the existing task. See [pipeline.md](pipeline.md) origin-thread projector |
| `task_progress_events` | Idempotency ledger for the ADR-0027 origin-thread projector (migration 063, MAQ-442): one row per `(task_id, event_key)` already written as an origin `channel_deliveries` row. `created` is once per task; status transitions key on `<status>@<status_since>` so a repeated status (another review round) is a new event, never a duplicate. Cascades with the task |
| `task_operator_actions` | One-tap operator decision log + burst guard (MAQ-445, migrations 071–072): one row per executed verb with actor/source/result and an idempotency key derived from the task status+status_since. The unique `(task_id, verb, idempotency_key)` makes a double-tapped or redelivered button collapse to the first execution; a new transition gets a fresh key. Each executed verb also writes the ordinary `task_context` observation, so the human-decision journal stays one place. `tasks.operator_snoozed_until` (same migration) carries the fixed-24h snooze; it is a deferral, never a status transition |
| `ticket_issue_map` | Ticket issue ↔ task mirror; the row is the bridge claim |
| `projects` | TB-01/ADR-0034 native board project registry (migration 080): `maq` (`key=MAQ`) is seeded. `projects.next_issue_number` mirrors the next number for the importer; the live allocator is a non-transactional per-project sequence (`issue_seq_<md5(id)>`), so a failed insert burns its number instead of reusing a key. `key` is unique and immutable in practice. `archived_at` supports later archive/gone probes |
| `issues` | TB-01/ADR-0034 native cards (migration 080): TEXT `id` (matches `ticket_issue_map.issue_id` and preserves imported source ids), project/immutable `key`, title/description, priority 0..4, labels, URL, canonical board `state` CHECK, `archived_at`. Cards may exist before a task; `tasks.status` stays the execution truth |
| `issue_relations` | TB-01/ADR-0034 native `blocks` edges (`blocker_id` blocks `blocked_id`, migration 080), the substrate for `IssueRelations.BlockedBy`. Self-edges are refused; duplicate edges collapse through the write helper; cycles are preserved for core detection |
| `issue_comments` / `issue_events` | TB-01/ADR-0034 board activity (migration 080): comments use TEXT ids so imported Linear comment ids survive; `issue_events` is the append-only audit feed with `before`/`after` JSONB. DB triggers record state/priority/label/edit/relation/comment changes in the same transaction, even for direct SQL; event rows are never updated, and a direct DELETE is refused while the parent card exists (only the card-delete cascade may remove events) |
| `ticket_comment_log` | Consumed ticket-comment ids (comment-verb exactly-once; action `approve`/`reround`/`reject`, MAQ-432) |
| `native_job_heartbeat` | In-daemon recurring job heartbeat (MAQ-432, migration 067): one row per native job (`maq-decisao-humana`, `maq-vigia-stalled`) with interval, attempt/ok timestamps, error, run count. Liveness anchor is `COALESCE(last_ok_at, born_at)` past `max(3× interval, 10m)` (same contract as `bridge_heartbeat`). External fallback crons query `nativejobs.ShouldFallback` / `maquinista native-jobs status --fallback <job>` |
| `bridge_heartbeat` | Ticket-bridge intake heartbeat (MAQ-93): one singleton row showing poll attempts, last successful poll, error, and the exactly-once stall alarm ledger. ADR-0023 adds the admission counters `promote_candidates`/`promote_promoted`/`promote_free_slots`/`promote_hold_reason`, the idle-fill + no-candidate episode anchors, and `promote_alarm_at` (one starvation note per episode); ADR-0033 (migration 075) adds the chain-edge counters `promote_blocked`/`promote_relations_unavailable`/`promote_blocker_canceled`/`promote_blocked_cycle`/`promote_blocked_unknown`; migration 076 adds the relation-unavailable/cycle episode anchors and alarm ledgers (one Pipeline note per episode for each loud chain hold). G4 (migration 075) adds `promote_hold_since`/`promote_hold_notified_at`: the engine-native leg-path hold episode and its once-per-24h announcement ledger. G8/MAQ-483 adds the DB-vs-board inflight counts + `inflight_divergence_since`, the current ghost/merged-stuck counts, and the rolling `board_ghost_24h`/`board_merged_24h` metric |
| `board_reconcile_runs` | G8/MAQ-483 board reconciler evidence (migration 075): one row per pass with board/DB inflight, divergence, ghost In Progress / merged-stuck-open findings, moves/failures, and a note. The 24h regression metric is `SUM(ghost_in_progress)` over this table; moves are state-only (never a body rewrite) |
| `promotions` | ADR-0023 backlog admission audit + 24h repeat window (migration 074): one row per engine `Backlog → Todo` move with issue/key, from/new state, priority, reason, `actor=engine`, timestamp. `promoteBacklog` reads the newest rows before admitting and writes inside the guarded pass, so the window survives restarts without the retired Hermes JSON file |
| `operator_cards` | Operator cards (ADR-0017) filed by the daemon doctor (ADR-0018 D5): live `agents` rows with empty `session_id` become one open card per agent until the session registers or the row goes non-live. Runner-aware (MAQ-274): hook runners card as env-injection failure; hookless runners (pi, transcript is lazy — created on the first prompt) card only with `agent_inbox` delivery evidence (`dead` row → undelivered-prompt card, `processed` row → runner-never-started card), else the sweep skips the row as healthy-waiting. Tmux-backed only — firecracker deployments skip the sweep (MAQ-284: session binding is the VM mirror's job there, and carding empty-session rows feeds the heal-card recursion). Task-state cards (MAQ-321, kinds `doctor_ready_no_pr` / `doctor_stalled_no_artifact`) use `task_id` as the subject and run for every backend: silent pipeline skips mirrored as cards — `ready_to_merge` without `pr_url` (the merge enqueue pass can never see it) and pipeline `review`/`pending_approval` stalls without a PR and without a live agent (MarkReview's designed PR-less park, no ticket mapping, is excluded). The open-only partial unique index on `(kind, dedup_key)` IS the dedup (session cards key on `COALESCE(handle, agent_id)`, task cards on task id); `issue_*` stamps the Linear copy carrying the `heal` label (MAQ-221 heal queue); `metadata` embeds the tier-1 auto-heal history on escalation cards (MAQ-273) |
| `heal_attempts` | Doctor tier-1 attempt counter (MAQ-273): one row per (finding kind, dedup key) with the count + JSON history of deterministic auto-heal attempts the registry applied before escalation. Incremented by the doctor seam (`internal/doctor` via `internal/heal`) on every fix; reaching the budget (`MAQUINISTA_DOCTOR_MAX_AUTO_HEALS`, default 3) files exactly one heal card carrying the history; the row is deleted when the finding stops being detected (episode over — a later recurrence starts fresh) |
| `merge_queue` | One row per merge attempt (pending → merging → merged\|conflict\|failed); `mergeup_attempts` is the gate's failed auto-merge-up budget (MAQ-26). Parked branches are frozen since MAQ-364 and are rematerialized once only at approve-head |
| `task_outbox` | Work-plane outbox (MAQ-320): one owed-intent row per (task, kind) — `applyVerdict` enqueues `open_pr` in the same tx as the `ready_to_merge` transition; the MAQ-303 guest completion channel enqueues `guest_open_pr` (payload = envelope title/body); the drainer claims (`FOR UPDATE SKIP LOCKED`, per-task single-flight) and executes adopt-first PR opening, kind-specific stale-guards and record legs (see [outbox.md](outbox.md)). `uq_task_outbox_live` partial unique index = one live intent per pair; `ON DELETE CASCADE` with the task. See [outbox.md](outbox.md) |
| `task_run_logs` | Run-log as DB state (ADR-0016 R-08): one row per task, captured exactly-once at the guarded done-transition; `body` is the generated markdown `maquinista runlog export` writes for native tasks; foreign tasks get the row + links only (zero maquinista PRs) |
| `task_context` | Per-task journal (observations, verdicts, results, fix/salvage rows); freeze observations carry `cause` — `silent_success` (no respawn budget burned), `true_freeze` (counts against `MAQUINISTA_WATCHDOG_RESPAWN_CAP`), `first_token_stall` (MAQ-324/MAQ-343: never-streamed LLM hang — does NOT count against the cap; infrastructure retries requeue, and a stalled reviewer's respawn re-issues the round), `egress_loss` (MAQ-427: monitor-observed guest upstream connection-error run — reviewer/fixer/merger default to one re-drive, implementor/healer `ImplementorEgressRetryCap` five, both overridable via `MAQUINISTA_INFRA_REDRIVE_CAP` MAQ-489; once the role's budget is spent, status `failed` with `infra_cause=egress_loss`; never a round-cap verdict) or `llm_error` (MAQ-447: any other terminal assistant `stopReason=error` run — 429/provider/model failure; shares the role-aware infra-error re-drive with egress_loss, then status `failed` with `infra_cause=llm_error`; never nudged as a clean turn end), or `infra_recovery` (MAQ-466 budget checkpoint written when the failed→ready recovery re-arms an implementor infra stop; retry counters only see rows newer than it), NULL = unclassified (ADR-0008) |
| `job_registry` | Scheduled jobs (cron + hooks) |
| `soul_templates` | Reusable soul templates |
| `sandbox_egress_rules` | P4-6 per-agent egress allowlist read by the host-side egress proxy (host, upstream scheme, credential_ref — never the secret); cascade-deletes with the agent |
| `sandbox_egress_audit` | P4-6 egress audit trail: one row per allowed request/tunnel and per block (reason, status, bytes); no FK — the security log outlives agent rows |

## Connection pooling and LISTEN connections

`db.Connect` returns a `*pgxpool.Pool` with an explicit `MaxConns` cap:
`MAQUINISTA_DB_MAX_CONNS` (default **20**). The pool is shared across the
daemon's short-lived queries (claim/ack/insert per message).

Long-lived `LISTEN` loops do **not** take pool slots. `db.NotifyLoop`
(`internal/db/listen.go`) owns a dedicated raw connection per listener and
reconnects with bounded backoff when PostgreSQL terminates the backend. This
covers relay, dispatcher, both inbox-echo loops, the task scheduler, the
work-plane outbox drainer, and every per-agent sidecar (one listener each).

Budget for `max_connections` (100 on the local compose Postgres, with 3
slots reserved for superusers):

```
3  superuser reserve
+  MAQUINISTA_DB_MAX_CONNS          (orchestrator pool, default 20)
+  7  singleton LISTEN connections  (relay, dispatcher, 2× inboxecho,
                                     taskscheduler, task_outbox drainer, origin projector)
+  N  sidecar LISTEN connections    (one per live agent)
+  interactive psql / CLI probes
<  100
```

The `maquinista db conns` probe prints this role's connections grouped by
state and last query using only `pg_stat_activity` rows it is allowed to see
(no superuser needed). The doctor sweep records the same footprint and logs a
`CONNECTION WARNING` with the breakdown when it exceeds
`MAQUINISTA_DOCTOR_CONN_WARN` (default **60**) — a top bucket of
`LISTEN agent_inbox_new` is the retired-sidecar leak signature (MAQ-372).

## TODO

- [ ] Document schema_migrations table
- [ ] Document backfill migrations (db/backfill.go)
- [ ] Write migration checklist for operators
- [ ] plans/active/json-state-migration.md — completion status
