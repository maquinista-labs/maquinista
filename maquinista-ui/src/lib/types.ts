// Shared DTOs between Route Handlers and Server / Client Components.
// Kept deliberately small; the Route Handler does the SQL, the
// component does the render, the types pin the wire format.

export type AgentStatus =
  | "running"
  | "working"
  | "spawning"
  | "provisioning"
  | "idle"
  | "stopped"
  | "failed"
  | "dead"
  | "crashed"
  | "frozen"
  | "archived";

// Filters accepted by GET /api/agents (ADR-0029 D2 / MAQ-457).
// state is a comma-separated gateway state vocabulary; q searches the agent
// name (handle), identifier (agent id), and the task identity shown on
// pipeline cards (task id / ticket key); task_status joins through
// agents.task_id so the Fleet Pulse's In review / Merge queue tiles deep-link
// to the agents attached to those tasks.
export type AgentListFilters = {
  state?: string;
  role?: string;
  q?: string;
  task_status?: string;
};

// One keyset page from GET /api/agents plus the filtered total. Both cursor
// spellings are present because the gateway keeps nextCursor for the older
// inbox/outbox pages and next_cursor as the ADR-0029 canonical name.
export type AgentListPage = {
  agents: AgentListItem[];
  next_cursor?: string | null;
  nextCursor?: string | null;
  total: number;
};

export type AgentListItem = {
  id: string;
  handle: string | null;
  runner: string;
  model: string | null;
  role: string;
  status: AgentStatus;
  stop_requested: boolean;
  tmux_window: string | null;
  /** Canonical provider handle: "<backend>:<instance id>". */
  instance_ref?: string | null;
  /** ISO 8601 timestamp from agents.started_at. */
  started_at: string;
  /** ISO 8601 timestamp from agents.last_seen, or null. */
  last_seen: string | null;
  /** Truncated text extracted from agent_outbox.content, or null. */
  last_outbox_excerpt: string | null;
  /** ISO 8601 timestamp of last outbox row, or null. */
  last_outbox_at: string | null;
  /** Count of agent_inbox rows with status IN ('pending','processing'). */
  unread_inbox_count: number;
  /** persona slug from agent_settings, e.g. "planner" or "main". */
  persona: string | null;
  /** Task id behind a pipeline leg (agents.task_id), or null. */
  task_id?: string | null;
  /** Human ticket key for the task (e.g. MAQ-455), when the bridge mapped it. */
  task_ref?: string | null;
  /** Review round this leg was spawned against (agents.spawned_round). */
  spawned_round?: number | null;
  /**
   * Latest watchdog retire observation for this leg (true_freeze /
   * first_token_stall / silent_success), or null when the watchdog never
   * retired it. A watchdog retire stamps agents.status=dead, so this is the
   * signal that separates a frozen session from any other dead row.
   */
  freeze_cause?: string | null;
  /** True when the watchdog retired this leg (freeze_cause is present). */
  watchdog_retired?: boolean;
  /**
   * VM substrate info (MAQ-58) — present only for VM-backed rows
   * (runner_type='vm', the monitor's window-ownership marker); null
   * for tmux rows. Derived read-only from the sandbox store, never
   * guessed: state is "absent" when the store knows nothing.
   */
  vm?: VmInfo | null;
};

// --- sandbox substrate (MAQ-58) ------------------------------------------
// Wire shapes for the VM surface. All filesystem-derived fields come
// from lib/sandbox.ts (read-only over the sandbox store); DB fields
// from sandbox_egress_rules / sandbox_egress_audit (migration 043).

export type VmInstanceState =
  | "running" // live firecracker process references this run dir
  | "adopted" // VM alive but agents.status='stopped' — daemon hasn't promoted the row yet
  | "hibernated" // no live process, FC snapshot artifacts present
  | "stopped" // run dir exists, no live process
  | "absent"; // nothing on disk for this instance

/** One overlay image — same shape as `maquinista sandbox disk ls --json` files[]. */
export type OverlayFile = {
  agent_id: string;
  path: string;
  /** Budgeted size (st_size). */
  apparent_bytes: number;
  /** Bytes actually charged (sparse holes are free). */
  allocated_bytes: number;
  mod_time: string;
};

export type VmInfo = {
  /** Provider instance id resolved from agents.instance_ref. */
  instance_id: string;
  state: VmInstanceState;
  /** mtime of the run dir's config.json (launch time), or null. */
  booted_at: string | null;
  /** The agent's writable overlay, or null when the store has none. */
  overlay: OverlayFile | null;
};

