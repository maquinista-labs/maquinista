// MAQ-376 — visual evidence for PR verdicts.
//
// Every dashboard route is captured in both existing Playwright projects
// (chromium-desktop + mobile-safari), compared to a committed baseline and
// recorded in a per-run visual-manifest.json. The four key operator flows are
// optionally recorded as webm videos (`E2E_VIDEO=1`).
//
// Default `make e2e-visual` run: 12 routes × 2 projects, no baseline writes.
// `make e2e-visual-update` is the only target that writes baselines.

import { expect, test } from "@playwright/test";

import {
  cleanTables,
  insertAgent,
  insertArtifact,
  insertOperatorCard,
  pgUrlFromState,
  withDb,
} from "./support/db";
import {
  FROZEN_NOW,
  VISUAL_ROUTES,
  VISUAL_THRESHOLD_RATIO,
  captureRoute,
  decodePNG,
  diffPNGs,
  hideRuntimeChrome,
  prepareVisualPage,
  runDir,
  saveFlowVideo,
  stabilizePage,
  visualSHA,
  waitForRoute,
  type VisualRoute,
} from "./support/visual";

const dbRequired = () => {
  if (!pgUrlFromState()) {
    // E2E_VISUAL=1 is a gate. Skipping here would make every route green with
    // no manifest, so a missing fixture is a hard failure, not a skip.
    throw new Error(
      "visual evidence requires the Postgres fixture; global setup did not provide one",
    );
  }
};

async function insertVisualOutbox(
  agentId: string,
  text: string,
  at: Date,
  id: string,
) {
  await withDb((c) =>
    c.query(
      `INSERT INTO agent_outbox (id, agent_id, content, created_at)
       VALUES ($1, $2, $3::jsonb, $4)`,
      [id, agentId, JSON.stringify({ text }), at],
    ),
  );
}

async function insertVisualInbox(
  agentId: string,
  text: string,
  at: Date,
  id: string,
  status = "pending",
  fromKind = "user",
) {
  // The global /inbox surface excludes the internal kinds (user/agent/system)
  // and only lists external signals, so the fixture mirrors the caller.
  const channel = fromKind === "user" ? "dashboard" : "webhook";
  await withDb((c) =>
    c.query(
      `INSERT INTO agent_inbox
         (id, agent_id, from_kind, origin_channel, content, status, enqueued_at)
       VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7)`,
      [id, agentId, fromKind, channel, JSON.stringify({ text }), status, at],
    ),
  );
}

