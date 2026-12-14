import { describe, expect, it, vi } from "vitest";

import {
  excerptFromContent,
  listAgents,
  listConversations,
  listGlobalInbox,
  listInbox,
  listOperatorCards,
  listOutbox,
} from "./queries";

describe("excerptFromContent", () => {
  it("returns null for null / undefined", () => {
    expect(excerptFromContent(null)).toBeNull();
    expect(excerptFromContent(undefined)).toBeNull();
  });

  it("truncates long strings with ellipsis", () => {
    const long = "x".repeat(200);
    const got = excerptFromContent(long, 50);
    expect(got?.length).toBe(50);
    expect(got?.endsWith("…")).toBe(true);
  });

  it("prefers .text then .body then .message", () => {
    expect(excerptFromContent({ text: "hi" })).toBe("hi");
    expect(excerptFromContent({ body: "hey" })).toBe("hey");
    expect(excerptFromContent({ message: "yo" })).toBe("yo");
  });

  it("falls back to JSON.stringify for unknown shapes", () => {
    expect(excerptFromContent({ weird: 42 })).toContain("weird");
  });
});

function mockPool(rowsByCall: unknown[][]) {
  let call = 0;
  return {
    query: vi.fn(async () => {
      const rows = rowsByCall[call++] ?? [];
      return { rows };
    }),
  } as unknown as import("pg").Pool;
}

describe("listAgents", () => {
  it("maps db rows to AgentListItem with ISO dates + excerpt", async () => {
    const now = new Date("2026-04-17T10:00:00Z");
    const pool = mockPool([
      [
        {
          id: "main",
          handle: "@main",
          runner: "claude",
          model: null,
          role: "executor",
          status: "idle",
          stop_requested: false,
          tmux_window: "0:1",
          started_at: now,
          last_seen: now,
          last_outbox_content: { text: "Fixed the dedup" },
          last_outbox_at: now,
          unread_inbox_count: 2,
          persona: "planner",
        },
      ],
    ]);
    const agents = await listAgents(pool);
    expect(agents).toHaveLength(1);
    expect(agents[0]).toMatchObject({
      id: "main",
      handle: "@main",
      runner: "claude",
      role: "executor",
      status: "idle",
      stop_requested: false,
      last_outbox_excerpt: "Fixed the dedup",
      unread_inbox_count: 2,
      persona: "planner",
    });
    expect(agents[0].started_at).toBe(now.toISOString());
    expect(agents[0].last_outbox_at).toBe(now.toISOString());
  });

  it("handles null last_seen and absent outbox", async () => {
    const now = new Date("2026-04-17T10:00:00Z");
    const pool = mockPool([
      [
        {
          id: "m",
          handle: null,
          runner: "claude",
          model: null,
          role: "executor",
          status: "idle",
          stop_requested: false,
          tmux_window: null,
          started_at: now,
          last_seen: null,
          last_outbox_content: null,
          last_outbox_at: null,
          unread_inbox_count: 0,
          persona: null,
        },
      ],
    ]);
    const agents = await listAgents(pool);
    expect(agents[0].last_seen).toBeNull();
    expect(agents[0].last_outbox_excerpt).toBeNull();
    expect(agents[0].last_outbox_at).toBeNull();
  });
});

describe("listInbox", () => {
  it("enforces limit ≤ 200 and orders DESC", async () => {
    const pool = mockPool([[]]);
    await listInbox(pool, "main", { limit: 9999 });
    const args = (pool.query as unknown as { mock: { calls: unknown[][] } })
      .mock.calls[0];
    const sql = String(args[0]);
    expect(sql).toContain("LIMIT 200");
    expect(sql).toContain("ORDER BY enqueued_at DESC");
  });

  it("adds a cursor predicate when `before` is set", async () => {
    const pool = mockPool([[]]);
    await listInbox(pool, "main", { before: "2026-04-17T00:00:00Z" });
    const args = (pool.query as unknown as { mock: { calls: unknown[][] } })
      .mock.calls[0];
    const sql = String(args[0]);
    const params = args[1] as unknown[];
    expect(sql).toContain("enqueued_at < $2");
    expect(params[1]).toBe("2026-04-17T00:00:00Z");
  });
});

