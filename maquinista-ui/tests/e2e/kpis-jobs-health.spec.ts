import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertInbox,
  insertOutbox,
  insertScheduledJob,
  insertTask,
  insertWebhookHandler,
  pgUrlFromState,
} from "./support/db";

const dbRequired = () =>
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");

test.describe("Fleet Pulse on /agents", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("running tile updates within 2 s of a new live agent via SSE", async ({ page }) => {
    await insertAgent({ id: "fleet-one" });
    await page.goto("/agents");

    const tile = page.getByTestId("fleet-running");
    await expect(tile).toBeVisible();
    await expect(tile).toContainText("1");

    // Insert a second live agent and fire an outbox event — SSE should
    // invalidate both the list and the fleet counts.
    await insertAgent({ id: "fleet-two" });
    await insertOutbox("fleet-two", "hello fleet");

    await expect(tile).toContainText("2", { timeout: 2000 });
  });

  test("tiles reflect the seeded fleet and render zero state muted", async ({ page }) => {
    await insertAgent({ id: "alpha" });
    await insertAgent({ id: "beta" });
    await insertInbox("alpha", "hi");
    await insertInbox("alpha", "still there?");

    await page.goto("/agents");
    const strip = page.getByTestId("fleet-pulse");
    await expect(strip).toBeVisible();
    await expect(page.getByTestId("fleet-running")).toContainText("2");
    await expect(page.getByTestId("fleet-needs-human")).toContainText("0");
    await expect(page.getByTestId("fleet-in-review")).toContainText("0");
    await expect(page.getByTestId("fleet-merge-queue")).toContainText("0");
    await expect(page.getByTestId("fleet-failed-24h")).toContainText("0");
    await expect(page.getByTestId("fleet-needs-human")).toHaveAttribute(
      "data-zero",
      "true",
    );
    // No cost surface remains on /agents.
    await expect(page.getByText(/Tokens|Today \$|Month proj|cost/i)).toHaveCount(0);
  });

  test("running tile filters the list to the live sessions it counted", async ({ page }) => {
    await insertAgent({ id: "live-running" });
    await insertAgent({ id: "live-idle", status: "idle" });
    await insertAgent({ id: "failed-other", status: "failed" });
    await page.goto("/agents");

    // The Running count includes idle panes; the tile must deep-link to the
    // same state set or the count and the filtered list disagree.
    await expect(page.getByTestId("fleet-running")).toContainText("2");
    await page.getByTestId("fleet-running").click();
    await expect(page).toHaveURL(/\/agents\?state=running(,|%2C)idle$/);
    await expect(page.getByTestId("agent-card-live-running")).toBeVisible();
    await expect(page.getByTestId("agent-card-live-idle")).toBeVisible();
    await expect(page.getByTestId("agent-card-failed-other")).toHaveCount(0);
  });

  test("task-centric tiles filter the list through each agent's task", async ({ page }) => {
    await insertTask({ id: "task-review", status: "review" });
    await insertTask({ id: "task-merge", status: "ready_to_merge" });
    await insertTask({ id: "task-done", status: "done" });
    await insertAgent({
      id: "review-agent",
      handle: "reviewer-maq458",
      taskId: "task-review",
    });
    await insertAgent({
      id: "merge-agent",
      handle: "merger-maq458",
      taskId: "task-merge",
    });
    await insertAgent({
      id: "done-agent",
      handle: "implementer-maq458",
      taskId: "task-done",
    });

    await page.goto("/agents");
    await expect(page.getByTestId("fleet-in-review")).toContainText("1");
    await page.getByTestId("fleet-in-review").click();
    await expect(page).toHaveURL(/task_status=review/);
    await expect(page.getByTestId("agents-task-status-filter")).toContainText(
      "review",
    );
    await expect(page.getByTestId("agent-card-review-agent")).toBeVisible();
    await expect(page.getByTestId("agent-card-merge-agent")).toHaveCount(0);
    await expect(page.getByTestId("agent-card-done-agent")).toHaveCount(0);

    await page.getByTestId("agents-reset-filters").click();
    await expect(page.getByTestId("agent-card-merge-agent")).toBeVisible();
    await page.getByTestId("fleet-merge-queue").click();
    await expect(page).toHaveURL(/task_status=ready_to_merge/);
    await expect(page.getByTestId("agent-card-merge-agent")).toBeVisible();
    await expect(page.getByTestId("agent-card-review-agent")).toHaveCount(0);
  });

  test("Needs human deep-links to the Operator queue", async ({ page }) => {
    await insertAgent({ id: "nav-agent" });
    await page.goto("/agents");

    await page.getByTestId("fleet-running").click();
    await expect(page).toHaveURL(/state=running(,|%2C)idle/);

    await page.goto("/agents");
    await page.getByTestId("fleet-needs-human").click();
    await expect(page).toHaveURL(/\/inbox\?filter=actions$/);

    await page.goto("/agents");
    await page.getByTestId("fleet-in-review").click();
    await expect(page).toHaveURL(/\/agents\?task_status=review$/);

    await page.goto("/agents");
    await page.getByTestId("fleet-merge-queue").click();
    await expect(page).toHaveURL(/\/agents\?task_status=ready_to_merge$/);

    await page.goto("/agents");
    await page.getByTestId("fleet-failed-24h").click();
    await expect(page).toHaveURL(/\/agents\?state=failed(,|%2C)frozen$/);
  });

  test("system health card reports pool stats", async ({ page }) => {
    await insertAgent({ id: "solo" });
    await page.goto("/agents");
    const h = page.getByTestId("system-health-card");
    await expect(h).toBeVisible();
    await expect(page.getByTestId("health-pg")).toContainText("pg:");
    await expect(page.getByTestId("health-uptime")).toContainText("up ");
  });
});

test.describe("jobs page", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("renders scheduled jobs and webhook handlers", async ({ page }) => {
    await insertAgent({ id: "j" });
    await insertScheduledJob({ name: "nightly-sync", agentId: "j" });
    await insertScheduledJob({
      name: "weekly-audit",
      agentId: "j",
      enabled: false,
      cronExpr: "0 9 * * MON",
    });
    await insertWebhookHandler({ name: "gh-push", agentId: "j" });

    await page.goto("/jobs");
    await expect(page.getByTestId("jobs-page")).toBeVisible();
    await expect(page.getByTestId("scheduled-nightly-sync")).toContainText(
      "nightly-sync",
    );
    await expect(page.getByTestId("scheduled-weekly-sync")).not.toBeVisible({
      timeout: 100,
    });
    await expect(page.getByTestId("scheduled-weekly-audit")).toContainText(
      "disabled",
    );
    await expect(page.getByTestId("webhook-gh-push")).toContainText(
      "/hook/gh-push",
    );
  });

  test("empty state when no jobs", async ({ page }) => {
    await page.goto("/jobs");
    await expect(page.getByTestId("jobs-scheduled-empty")).toBeVisible();
    await expect(page.getByTestId("jobs-webhooks-empty")).toBeVisible();
  });

  test("jobs list updates within 2 s of a scheduled_jobs INSERT via SSE", async ({ page }) => {
    await insertAgent({ id: "sse-jobs-agent" });
    await page.goto("/jobs");

    // Page starts with no scheduled jobs.
    await expect(page.getByTestId("jobs-scheduled-empty")).toBeVisible();

    // Insert a job while the page is open — SSE should push the invalidation.
    await insertScheduledJob({ name: "sse-new-job", agentId: "sse-jobs-agent" });

    await expect(page.getByTestId("scheduled-sse-new-job")).toBeVisible({ timeout: 2000 });
  });
});