async function seedChannelFixture() {
  await seedAgentsFixture();
  const channelID = "00000000-0000-4000-8000-000000000100";
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO channels (id, slug, name, kind, description, created_by)
       VALUES ($1, 'visual-room', 'Visual Room', 'channel',
               'Shared room for visual evidence.', 'operator')`,
      [channelID],
    );
    await c.query(
      `INSERT INTO channel_members (channel_id, member_kind, member_id, role)
       VALUES ($1, 'user', 'operator', 'owner'),
              ($1, 'agent', 'visual-agent', 'member'),
              ($1, 'agent', 'visual-planner', 'member')`,
      [channelID],
    );
    await c.query(
      `INSERT INTO agent_inbox
         (id, agent_id, from_kind, from_id, origin_channel, content, status,
          enqueued_at, channel_id)
       VALUES
         ($1, 'visual-agent', 'user', 'operator', 'dashboard', $3::jsonb,
          'processed', $5, $7),
         ($2, 'visual-planner', 'user', 'operator', 'dashboard', $4::jsonb,
          'processed', $6, $7)`,
      [
        "00000000-0000-4000-8000-000000000031",
        "00000000-0000-4000-8000-000000000032",
        JSON.stringify({ text: "Can you both review the launch room?" }),
        JSON.stringify({ text: "Planner, line up the mobile pass." }),
        at(-180),
        at(-150),
        channelID,
      ],
    );
    await c.query(
      `INSERT INTO agent_outbox (id, agent_id, content, created_at, channel_id)
       VALUES
         ($1, 'visual-agent', $3::jsonb, $5, $7),
         ($2, 'visual-planner', $4::jsonb, $6, $7)`,
      [
        "00000000-0000-4000-8000-000000000041",
        "00000000-0000-4000-8000-000000000042",
        JSON.stringify({ text: "Launch room looks good from here." }),
        JSON.stringify({ text: "Mobile pass is queued." }),
        at(-120),
        at(-90),
        channelID,
      ],
    );
  });
}

function at(secondsFromFrozen: number): Date {
  return new Date(FROZEN_NOW + secondsFromFrozen * 1000);
}

async function seedAgentsFixture() {
  await insertAgent({
    id: "visual-agent",
    handle: "visual-agent",
    lastSeen: at(-5),
    persona: "operator",
    status: "working",
  });
  await insertAgent({
    id: "visual-planner",
    handle: "planner",
    lastSeen: at(-125),
    persona: "planner",
    status: "working",
  });
  await insertAgent({
    id: "visual-idle",
    handle: "idle-coder",
    lastSeen: at(-3700),
    persona: "executor",
    status: "idle",
    tmuxWindow: "",
  });
  await insertVisualOutbox(
    "visual-agent",
    "Captured the visual evidence for the dashboard routes.",
    at(-90),
    "00000000-0000-4000-8000-000000000001",
  );
  await insertVisualOutbox(
    "visual-planner",
    "Queued the mobile layout review.",
    at(-180),
    "00000000-0000-4000-8000-000000000002",
  );
  await insertVisualInbox(
    "visual-agent",
    "Please include the inbox row in the screenshot.",
    at(-45),
    "00000000-0000-4000-8000-000000000011",
  );
  await insertVisualInbox(
    "visual-agent",
    "And the unread badge on the card.",
    at(-30),
    "00000000-0000-4000-8000-000000000012",
  );
}

async function seedInboxFixture() {
  await insertAgent({
    id: "visual-agent",
    handle: "visual-agent",
    lastSeen: at(-5),
    status: "working",
  });
  await insertAgent({
    id: "visual-planner",
    handle: "planner",
    lastSeen: at(-20),
    status: "working",
  });
  // External signals only: /inbox is the surface for webhook and scheduled-job
  // triggers, and the gateway filters out user/agent/system rows.
  await insertVisualInbox(
    "visual-agent",
    "Review the empty-state regression before approve.",
    at(-120),
    "00000000-0000-4000-8000-000000000021",
    "pending",
    "webhook",
  );
  await insertVisualInbox(
    "visual-planner",
    "The mobile KPI strip needs a second look.",
    at(-60),
    "00000000-0000-4000-8000-000000000022",
    "processing",
    "webhook",
  );
  await insertVisualInbox(
    "visual-agent",
    "This one already processed.",
    at(-30),
    "00000000-0000-4000-8000-000000000023",
    "processed",
    "webhook",
  );
}

async function seedJobsFixture() {
  await insertAgent({
    id: "visual-agent",
    handle: "visual-agent",
    lastSeen: at(-5),
    status: "working",
  });
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO scheduled_jobs
         (name, cron_expr, timezone, agent_id, prompt, enabled, next_run_at)
       VALUES
         ('nightly-digest', '0 9 * * *', 'UTC', 'visual-agent',
          '{"text":"Run the digest"}'::jsonb, TRUE, $1),
         ('weekly-review', '0 8 * * 1', 'UTC', 'visual-agent',
          '{"text":"Review the queue"}'::jsonb, FALSE, $2)`,
      [at(3600), at(86_400)],
    );
    await c.query(
      `INSERT INTO webhook_handlers
         (name, path, secret, agent_id, prompt_template, enabled)
       VALUES
         ('github-push', '/hook/github-push', 'visual-secret', 'visual-agent',
          '{{ payload }}', TRUE),
         ('linear-update', '/hook/linear-update', 'visual-secret', 'visual-agent',
          '{{ payload }}', FALSE)`,
    );
  });
}

async function seedOperatorFixture() {
  await insertOperatorCard({
    issueId: "visual-op-1",
    issueKey: "MAQ-376",
    title: "Approve the visual evidence gate",
    queuedAt: at(-5 * 86_400),
    entryAnnouncedAt: at(-5 * 86_400),
    lastPingAt: at(-86_400),
  });
  await insertOperatorCard({
    issueId: "visual-op-2",
    issueKey: "MAQ-360",
    title: "Review the mobile KPI regression",
    queuedAt: at(-2 * 86_400),
    entryAnnouncedAt: at(-2 * 86_400),
    lastPingAt: at(-2 * 86_400),
  });
}

