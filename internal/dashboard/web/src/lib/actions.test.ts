import { describe, expect, it, vi } from "vitest";
import type { Pool } from "pg";

import { renameAgent, spawnAgentFromDashboard } from "./actions";

function mockPoolWith(
  queryImpl: (sql: string, params: unknown[]) => Promise<unknown>,
): Pool {
  return {
    query: vi.fn(async (sql: string, params: unknown[]) =>
      queryImpl(sql, params),
    ),
  } as unknown as Pool;
}

describe("renameAgent", () => {
  it("returns 'updated' on a successful UPDATE", async () => {
    const pool = mockPoolWith(async () => ({ rowCount: 1 }));
    const result = await renameAgent(pool, "a1", "coder");
    expect(result).toBe("updated");
  });

  it("returns 'not_found' when no row matches", async () => {
    const pool = mockPoolWith(async () => ({ rowCount: 0 }));
    const result = await renameAgent(pool, "missing", "coder");
    expect(result).toBe("not_found");
  });

  it("returns 'conflict' on Postgres 23505 unique-violation", async () => {
    const pool = mockPoolWith(async () => {
      const err: Error & { code?: string } = new Error("duplicate key");
      err.code = "23505";
      throw err;
    });
    const result = await renameAgent(pool, "a1", "coder");
    expect(result).toBe("conflict");
  });

  it("rethrows non-conflict errors", async () => {
    const pool = mockPoolWith(async () => {
      throw new Error("connection lost");
    });
    await expect(renameAgent(pool, "a1", "coder")).rejects.toThrow(
      "connection lost",
    );
  });

  it("rejects the reserved `t-` prefix", async () => {
    // renameAgent itself doesn't validate the regex; its caller does.
    // Confirm that — this test pins the contract so G.5 can re-use it
    // safely for spawn without double-validating.
    const pool = mockPoolWith(async () => ({ rowCount: 1 }));
    const result = await renameAgent(pool, "any", "t-1-1");
    expect(result).toBe("updated"); // no regex guard in the helper
  });

  it("passes null through to clear the handle", async () => {
    const capture = vi.fn(async () => ({ rowCount: 1 }));
    const pool = {
      query: capture,
    } as unknown as Pool;
    await renameAgent(pool, "a1", null);
    expect(capture.mock.calls[0][1]).toEqual(["a1", null]);
  });
});

describe("spawnAgentFromDashboard (validation branches)", () => {
  // Only the early-exit branches can be tested without a real client
  // — the happy path opens a transaction via pool.connect(), which
  // the simple mock doesn't cover. The happy path is exercised in
  // the Playwright spec against a real Postgres.

  it("returns invalid_handle for regex failures", async () => {
    const pool = {
      query: vi.fn(),
    } as unknown as Pool;
    const result = await spawnAgentFromDashboard(pool, {
      handle: "BadCase",
      runner: "claude",
      model: null,
      soulTemplateID: "coder",
      cwd: "/tmp",
    });
    expect(result.kind).toBe("invalid_handle");
  });

  it("returns invalid_handle for the reserved `t-` prefix", async () => {
    const pool = {
      query: vi.fn(),
    } as unknown as Pool;
    const result = await spawnAgentFromDashboard(pool, {
      handle: "t-1-1",
      runner: "claude",
      model: null,
      soulTemplateID: "coder",
      cwd: "/tmp",
    });
    expect(result.kind).toBe("invalid_handle");
  });

  it("returns invalid_soul_template when the template is unknown", async () => {
    const pool = {
      query: vi.fn(async () => ({ rows: [] })),
    } as unknown as Pool;
    const result = await spawnAgentFromDashboard(pool, {
      handle: "coder",
      runner: "claude",
      model: null,
      soulTemplateID: "does-not-exist",
      cwd: "/tmp",
    });
    expect(result.kind).toBe("invalid_soul_template");
  });

  it("clones a2a_envelope into agent_souls (ADR-0018 D1)", async () => {
    // The happy path runs in a transaction, so mock pool.connect() and
    // capture the soul-clone INSERT: its column list AND the SELECT must
    // both carry a2a_envelope, or the spawned agent renders without the
    // protocol section — the exact failure mode D1 eliminates.
    const soulInserts: string[] = [];
    const client = {
      query: vi.fn(async (sql: string) => {
        if (sql.includes("INSERT INTO agent_souls")) soulInserts.push(sql);
        if (sql.startsWith("SELECT 1 FROM soul_templates")) return { rows: [] };
        return { rows: [], rowCount: 1 };
      }),
      release: vi.fn(),
    };
    const pool = {
      query: vi.fn(async () => ({ rows: [1] })),
      connect: vi.fn(async () => client),
    } as unknown as Pool;

    const result = await spawnAgentFromDashboard(pool, {
      handle: "coder",
      runner: "claude",
      model: null,
      soulTemplateID: "default",
      cwd: "/tmp",
    });
    expect(result).toEqual({ kind: "created", id: "coder" });
    expect(soulInserts).toHaveLength(1);
    const insert = soulInserts[0];
    const columns = insert.slice(
      insert.indexOf("("),
      insert.indexOf(")"),
    );
    expect(columns).toContain("a2a_envelope");
    const select = insert.slice(insert.indexOf("SELECT"));
    expect(select).toContain("a2a_envelope");
  });

  it("clones the template's optional VM sizing into agent_souls (MAQ-292)", async () => {
    // Same clone path as CreateFromTemplate in Go: a dashboard spawn must
    // carry vcpus/mem_mib or a light template boots at the fleet default.
    const soulInserts: string[] = [];
    const client = {
      query: vi.fn(async (sql: string) => {
        if (sql.includes("INSERT INTO agent_souls")) soulInserts.push(sql);
        if (sql.startsWith("SELECT 1 FROM soul_templates")) return { rows: [] };
        return { rows: [], rowCount: 1 };
      }),
      release: vi.fn(),
    };
    const pool = {
      query: vi.fn(async () => ({ rows: [1] })),
      connect: vi.fn(async () => client),
    } as unknown as Pool;

    const result = await spawnAgentFromDashboard(pool, {
      handle: "sized",
      runner: "pi",
      model: null,
      soulTemplateID: "light",
      cwd: "/tmp",
    });
    expect(result).toEqual({ kind: "created", id: "sized" });
    expect(soulInserts).toHaveLength(1);
    const insert = soulInserts[0];
    const columns = insert.slice(
      insert.indexOf("("),
      insert.indexOf(")"),
    );
    expect(columns).toContain("vcpus");
    expect(columns).toContain("mem_mib");
    const select = insert.slice(insert.indexOf("SELECT"));
    expect(select).toContain("vcpus");
    expect(select).toContain("mem_mib");
  });
});
