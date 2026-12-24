import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertInbox,
  withDb,
} from "./support/db";

// MAQ-474 — /inbox and the bottom-nav badge read the same external-signal
// dataset: scheduled/webhook rows in pending, processing, failed, or dead.
// Internal user/agent/system mail is agent mail and belongs on Agents/Fleet.
async function insertExternalInbox(
  agentId: string,
  text: string,
  fromKind: "webhook" | "scheduled" = "webhook",
  status = "pending",
): Promise<string> {
  let id = "";
  await withDb(async (c) => {
    const r = await c.query(
      `INSERT INTO agent_inbox
         (agent_id, from_kind, origin_channel, content, status)
       VALUES ($1, $2, $3, $4, $5)
       RETURNING id`,
      [agentId, fromKind, fromKind, JSON.stringify({ text }), status],
    );
    id = r.rows[0].id;
  });
  return id;
}

test.describe("global inbox feed", () => {
  test.beforeEach(async () => {
    await cleanTables();
  });

  test("lists actionable external signals and excludes internal mail and processed history", async ({
    page,
  }) => {
    await insertAgent({ id: "a1", handle: "alpha" });
    await insertAgent({ id: "a2", handle: "bravo" });
    await insertExternalInbox("a1", "alpha webhook pending", "webhook");
    await insertExternalInbox("a2", "bravo scheduled processing", "scheduled", "processing");
    await insertExternalInbox("a2", "bravo webhook failed", "webhook", "failed");
    const done = await insertExternalInbox("a2", "bravo done", "webhook");
    await withDb((c) =>
      c.query(`UPDATE agent_inbox SET status = 'processed' WHERE id = $1`, [
        done,
      ]),
    );
    await insertInbox("a1", "internal user mail");

    await page.goto("/inbox");

    const list = page.getByTestId("inbox-list");
    await expect(list).toBeVisible();

    const rows = page.locator('[data-testid^="inbox-row-"]');
    await expect(rows).toHaveCount(3);
    await expect(page.getByText("alpha webhook pending")).toBeVisible();
    await expect(page.getByText("bravo scheduled processing")).toBeVisible();
    await expect(page.getByText("bravo webhook failed")).toBeVisible();
    await expect(page.getByText("bravo done")).toHaveCount(0);
    await expect(page.getByText("internal user mail")).toHaveCount(0);
    await expect(page.getByTestId("nav-inbox-badge")).toHaveText("3");
  });

  test("narrows to pending+processing when ?status= is passed", async ({
    request,
  }) => {
    await insertAgent({ id: "f1", handle: "filter" });
    await insertExternalInbox("f1", "still pending", "webhook", "pending");
    const done = await insertExternalInbox("f1", "already done", "webhook");
    await withDb((c) =>
      c.query(`UPDATE agent_inbox SET status = 'processed' WHERE id = $1`, [
        done,
      ]),
    );

    const res = await request.get("/api/inbox?status=pending,processing");
    expect(res.ok()).toBe(true);
    const body = await res.json();
    const texts = body.items.map((r: { excerpt: string | null }) => r.excerpt);
    expect(texts).toContain("still pending");
    expect(texts).not.toContain("already done");
  });

  test("internal agent mail alone leaves the badge hidden and page empty", async ({
    page,
  }) => {
    await insertAgent({ id: "lonely", handle: "lonely" });
    await insertInbox("lonely", "mail queued to an agent");
    await page.goto("/inbox");
    await expect(page.getByTestId("inbox-empty")).toBeVisible();
    await expect(page.getByTestId("nav-inbox-badge")).toHaveCount(0);
  });

  test("row link navigates to the owning agent", async ({ page }) => {
    await insertAgent({ id: "t-1-1", handle: "coder" });
    await insertExternalInbox("t-1-1", "please refactor");
    await page.goto("/inbox");
    const row = page.locator('[data-testid^="inbox-row-"]').first();
    await expect(row).toBeVisible();
    await page.getByRole("link", { name: "coder" }).click();
    await expect(page).toHaveURL(/\/agents\/t-1-1\?tab=inbox/);
  });
});
