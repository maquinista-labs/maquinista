// Operator queue E2E tests (ADR-0017 OC-3) — the dashboard answers "what do
// I owe the machine" from the local watcher mirror, never Linear.
// Requires a live Postgres fixture (skipped otherwise).

import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertOperatorCard,
  pgUrlFromState,
} from "./support/db";

const dbRequired = () =>
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");

test.describe("operator page", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("shows the explicit empty state when no human action is pending", async ({
    page,
  }) => {
    await page.goto("/operator");
    await expect(page.getByTestId("operator-page")).toBeVisible();
    await expect(page.getByTestId("operator-empty")).toHaveText(
      "no human action pending",
    );
  });

  test("lists active operator cards oldest first with link + age + last event", async ({
    page,
  }) => {
    const now = Date.now();
    // Seed the newer card first so the rendered order proves the age sort.
    await insertOperatorCard({
      issueId: "op-new",
      issueKey: "MAQ-101",
      title: "Approve the sandbox cutover",
      queuedAt: new Date(now - 2 * 86_400_000),
      entryAnnouncedAt: new Date(now - 2 * 86_400_000),
      lastPingAt: new Date(now - 2 * 86_400_000),
    });
    await insertOperatorCard({
      issueId: "op-old",
      issueKey: "MAQ-60",
      title: "Run the P0 premise gate",
      url: "https://linear.app/brisaai/issue/MAQ-60",
      queuedAt: new Date(now - 5 * 86_400_000),
      entryAnnouncedAt: new Date(now - 5 * 86_400_000),
      lastPingAt: new Date(now - 1 * 86_400_000),
    });
    // Not active (already Done) — must not appear in the debt queue.
    await insertOperatorCard({
      issueId: "op-done",
      issueKey: "MAQ-99",
      title: "Already handled",
      active: false,
    });

    await page.goto("/operator");

    const cards = page.locator('[data-testid^="operator-card-"]');
    await expect(cards).toHaveCount(2);
    await expect(cards.first()).toHaveAttribute(
      "data-testid",
      "operator-card-MAQ-60",
    );
    await expect(
      page.getByTestId("operator-card-MAQ-60"),
    ).toContainText("Run the P0 premise gate");
    await expect(page.getByTestId("operator-key-MAQ-60")).toHaveAttribute(
      "href",
      "https://linear.app/brisaai/issue/MAQ-60",
    );
    await expect(page.getByTestId("operator-age-MAQ-60")).toContainText(
      "age 5d",
    );
    await expect(page.getByTestId("operator-event-MAQ-60")).toContainText(
      "aging re-ping",
    );
    await expect(page.getByTestId("operator-card-MAQ-99")).not.toBeVisible();
  });
});