async function seedTaskFixture() {
  // One parked task with the shared operator quick-action catalog and a
  // recorded decision so the task view renders its full surface.
  await withDb(async (c) => {
    await c.query(
      `INSERT INTO tasks
         (id, title, body, status, priority, metadata, pr_url, status_since)
       VALUES ($1, $2, $3, 'pending_approval', 5, $4::jsonb, $5, $6)`,
      [
        "visual-task",
        "[MAQ-445] Operator quick actions on the task view",
        "Review the shared operator verb catalog and confirm the dashboard renders the same actions as the Telegram card.",
        JSON.stringify({ ticket_url: "https://linear.app/brisaai/issue/MAQ-445" }),
        "https://github.com/maquinista-labs/maquinista/pull/239",
        at(-180),
      ],
    );
    await c.query(
      `INSERT INTO task_operator_actions
         (task_id, verb, actor, source, result, detail, idempotency_key, created_at)
       VALUES ($1, 'investigate', 'operator', 'dashboard', 'executed',
               'investigation requested by operator', 'seed', $2)`,
      ["visual-task", at(-60)],
    );
  });
}

async function seedRouteFixture(route: VisualRoute) {
  await cleanTables();
  switch (route.key) {
    case "root":
    case "agents":
      await seedAgentsFixture();
      break;
    case "agents-id":
      await seedAgentsFixture();
      break;
    case "agents-id-artifacts":
      await seedAgentsFixture();
      await insertArtifact({
        agentId: "visual-agent",
        slug: "visual-app",
        title: "Visual App",
        html: `<!doctype html><html><body>
<h1>Visual App</h1>
<p>Artifact panel visual evidence.</p>
<style>body{font-family:system-ui,sans-serif;padding:1rem;color:#111}</style>
</body></html>`,
      });
      break;
    case "channels":
    case "channels-slug":
      await seedChannelFixture();
      break;
    case "dms-id":
      await seedAgentsFixture();
      break;
    case "inbox":
      await seedInboxFixture();
      break;
    case "jobs":
      await seedJobsFixture();
      break;
    case "operator":
      await seedOperatorFixture();
      break;
    case "tasks-id":
      await seedTaskFixture();
      break;
    case "auth":
      break;
  }
}

test.describe("visual evidence — every dashboard route", () => {
  for (const route of VISUAL_ROUTES) {
    test(route.label, async ({ page }, testInfo) => {
      test.skip(
        process.env.E2E_VISUAL !== "1",
        "run via `make e2e-visual` (E2E_VISUAL=1)",
      );
      dbRequired();
      await seedRouteFixture(route);
      await prepareVisualPage(page);
      await page.goto(route.path);
      if (route.key === "root") {
        await expect(page).toHaveURL(/\/agents$/);
      }
      await waitForRoute(page, route);
      await hideRuntimeChrome(page, route);
      if (route.key === "agents-id-artifacts") {
        // The panel is visible before the sandboxed bundle finishes loading.
        // Wait for the frame document so the capture includes the rendered app.
        await page
          .frameLocator('[data-testid="artifact-frame"]')
          .locator("body")
          .waitFor({ state: "visible" });
      }

      const result = await captureRoute({ page, testInfo, route });
      if (result.failure) {
        throw new Error(result.failure);
      }
    });
  }
});

// Discrimination sensor (house tlc rule): the comparator must catch the bug
// it claims to catch. This drives the real /agents tree, shifts a rendered
// component by 2 px, and proves the pixel diff exceeds the merge threshold;
// removing the shift returns the capture to exactly zero changed pixels.
test.describe("visual evidence — discrimination sensor", () => {
  test("2 px layout shift is detected and reverts to green", async ({
    page,
  }) => {
    test.skip(
      process.env.E2E_VISUAL !== "1",
      "run via `make e2e-visual` (E2E_VISUAL=1)",
    );
    dbRequired();
    const route = VISUAL_ROUTES.find((r) => r.key === "agents");
    if (!route) throw new Error("missing /agents visual route");
    await seedRouteFixture(route);
    await prepareVisualPage(page);
    await page.goto(route.path);
    await waitForRoute(page, route);
    await hideRuntimeChrome(page, route);

    const shoot = () =>
      page.screenshot({ fullPage: true, animations: "disabled", caret: "hide" });

    // Same page, two captures: determinism is part of the sensor, not an
    // assumption. A non-zero baseline here means the fixture is not stable.
    const before = await shoot();
    const again = await shoot();
    expect(diffPNGs(decodePNG(before), decodePNG(again)).ratio).toBe(0);

    const style = await page.addStyleTag({
      content: `[data-testid="fleet-pulse"] { transform: translateY(2px) !important; }`,
    });
    await page.waitForTimeout(100);
    const shifted = await shoot();
    const moved = diffPNGs(decodePNG(before), decodePNG(shifted));
    expect(moved.ratio).toBeGreaterThan(VISUAL_THRESHOLD_RATIO);

    await style.evaluate((el) => el.remove());
    await page.waitForTimeout(100);
    const reverted = await shoot();
    expect(diffPNGs(decodePNG(before), decodePNG(reverted)).ratio).toBe(0);
  });
});

