// Postgres helper used by specs to seed / clean / insert rows in
// the fixture DB that global-setup launched.

import { readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { Client } from "pg";

const STATE_FILE = path.join(tmpdir(), "maquinista-e2e-state.json");

// Worker processes don't inherit env vars mutated by globalSetup
// after they've spawned. Read pgUrl from the state file instead —
// globalSetup writes it there synchronously before any spec runs.
function resolvePgUrl(): string | undefined {
  if (process.env.MAQUINISTA_DASHBOARD_PG_URL) {
    return process.env.MAQUINISTA_DASHBOARD_PG_URL;
  }
  try {
    const state = JSON.parse(readFileSync(STATE_FILE, "utf8"));
    return state.pgUrl;
  } catch {
    return undefined;
  }
}

export function pgUrlFromState(): string | undefined {
  return resolvePgUrl();
}

/**
 * withDb(fn) opens a dedicated pg Client pointed at the fixture DB
 * for the duration of fn. The URL comes from MAQUINISTA_DASHBOARD_PG_URL
 * (set by global-setup for the main process) or, for spawned
 * workers that don't inherit the mutation, from the state file
 * global-setup wrote.
 */
export async function withDb<T>(fn: (client: Client) => Promise<T>): Promise<T> {
  const url = resolvePgUrl();
  if (!url) {
    throw new Error(
      "Postgres fixture URL unavailable (state file + env both unset)",
    );
  }
  const client = new Client({ connectionString: url });
  await client.connect();
  try {
    return await fn(client);
  } finally {
    await client.end();
  }
}

/**
 * cleanTables wipes the mailbox tables + agents in an order safe for
 * FK cascades. Used before each spec that expects a pristine DB.
 */
export async function cleanTables(): Promise<void> {
  await withDb(async (c) => {
    await c.query("TRUNCATE TABLE agent_turn_costs CASCADE");
    await c.query("TRUNCATE TABLE agent_outbox CASCADE");
    await c.query("TRUNCATE TABLE agent_inbox CASCADE");
    await c.query("TRUNCATE TABLE channels CASCADE");
    await c.query("TRUNCATE TABLE scheduled_jobs CASCADE");
    await c.query("TRUNCATE TABLE webhook_handlers CASCADE");
    await c.query("TRUNCATE TABLE operator_queue_state");
    await c.query("TRUNCATE TABLE operator_cards CASCADE");
    // Fleet-pulse specs seed task/operator rows; clear them so counts from
    // one spec never leak into the next.
    await c.query("TRUNCATE TABLE tasks CASCADE");
    await c.query("TRUNCATE TABLE agent_settings CASCADE");
    // artifacts.agent_id has no FK (durable bundle outlives agents) so the
    // agent cascade does not cover this table; truncate it explicitly.
    await c.query("TRUNCATE TABLE artifacts");
    await c.query("TRUNCATE TABLE task_operator_actions CASCADE");
    await c.query("TRUNCATE TABLE tasks CASCADE");
    await c.query("TRUNCATE TABLE agents CASCADE");
    // sandbox_egress_audit has NO FK on agents (migration 043 — the
    // security log outlives agent rows), so agents CASCADE does not
    // cover it; truncate explicitly.
    await c.query("TRUNCATE TABLE sandbox_egress_audit");
  });
}

/** insertTask writes one tasks row (the Fleet Pulse task-centric filter). */
export async function insertTask(params: {
  id: string;
  status: string;
  title?: string;
}): Promise<string> {
  const { id, status, title = id } = params;
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO tasks (id, title, status)
       VALUES ($1, $2, $3)
       ON CONFLICT (id) DO UPDATE SET title=EXCLUDED.title, status=EXCLUDED.status`,
      [id, title, status],
    );
  });
  return id;
}

/**
 * insertAgent writes a minimal agents + agent_settings row pair.
 * Returns the agent id so specs can chain assertions.
 */
export async function insertAgent(params: {
  id: string;
  runnerType?: string;
  role?: string;
  status?:
    | "running"
    | "working"
    | "spawning"
    | "idle"
    | "stopped"
    | "failed"
    | "dead"
    | "crashed"
    | "frozen"
    | "archived";
  lastSeen?: Date | null;
  tmuxWindow?: string | null;
  stopRequested?: boolean;
  persona?: string | null;
  handle?: string | null;
  taskId?: string | null;
}): Promise<string> {
  const {
    id,
    runnerType = "claude",
    role = "executor",
    status = "working",
    lastSeen = new Date(),
    tmuxWindow = "0:1",
    stopRequested = false,
    persona = null,
    handle = null,
    taskId = null,
  } = params;
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO agents
         (id, tmux_session, tmux_window, status, runner_type, role,
          last_seen, stop_requested, handle, task_id)
       VALUES ($1,'maquinista',$2,$3,$4,$5,$6,$7,$8,$9)
       ON CONFLICT (id) DO UPDATE SET
         status=EXCLUDED.status, last_seen=EXCLUDED.last_seen,
         tmux_window=EXCLUDED.tmux_window,
         stop_requested=EXCLUDED.stop_requested,
         task_id=EXCLUDED.task_id`,
      [
        id,
        tmuxWindow ?? "",
        status,
        runnerType,
        role,
        lastSeen,
        stopRequested,
        handle,
        taskId,
      ],
    );
    await c.query(
      `INSERT INTO agent_settings (agent_id, persona, roster)
       VALUES ($1, $2, '[]'::jsonb)
       ON CONFLICT (agent_id) DO UPDATE SET persona=EXCLUDED.persona`,
      [id, persona],
    );
  });
  return id;
}

