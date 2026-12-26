import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertInbox,
  insertOutbox,
  pgUrlFromState,
} from "./support/db";

const dbRequired = () =>
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");

test.describe("agents list — live data", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("renders a seeded agent card with status dot and excerpt", async ({
    page,
  }) => {
    await insertAgent({ id: "alpha", persona: "planner" });
    await insertOutbox("alpha", "Fixed the webhook dedup bug");

    await page.goto("/agents");
    const card = page.getByTestId("agent-card-alpha");
    await expect(card).toBeVisible();
    await expect(card).toContainText("alpha");
    await expect(card).toContainText("claude");
    await expect(card).toContainText("Fixed the webhook dedup bug");
    await expect(card).toContainText("#planner");
    await expect(page.getByTestId("agent-status-dot").first()).toHaveClass(
      /bg-status-success/,
    );
  });

  test("second agent appears without reload (SSE invalidation)", async ({
    page,
  }) => {
    await insertAgent({ id: "one" });
    await page.goto("/agents");
    await expect(page.getByTestId("agent-card-one")).toBeVisible();
    await expect(page.getByTestId("dash-stream-status")).toHaveAttribute(
      "data-sse-status",
      "open",
      { timeout: 5000 },
    );

    await insertAgent({ id: "two" });
    // Inserting an outbox row fires agent_outbox_new → SSE →
    // invalidate agents → refetch.
    await insertOutbox("two", "hello from two");

    await expect(page.getByTestId("agent-card-two")).toBeVisible({
      timeout: 5000,
    });
    await expect(page.getByTestId("agent-card-two")).toContainText(
      "hello from two",
    );
  });

  test("default view is recent; search reaches a terminated session", async ({
    page,
  }) => {
    await insertAgent({ id: "recent" });
    await insertAgent({
      id: "old-stopped",
      handle: "reviewer-old-handle",
      status: "stopped",
      lastSeen: new Date(Date.now() - 30 * 24 * 60 * 60 * 1000),
    });

    await page.goto("/agents");
    await expect(page.getByTestId("agent-card-recent")).toBeVisible();
    await expect(page.getByTestId("agent-card-old-stopped")).toHaveCount(0);

    await page.getByTestId("agents-search").fill("reviewer-old-handle");
    await expect(page.getByTestId("agent-card-old-stopped")).toBeVisible({
      timeout: 5000,
    });
  });

  test("state filter can switch the view to stopped sessions", async ({
    page,
  }) => {
    await insertAgent({ id: "recent" });
    await insertAgent({
      id: "terminated",
      status: "stopped",
      lastSeen: new Date(Date.now() - 2 * 24 * 60 * 60 * 1000),
    });

    await page.goto("/agents");
    await expect(page.getByTestId("agent-card-recent")).toBeVisible();
    await expect(page.getByTestId("agent-card-terminated")).toHaveCount(0);

    await page
      .getByTestId("agents-state-filters")
      .getByRole("button", { name: "Stopped" })
      .click();
    await expect(page.getByTestId("agent-card-terminated")).toBeVisible();
    await expect(page.getByTestId("agent-card-recent")).toHaveCount(0);
  });

  test("unread inbox badge reflects pending rows", async ({ page }) => {
    await insertAgent({ id: "inboxy" });
    await insertInbox("inboxy", "please help");
    await insertInbox("inboxy", "still waiting");

    await page.goto("/agents");
    const card = page.getByTestId("agent-card-inboxy");
    await expect(card).toBeVisible();
    await expect(card.getByTestId("agent-unread-badge")).toContainText("2");
  });

  test("stop_requested agent shows red status dot", async ({ page }) => {
    await insertAgent({ id: "angry", stopRequested: true });
    await page.goto("/agents");
    const card = page.getByTestId("agent-card-angry");
    await expect(card).toBeVisible();
    await expect(card).toHaveAttribute("data-dot", "red");
  });

  test("amber when a live pane has been quiet for 10 minutes", async ({
    page,
  }) => {
    const oldSeen = new Date(Date.now() - 11 * 60_000);
    await insertAgent({ id: "sleepy", lastSeen: oldSeen });
    await page.goto("/agents");
    const card = page.getByTestId("agent-card-sleepy");
    await expect(card).toBeVisible();
    await expect(card).toHaveAttribute("data-dot", "amber");
  });
});