describe("listGlobalInbox", () => {
  it("defaults to pending+processing, caps limit at 200", async () => {
    const pool = mockPool([[]]);
    await listGlobalInbox(pool, { limit: 9999 });
    const args = (pool.query as unknown as { mock: { calls: unknown[][] } })
      .mock.calls[0];
    const sql = String(args[0]);
    const params = args[1] as unknown[];
    expect(sql).toContain("LIMIT 200");
    expect(sql).toContain("JOIN agents");
    expect(sql).toContain("ORDER BY i.enqueued_at DESC");
    expect(params[0]).toEqual(["pending", "processing", "failed", "dead"]);
  });

  it("accepts a custom status filter", async () => {
    const pool = mockPool([[]]);
    await listGlobalInbox(pool, { status: ["failed", "dead"] });
    const args = (pool.query as unknown as { mock: { calls: unknown[][] } })
      .mock.calls[0];
    const params = args[1] as unknown[];
    expect(params[0]).toEqual(["failed", "dead"]);
  });

  it("maps rows with agent_handle and excerpt", async () => {
    const now = new Date("2026-04-18T10:00:00Z");
    const pool = mockPool([
      [
        {
          id: "i1",
          agent_id: "a1",
          agent_handle: "coder",
          from_kind: "user",
          from_id: null,
          status: "pending",
          origin_channel: "telegram",
          origin_user_id: "42",
          content: { text: "Please fix the dedup bug" },
          enqueued_at: now,
        },
      ],
    ]);
    const items = await listGlobalInbox(pool);
    expect(items).toHaveLength(1);
    expect(items[0]).toMatchObject({
      id: "i1",
      agent_id: "a1",
      agent_handle: "coder",
      excerpt: "Please fix the dedup bug",
      enqueued_at: now.toISOString(),
    });
  });
});

describe("listConversations", () => {
  it("issues one query with a CTE merging inbox + outbox", async () => {
    const pool = mockPool([[]]);
    await listConversations(pool);
    const args = (pool.query as unknown as { mock: { calls: unknown[][] } })
      .mock.calls[0];
    const sql = String(args[0]);
    expect(sql).toContain("WITH last_msg AS");
    expect(sql).toContain("FROM agent_inbox");
    expect(sql).toContain("FROM agent_outbox");
    expect(sql).toContain("ORDER BY lm.last_at DESC");
    expect(sql).toContain("LIMIT 50");
    // Fallback to agent_id when conversation_id is null — crucial
    // for single-agent Telegram topic chats which don't populate
    // conversation_id. Without this the feed silently drops every
    // real-world message.
    expect(sql).toContain("COALESCE(conversation_id::text, agent_id)");
  });

  it("caps limit at 200", async () => {
    const pool = mockPool([[]]);
    await listConversations(pool, 9999);
    const sql = String(
      (pool.query as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0][0],
    );
    expect(sql).toContain("LIMIT 200");
  });

  it("maps rows with preview excerpt + pending_count + thread_key", async () => {
    const now = new Date("2026-04-18T10:00:00Z");
    const pool = mockPool([
      [
        {
          conversation_id: "c1",
          thread_key: "c1",
          agent_id: "a1",
          agent_handle: null,
          last_at: now,
          preview: { text: "Here's the plan" },
          msg_count: 7,
          pending_count: 2,
        },
      ],
    ]);
    const rows = await listConversations(pool);
    expect(rows).toHaveLength(1);
    expect(rows[0]).toMatchObject({
      conversation_id: "c1",
      thread_key: "c1",
      agent_id: "a1",
      agent_handle: null,
      preview: "Here's the plan",
      msg_count: 7,
      pending_count: 2,
    });
    expect(rows[0].last_at).toBe(now.toISOString());
  });

  it("keeps conversation_id null and thread_key=agent_id for single-agent chats", async () => {
    const now = new Date("2026-04-18T10:00:00Z");
    const pool = mockPool([
      [
        {
          conversation_id: null,
          thread_key: "t-1-1",
          agent_id: "t-1-1",
          agent_handle: "coder",
          last_at: now,
          preview: { text: "ack" },
          msg_count: 3,
          pending_count: 0,
        },
      ],
    ]);
    const [row] = await listConversations(pool);
    expect(row.conversation_id).toBeNull();
    expect(row.thread_key).toBe("t-1-1");
    expect(row.agent_id).toBe("t-1-1");
  });
});