/** insertOutbox writes one agent_outbox row and returns the id. */
export async function insertOutbox(
  agentId: string,
  text: string,
): Promise<string> {
  let id = "";
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO agent_outbox (agent_id, content)
       VALUES ($1, $2)
       RETURNING id`,
      [agentId, JSON.stringify({ text })],
    );
    id = r.rows[0].id;
  });
  return id;
}

/**
 * insertArtifact writes one published bundle (artifact/v1, migration 060).
 * The script attempts a host-origin fetch and records whether CSP blocked it;
 * the e2e spec reads that attribute from inside the sandboxed iframe.
 */
export async function insertArtifact(params: {
  agentId: string;
  slug: string;
  title?: string;
  html?: string;
}): Promise<string> {
  const {
    agentId,
    slug,
    title = "Twin Lab",
    html = `<!doctype html><html><body>
<h1>Twin Lab</h1>
<script>
  (async () => {
    let blocked = false;
    let cspViolation = "";
    document.addEventListener("securitypolicyviolation", (e) => {
      if (!cspViolation) {
        cspViolation = e.effectiveDirective || e.violatedDirective || "";
      }
    });
    try {
      await fetch(new URL("/healthz", location.href).href);
    } catch (_) {
      blocked = true;
    }
    // The violation event is dispatched asynchronously after the rejection.
    await new Promise((resolve) => setTimeout(resolve, 50));
    document.body.dataset.hostOrigin =
      blocked && cspViolation === "connect-src" ? "blocked" : "not-blocked";
  })();
</script>
</body></html>`,
  } = params;
  const hosted = `${slug}--${agentId}`;
  let id = "";
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO artifacts
         (agent_id, slug, hosted_slug, title, bundle, sha256, bytes, url_stub)
       VALUES ($1,$2,$3,$4,$5,'e2e',length($5),$6)
       ON CONFLICT (agent_id, slug) DO UPDATE SET bundle=EXCLUDED.bundle
       RETURNING id`,
      [agentId, slug, hosted, title, html, `/hosted/${hosted}`],
    );
    id = r.rows[0].id;
  });
  return id;
}