export type SandboxDiskStats = {
  files: number;
  apparent_bytes: number;
  allocated_bytes: number;
  /** Free bytes on the overlay filesystem, or null when unknown. */
  free_bytes: number | null;
};

/**
 * Sandbox disk summary — mirrors `maquinista sandbox disk ls --json`
 * ({dir, stats, files}) plus the display budget
 * (SANDBOX_MAX_VMS × SANDBOX_VM_DISK_MB; admission control, P6, is the
 * real enforcer — this surface only shows the headroom).
 */
export type SandboxDiskSummary = {
  dir: string;
  stats: SandboxDiskStats;
  budget: { max_vms: number; per_vm_bytes: number; total_bytes: number };
  files: OverlayFile[];
};

/** One row of sandbox_egress_rules — what a guest may reach. */
export type EgressRule = {
  agent_id: string;
  host: string;
  scheme: string;
  /** Host-side credential ref; null = anonymous host. */
  credential_ref: string | null;
};

/**
 * One row of sandbox_egress_audit — the host-side egress proxy's
 * trail. allowed=false rows are the isolation proof (fail-closed); the
 * UI must keep them visible, not filter them out.
 */
export type EgressAuditRow = {
  id: number;
  agent_id: string;
  /** null when the agent row was deleted — the audit outlives agents. */
  agent_handle: string | null;
  ts: string;
  host: string;
  method: string;
  path: string;
  allowed: boolean;
  /** ok | not_allowlisted | connect_refused | redirect_blocked | db_error | no_credential */
  reason: string;
  status: number | null;
  bytes: number | null;
};

export type InboxRow = {
  id: string;
  agent_id: string;
  from_kind: "user" | "agent" | "system" | "scheduled" | "webhook";
  from_id: string | null;
  status:
    | "pending"
    | "processing"
    | "processed"
    | "failed"
    | "dead";
  origin_channel: string | null;
  origin_user_id: string | null;
  excerpt: string | null;
  enqueued_at: string;
};

export type OutboxRow = {
  id: string;
  agent_id: string;
  in_reply_to: string | null;
  status: "pending" | "routing" | "routed" | "failed";
  excerpt: string | null;
  created_at: string;
};

// GlobalInboxRow: an InboxRow enriched with the owning agent's
// handle (if set) — the /inbox feed shows rows from across every
// agent, so the per-row agent label would otherwise be ambiguous.
export type GlobalInboxRow = InboxRow & {
  agent_handle: string | null;
};

// ConversationRow: one row per conversation_id for the global /chats
// feed. Merges inbox + outbox into a single timeline metadata shape
// and surfaces pending_count so operators can spot unresolved items
// at a glance.
export type ConversationRow = {
  // conversation_id is the real UUID when the thread is a multi-agent
  // a2a conversation; null for single-agent Telegram-topic chats.
  // UI uses thread_key as the React key and decides whether to add
  // a `conversation=` filter to the agent detail link based on
  // whether conversation_id is set.
  conversation_id: string | null;
  thread_key: string;
  agent_id: string;
  agent_handle: string | null;
  last_at: string;
  preview: string | null;
  msg_count: number;
  pending_count: number;
};

export type ConversationItem = {
  /** "inbox" | "outbox" — direction. */
  kind: "inbox" | "outbox";
  id: string;
  /** Logical message behind a fan-out; channel posts share this across agents. */
  message_id?: string;
  agent_id: string;
  agent_handle?: string | null;
  agent_role?: string | null;
  from_kind?: "user" | "agent" | "system";
  from_id?: string | null;
  origin_channel?: string | null;
  status?: string;
  excerpt: string | null;
  at: string;
};

// Fleet Pulse work-state counts (ADR-0029 D1), served by GET /api/fleet.
export type FleetPulse = {
  running: number;
  needs_human: number;
  in_review: number;
  merge_queue: number;
  failed_24h: number;
  /** Pending+processing agent_inbox rows across all agents (not the Inbox badge). */
  agent_mail_count?: number;
};

export type ChannelMember = {
  member_kind: "user" | "agent";
  member_id: string;
  role: "owner" | "member";
  joined_at: string;
  handle?: string | null;
  status?: string | null;
  display_name: string;
};

