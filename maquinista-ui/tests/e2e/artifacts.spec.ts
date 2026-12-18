import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertArtifact,
  pgUrlFromState,
} from "./support/db";

const dbRequired = () =>
  test.skip(!pgUrlFromState(), "Postgres fixture unavailable; skipping");

test.describe("artifacts: sandboxed viewer + hosting seam (ADR-0012 S-1a)", () => {
  test.beforeEach(async () => {
    dbRequired();
    await cleanTables();
  });

  test("agent detail renders the bundle in a sandboxed iframe", async ({
    page,
  }) => {
    await insertAgent({ id: "artifact-agent" });
    await insertArtifact({ agentId: "artifact-agent", slug: "twin-lab" });

    await page.goto("/agents/artifact-agent?tab=artifacts");
    const frame = page.getByTestId("artifact-frame");
    await expect(frame).toBeVisible();
    await expect(frame).toHaveAttribute("sandbox", "allow-scripts");
    expect(await frame.getAttribute("sandbox")).not.toContain(
      "allow-same-origin",
    );

    // Actual CSP behaviour, not just the header: the seeded script tries to
    // fetch the host origin and reports the result inside the sandbox.
    const body = page
      .frameLocator('[data-testid="artifact-frame"]')
      .locator("body");
    await expect(body).toHaveAttribute("data-host-origin", "blocked");

    // Viewer-first: hosting is off by default, but the viewer above works.
    const hosted = await page.request.get("/hosted/twin-lab--artifact-agent");
    expect(hosted.status()).toBe(404);
  });

  test("served bundle carries the sandbox CSP", async ({ request }) => {
    await insertAgent({ id: "csp-agent" });
    const id = await insertArtifact({
      agentId: "csp-agent",
      slug: "csp-app",
    });
    const res = await request.get(`/api/artifacts/${id}/html`);
    expect(res.status()).toBe(200);
    const csp = res.headers()["content-security-policy"] ?? "";
    expect(csp).toContain("sandbox allow-scripts");
    expect(csp).toContain("default-src 'none'");
    expect(csp).toContain("connect-src 'none'");
    expect(csp).toContain("frame-src 'none'");
  });
});