/** insertInbox writes one agent_inbox row in pending state. */
export async function insertInbox(
  agentId: string,
  text: string,
): Promise<string> {
  let id = "";
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO agent_inbox
         (agent_id, from_kind, content, status)
       VALUES ($1, 'user', $2, 'pending')
       RETURNING id`,
      [agentId, JSON.stringify({ text })],
    );
    id = r.rows[0].id;
  });
  return id;
}

/** insertTurnCost writes one agent_turn_costs row. */
export async function insertTurnCost(args: {
  agentId: string;
  model?: string;
  inputTokens?: number;
  outputTokens?: number;
  inputUsdCents?: number;
  outputUsdCents?: number;
  finishedAt?: Date;
}): Promise<number> {
  const {
    agentId,
    model = "test-model",
    inputTokens = 0,
    outputTokens = 0,
    inputUsdCents = 0,
    outputUsdCents = 0,
    finishedAt = new Date(),
  } = args;
  let id = 0;
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO agent_turn_costs
         (agent_id, model, input_tokens, output_tokens,
          input_usd_cents, output_usd_cents, started_at, finished_at)
       VALUES ($1,$2,$3,$4,$5,$6,$7,$7)
       RETURNING id`,
      [
        agentId,
        model,
        inputTokens,
        outputTokens,
        inputUsdCents,
        outputUsdCents,
        finishedAt,
      ],
    );
    id = r.rows[0].id;
  });
  return id;
}

/** insertOperatorCard writes one operator_queue_state mirror row — the
 * local table the OC-2 watcher maintains and the /operator view reads. */
export async function insertOperatorCard(args: {
  issueId: string;
  issueKey: string;
  title: string;
  url?: string;
  boardState?: string;
  queuedAt?: Date;
  entryAnnouncedAt?: Date | null;
  lastPingAt?: Date | null;
  operatorLabel?: boolean;
  active?: boolean;
}): Promise<void> {
  const {
    issueId,
    issueKey,
    title,
    url = `https://linear.app/brisaai/issue/${issueKey}`,
    boardState = "Todo",
    queuedAt = new Date(Date.now() - 3 * 86_400_000),
    entryAnnouncedAt = queuedAt,
    lastPingAt = queuedAt,
    operatorLabel = true,
    active = true,
  } = args;
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO operator_queue_state
         (issue_id, issue_key, title, url, board_state,
          operator_label, active, queued_at, entry_announced_at,
          last_ping_at, last_seen_at, updated_at)
       VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NOW(),NOW())
       ON CONFLICT (issue_id) DO UPDATE SET
         issue_key=EXCLUDED.issue_key, title=EXCLUDED.title,
         url=EXCLUDED.url, board_state=EXCLUDED.board_state,
         operator_label=EXCLUDED.operator_label,
         active=EXCLUDED.active, queued_at=EXCLUDED.queued_at,
         entry_announced_at=EXCLUDED.entry_announced_at,
         last_ping_at=EXCLUDED.last_ping_at, updated_at=NOW()`,
      [
        issueId,
        issueKey,
        title,
        url,
        boardState,
        operatorLabel,
        active,
        queuedAt,
        entryAnnouncedAt,
        lastPingAt,
      ],
    );
  });
}

/** insertOpenOperatorCard writes one open operator_cards row — the local
 * system of record the doctor/sidecar write. Used by the Needs-human pill
 * reconciliation spec (MAQ-477): a card without a queue row must appear both
 * in the pill and on the Operator page. */
export async function insertOpenOperatorCard(args: {
  kind?: string;
  dedupKey: string;
  agentId?: string;
  issueId?: string | null;
  issueKey?: string | null;
}): Promise<void> {
  const {
    kind = "first_token_stall",
    dedupKey,
    agentId = dedupKey,
    issueId = null,
    issueKey = null,
  } = args;
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO operator_cards
         (kind, dedup_key, agent_id, issue_id, issue_key, status)
       VALUES ($1,$2,$3,$4,$5,'open')`,
      [kind, dedupKey, agentId, issueId, issueKey],
    );
  });
}