describe("listOutbox", () => {
  it("uses created_at column + cursor shape", async () => {
    const pool = mockPool([[]]);
    await listOutbox(pool, "main", { before: "2026-04-17T00:00:00Z" });
    const args = (pool.query as unknown as { mock: { calls: unknown[][] } })
      .mock.calls[0];
    const sql = String(args[0]);
    expect(sql).toContain("created_at < $2");
    expect(sql).toContain("ORDER BY created_at DESC");
  });
});

describe("listOperatorCards", () => {
  it("reads only active operator-labelled mirror rows, oldest first", async () => {
    const pool = mockPool([[]]);
    await listOperatorCards(pool);
    const sql = String(
      (pool.query as unknown as { mock: { calls: unknown[][] } }).mock
        .calls[0][0],
    );
    expect(sql).toContain("FROM operator_queue_state");
    expect(sql).toContain("operator_label = TRUE");
    expect(sql).toContain("active = TRUE");
    expect(sql).toContain("closed_at IS NULL");
    expect(sql).toContain("ORDER BY COALESCE(queued_at");
    // The view must never call Linear; the mirror is the only source.
    expect(sql.toLowerCase()).not.toContain("linear");
  });

  it("maps mirror timestamps + last-event ledger to the wire shape", async () => {
    const queued = new Date("2026-12-10T09:00:00Z");
    const pinged = new Date("2026-12-12T09:00:00Z");
    const pool = mockPool([
      [
        {
          issue_id: "op-1",
          issue_key: "MAQ-60",
          title: "Walk the P0 premise gate",
          url: "https://linear.app/brisaai/issue/MAQ-60",
          board_state: "Todo",
          operator_label: true,
          pipeline_label: false,
          queued_at: queued,
          last_event_at: pinged,
          last_event: "aging re-ping",
        },
      ],
    ]);
    const cards = await listOperatorCards(pool);
    expect(cards).toHaveLength(1);
    expect(cards[0]).toMatchObject({
      issue_id: "op-1",
      issue_key: "MAQ-60",
      title: "Walk the P0 premise gate",
      url: "https://linear.app/brisaai/issue/MAQ-60",
      board_state: "Todo",
      labels: ["operator"],
      last_event: "aging re-ping",
    });
    expect(cards[0].queued_at).toBe(queued.toISOString());
    expect(cards[0].last_event_at).toBe(pinged.toISOString());
  });

  it("surfaces a machine label when a card was mis-filed", async () => {
    const pool = mockPool([
      [
        {
          issue_id: "op-2",
          issue_key: "MAQ-61",
          title: "Mixed queue-class card",
          url: "https://linear.app/brisaai/issue/MAQ-61",
          board_state: "Todo",
          operator_label: true,
          pipeline_label: true,
          queued_at: new Date("2026-12-10T09:00:00Z"),
          last_event_at: new Date("2026-12-10T09:00:00Z"),
          last_event: "queue-entry",
        },
      ],
    ]);
    const [card] = await listOperatorCards(pool);
    expect(card.labels).toEqual(["operator", "pipeline/heal"]);
  });
});