export type Channel = {
  id: string;
  slug: string;
  name: string;
  kind: "channel" | "dm";
  description: string;
  created_by: string | null;
  archived_at: string | null;
  created_at: string;
  updated_at: string;
  members: ChannelMember[];
  member_count: number;
  joined: boolean;
};

export type ScheduledJob = {
  id: string;
  name: string;
  kind: "scheduled";
  cron_expr: string;
  timezone: string;
  agent_id: string | null;
  soul_template_id: string | null;
  soul_template_name: string | null;
  context_markdown: string;
  agent_cwd: string;
  enabled: boolean;
  next_run_at: string;
  last_run_at: string | null;
  run_count: number;
};

export type JobExecution = {
  id: string;
  agent_id: string | null;
  started_at: string;
  ended_at: string | null;
  agent_status: string | null;
  tmux_window: string | null;
};

export type SoulTemplate = {
  id: string;
  name: string;
  role: string;
  tagline: string | null;
};

export type WebhookHandler = {
  id: string;
  name: string;
  kind: "webhook";
  path: string;
  agent_id: string;
  enabled: boolean;
  rate_limit_per_min: number;
};

export type JobsList = {
  scheduled: ScheduledJob[];
  webhooks: WebhookHandler[];
};

// --- operator queue (ADR-0017 OC-3, MAQ-477) ------------------------------
// One deduplicated human-action row from the shared needs-human source: the
// watcher's operator_queue_state mirror, an open operator_cards row, or a
// parked pending_approval task. The dashboard never calls Linear.
export type OperatorEventKind =
  | "queue-entry"
  | "aging re-ping"
  | "observed"
  | "pending approval"
  | "card open";

export type OperatorCard = {
  /** Dataset leg the row came from (MAQ-477): the watcher mirror, an open
   * operator card, or a parked task. */
  source?: "queue" | "card" | "task";
  /** Provider issue id (or the synthetic task/card key when unmapped) — stable
   * key for the row. */
  issue_id: string;
  /** Board identifier, e.g. "MAQ-60". */
  issue_key: string;
  title: string;
  /** Linear issue URL, for the link out to the board. */
  url: string;
  /** Workflow state name at the last watcher observation. */
  board_state: string;
  /** Label stamps from the intake/provider Labels lineage + watcher sync. */
  labels: string[];
  /** Age anchor: state entry / first observation, ISO 8601. */
  queued_at: string;
  /** Most recent watcher-ledger event for this card, ISO 8601. */
  last_event_at: string;
  /** Human-readable last event kind. */
  last_event: OperatorEventKind;
};

import type { WatchdogBounds } from "@/lib/watchdog";

export type SystemHealth = {
  pg: {
    total: number;
    idle: number;
    waiting: number;
  };
  /** Freeze-watchdog bounds in force (MAQ-343): answers "why was my leg
   * killed" directly on the health card. */
  watchdog: WatchdogBounds;
  uptime_ms: number;
  pid: number;
  node_version: string;
  platform: string;
};

// --- artifacts (MAQ-382 / ADR-0012 S-1a) ---------------------------------
// Wire shape of `artifact/v1` from internal/artifact and the gateway.
export type Artifact = {
  id: string;
  agent_id: string;
  slug: string;
  hosted_slug: string;
  title: string;
  sha256: string;
  bytes: number;
  /** Forecast/real hosted URL written at publish time, even when hosting is off. */
  url_stub: string;
  hosting_enabled: boolean;
  contract: string;
  created_at: string;
  updated_at: string;
};

// --- task view + operator quick actions (MAQ-445) -----------------------
export type TaskAction = {
  verb: string;
  label: string;
  description?: string;
  /** Link actions carry a URL instead of executing a verb. */
  url?: string;
  /** Force merge is UI-only and must pass through a confirm dialog. */
  confirm?: boolean;
};

export type TaskDecision = {
  id: number;
  verb: string;
  actor: string;
  source: string;
  result: string;
  detail?: string;
  created_at: string;
};

export type TaskView = {
  id: string;
  title: string;
  body: string;
  status: string;
  priority: number;
  project_id: string | null;
  claimed_by: string | null;
  owner_agent_id: string | null;
  origin_channel: string | null;
  origin_chat_id: number | null;
  origin_thread_id: string | null;
  ticket_url: string | null;
  pr_url: string | null;
  created_at: string;
  status_since: string;
  snoozed_until: string | null;
};