/** insertScheduledJob writes one scheduled_jobs row. */
export async function insertScheduledJob(args: {
  name: string;
  agentId: string;
  cronExpr?: string;
  enabled?: boolean;
}): Promise<string> {
  const {
    name,
    agentId,
    cronExpr = "0 * * * *",
    enabled = true,
  } = args;
  let id = "";
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO scheduled_jobs
         (name, cron_expr, agent_id, prompt, enabled, next_run_at)
       VALUES ($1,$2,$3,$4,$5,$6)
       RETURNING id`,
      [
        name,
        cronExpr,
        agentId,
        JSON.stringify({ text: "placeholder" }),
        enabled,
        new Date(Date.now() + 3_600_000),
      ],
    );
    id = r.rows[0].id;
  });
  return id;
}

/** seedOperator inserts a PBKDF2-hashed operator credential.
 * Exposed for auth specs that need a known username/password. */
export async function seedOperator(username: string, password: string) {
  const { pbkdf2Sync, randomBytes } = await import("node:crypto");
  const salt = randomBytes(16).toString("hex");
  const iter = 1000; // fast for tests
  const hash = pbkdf2Sync(password, salt, iter, 32, "sha256").toString("hex");
  await withDb((c) =>
    c.query(
      `INSERT INTO operator_credentials
         (username, pbkdf2_hash, salt, iter)
       VALUES ($1,$2,$3,$4)
       ON CONFLICT (username) DO UPDATE SET
         pbkdf2_hash=EXCLUDED.pbkdf2_hash, salt=EXCLUDED.salt,
         iter=EXCLUDED.iter, failed_attempts=0, locked_until=NULL`,
      [username, hash, salt, iter],
    ),
  );
}

/** truncateAuth wipes sessions + credentials — used by auth specs. */
export async function truncateAuth() {
  await withDb(async (c) => {
    await c.query("TRUNCATE TABLE dashboard_sessions CASCADE");
    await c.query("TRUNCATE TABLE dashboard_audit CASCADE");
    await c.query("TRUNCATE TABLE operator_credentials CASCADE");
  });
}

/** countAudit returns the number of dashboard_audit rows with
 * matching action + ok filter. */
export async function countAudit(
  action: string,
  ok?: boolean,
): Promise<number> {
  return withDb(async (c) => {
    const where = ok === undefined ? "action = $1" : "action = $1 AND ok = $2";
    const params: unknown[] = ok === undefined ? [action] : [action, ok];
    const { rows } = await c.query(
      `SELECT COUNT(*)::int AS n FROM dashboard_audit WHERE ${where}`,
      params,
    );
    return rows[0].n as number;
  });
}

/** insertEgressRule writes one sandbox_egress_rules row (migration 043).
 * Rules are keyed by (agent, host, scheme) — upsert semantics. */
export async function insertEgressRule(args: {
  agentId: string;
  host: string;
  scheme?: string;
  credentialRef?: string | null;
}): Promise<void> {
  const { agentId, host, scheme = "https", credentialRef = null } = args;
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO sandbox_egress_rules (agent_id, host, scheme, credential_ref)
       VALUES ($1,$2,$3,$4)
       ON CONFLICT (agent_id, host, scheme) DO UPDATE SET
         credential_ref = EXCLUDED.credential_ref`,
      [agentId, host, scheme, credentialRef],
    );
  });
}

/** insertEgressAudit writes one sandbox_egress_audit row. Pass
 * allowed=false + a reason + status for a fail-closed block row. */
export async function insertEgressAudit(args: {
  agentId: string;
  host: string;
  method?: string;
  path?: string;
  allowed?: boolean;
  reason?: string;
  status?: number | null;
  bytes?: number | null;
  ts?: Date;
}): Promise<number> {
  const {
    agentId,
    host,
    method = "GET",
    path: p = "/",
    allowed = true,
    reason = "ok",
    status = 200,
    bytes = 0,
    ts = new Date(),
  } = args;
  return withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO sandbox_egress_audit
         (agent_id, ts, host, method, path, allowed, reason, status, bytes)
       VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
       RETURNING id`,
      [agentId, ts, host, method, p, allowed, reason, status, bytes],
    );
    return r.rows[0].id as number;
  });
}

/** insertWebhookHandler writes one webhook_handlers row. */
export async function insertWebhookHandler(args: {
  name: string;
  agentId: string;
  path?: string;
  enabled?: boolean;
}): Promise<string> {
  const { name, agentId, path = `/hook/${name}`, enabled = true } = args;
  let id = "";
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO webhook_handlers
         (name, path, secret, agent_id, prompt_template, enabled)
       VALUES ($1,$2,'seed-secret',$3,'{{ payload }}',$4)
       RETURNING id`,
      [name, path, agentId, enabled],
    );
    id = r.rows[0].id;
  });
  return id;
}