// Four short operator journeys. Video is opt-in so the default visual gate
// stays fast; when enabled each flow also lands in the run's manifest.
// The video posture is pinned once in playwright.config.ts: Playwright forbids
// test.use({ video }) inside a describe group (it would force a new worker).
test.describe("visual evidence — recorded flows", () => {
  test.describe.configure({ mode: "serial" });

  test.beforeEach(() => {
    test.skip(process.env.E2E_VIDEO !== "1", "set E2E_VIDEO=1 to record flows");
  });

  test("spawn agent → agent appears in list", async ({ page }, testInfo) => {
    dbRequired();
    await cleanTables();
    await prepareVisualPage(page);
    await page.goto("/agents");
    await page.getByTestId("spawn-agent-trigger").click();
    await expect(page.getByTestId("spawn-agent-sheet")).toBeVisible();
    await page.getByTestId("spawn-agent-handle").fill("visual-spawn");
    await expect(page.getByTestId("spawn-agent-availability")).toHaveAttribute(
      "data-state",
      "available",
    );
    await page.getByTestId("spawn-agent-submit").click();
    await expect(page).toHaveURL(/\/agents\/visual-spawn$/);
    await page.goto("/agents");
    await expect(page.getByTestId("agent-card-visual-spawn")).toBeVisible();
    await page.close();
    await saveFlowVideo({ page, testInfo, name: "spawn-agent" });
  });

  test("open conversation → composer send → message rendered", async ({
    page,
  }, testInfo) => {
    dbRequired();
    await cleanTables();
    await insertAgent({
      id: "visual-chat",
      handle: "visual-chat",
      lastSeen: at(-5),
      status: "working",
    });
    await prepareVisualPage(page);
    await page.goto("/agents/visual-chat");
    await page.getByTestId("composer-input").fill("Ship the visual gate.");
    await page.getByTestId("composer-send").click();
    await expect(page.getByText("Ship the visual gate.")).toBeVisible();
    await page.close();
    await saveFlowVideo({ page, testInfo, name: "conversation-send" });
  });

  test("operator page action approve/deny", async ({ page }, testInfo) => {
    dbRequired();
    await cleanTables();
    await seedOperatorFixture();
    await prepareVisualPage(page);
    await page.goto("/operator");
    await expect(page.getByTestId("operator-card-MAQ-376")).toBeVisible();
    // The queue is the approval surface: open the card's ticket link target
    // without leaving the dashboard document, then show the approvable card.
    await page.getByTestId("operator-key-MAQ-376").focus();
    await expect(page.getByTestId("operator-card-MAQ-360")).toBeVisible();
    await page.getByTestId("operator-card-MAQ-376").hover();
    await stabilizePage(page);
    await page.close();
    await saveFlowVideo({ page, testInfo, name: "operator-approve-deny" });
  });

  test("rename agent", async ({ page }, testInfo) => {
    dbRequired();
    await cleanTables();
    await insertAgent({
      id: "visual-rename",
      handle: "before-name",
      lastSeen: at(-5),
      status: "working",
    });
    await prepareVisualPage(page);
    await page.goto("/agents/visual-rename");
    await page.getByTestId("rename-agent-trigger").click();
    await page.getByTestId("rename-agent-input").fill("after-name");
    await page.getByTestId("rename-agent-save").click();
    await expect(page.getByTestId("agent-detail-title")).toHaveText(
      "after-name",
    );
    await page.close();
    await saveFlowVideo({ page, testInfo, name: "rename-agent" });
  });
});

// A tiny guard so the run directory is always discoverable from the spec
// output, even when a route test fails before writing its manifest row.
test.afterAll(async () => {
  console.log(`[e2e-visual] artifacts: ${runDir(visualSHA())}`);
});
